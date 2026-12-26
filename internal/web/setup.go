package web

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flocom/supplyharbor/internal/cloudflare"
	"github.com/flocom/supplyharbor/internal/store"
)

const (
	setupPath   = "/installation"
	addressPath = "/admin/reglages/adresse"

	// KeyPending vaut waiting tant que l'on attend la première visite par un tunnel existant.
	waiting     = "existant"
	keyExternal = "adresse_externe" // l'adresse en attente passe par un tunnel existant
	keySeen     = "domaine_vu"
	// KeyAddressed est la date du dernier changement d'adresse.
	KeyAddressed = "adresse_date"

	apiTokenLife = 15 * time.Minute
)

// wizard garde en mémoire, et nulle part ailleurs, le jeton d'API Cloudflare entre deux pages.
type wizard struct {
	mu   sync.Mutex
	held map[string]heldToken
}

type heldToken struct {
	token string
	zones []cloudflare.Zone
	until time.Time
}

func (z *wizard) put(session string, h heldToken) {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.held = map[string]heldToken{session: h} // Une seule demande à la fois.
	time.AfterFunc(apiTokenLife, func() { z.drop(h.token) })
}

func (z *wizard) get(session string) (heldToken, bool) {
	z.mu.Lock()
	defer z.mu.Unlock()
	h, ok := z.held[session]
	if ok && time.Now().After(h.until) {
		delete(z.held, session)
		return heldToken{}, false
	}
	return h, ok
}

func (z *wizard) drop(token string) {
	z.mu.Lock()
	defer z.mu.Unlock()
	for k, h := range z.held {
		if h.token == token {
			delete(z.held, k)
		}
	}
}

// Temporary répond sur l'écouteur de l'accès temporaire : l'assistant, et rien d'autre.
func (s *Server) Temporary() http.Handler { return s.safe(s.SetupHandler()) }

// SetupHandler est l'assistant d'installation. Avant la saisie du code, il ne montre que le
// formulaire du code. Une fois l'installation finie, il ne répond plus.
func (s *Server) SetupHandler() http.Handler {
	mux := http.NewServeMux()
	s.static(mux)
	home := func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, setupPath, http.StatusSeeOther) }
	guard := func(next http.HandlerFunc) http.HandlerFunc { return s.protect(scopeCode, home, next) }
	f := &addressFlow{s: s, base: setupPath}

	mux.HandleFunc("GET /{$}", home)
	mux.HandleFunc("GET "+setupPath, func(w http.ResponseWriter, r *http.Request) {
		x := s.session(r)
		switch {
		case x == nil || x.scope != scopeCode:
			s.codePage(w, r, http.StatusOK, "")
		case store.Setting(s.DB, KeyPassword) == "":
			s.passwordPage(w, r, http.StatusOK, "")
		default:
			f.show(w, r, http.StatusOK, "")
		}
	})
	mux.HandleFunc("POST "+setupPath+"/code", s.enterCode)
	mux.HandleFunc("POST "+setupPath+"/compte", guard(s.createAdmin))
	f.routes(mux, func(next http.HandlerFunc) http.HandlerFunc {
		return guard(func(w http.ResponseWriter, r *http.Request) {
			if store.Setting(s.DB, KeyPassword) == "" { // Pas d'adresse sans administrateur.
				home(w, r)
				return
			}
			next(w, r)
		})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.Installed() && !strings.HasPrefix(r.URL.Path, "/admin/static/") {
			http.Error(w, "L'installation est terminée : cet accès est fermé.", http.StatusGone)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type stepView struct {
	Step int // 1 : code, 2 : administrateur, 3 : adresse, 4 : vérification
}

func (s *Server) codePage(w http.ResponseWriter, r *http.Request, status int, problem string) {
	s.render(w, r, status, "installation-code", View{Title: "Installation", Error: problem, Data: stepView{1}})
}

func (s *Server) passwordPage(w http.ResponseWriter, r *http.Request, status int, problem string) {
	s.render(w, r, status, "installation-compte", View{Title: "Compte administrateur", Error: problem, Data: stepView{2}})
}

func (s *Server) enterCode(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxForm)
	if !sameSite(r) {
		s.codePage(w, r, http.StatusForbidden, "Cette page a expiré : rechargez-la et recommencez.")
		return
	}
	res, err := s.useCode(CodeInstall, r.PostFormValue("code"))
	if err != nil {
		s.Log.Error("code d'installation", "erreur", err.Error())
		s.codePage(w, r, http.StatusServiceUnavailable, "Erreur interne : réessayez.")
		return
	}
	switch res {
	case codeOK:
		if err := s.open(w, r, scopeCode); err != nil {
			s.Log.Error("session", "erreur", err.Error())
			s.codePage(w, r, http.StatusServiceUnavailable, "Erreur interne : redémarrez le conteneur pour obtenir un nouveau code.")
			return
		}
		http.Redirect(w, r, setupPath, http.StatusSeeOther)
	case codeExhausted:
		if err := s.Host.NewCode(); err != nil {
			s.Log.Error("nouveau code", "erreur", err.Error())
		}
		s.codePage(w, r, http.StatusForbidden, "5 essais ratés : ce code ne vaut plus rien. Un nouveau code vient d'être écrit dans les logs (docker compose logs).")
	case codeNone:
		s.codePage(w, r, http.StatusForbidden, "Aucun code n'est valable : il a déjà servi ou il a expiré. Pour en obtenir un nouveau : docker compose exec supplyharbor supplyharbor nouveau-code")
	default:
		s.codePage(w, r, http.StatusForbidden, "Code incorrect. Après 5 essais, un nouveau code est écrit dans les logs.")
	}
}

func (s *Server) createAdmin(w http.ResponseWriter, r *http.Request) {
	if store.Setting(s.DB, KeyPassword) == "" {
		pw := r.PostFormValue("motdepasse")
		if pw != r.PostFormValue("confirmation") {
			s.passwordPage(w, r, http.StatusBadRequest, "Les deux mots de passe sont différents.")
			return
		}
		if err := s.SetPassword(pw); err != nil {
			s.passwordPage(w, r, http.StatusBadRequest, sentence(err.Error()))
			return
		}
		// SetPassword ferme toutes les sessions, celle-ci comprise.
		if err := s.open(w, r, scopeCode); err != nil {
			s.Log.Error("session", "erreur", err.Error())
		}
	}
	http.Redirect(w, r, setupPath, http.StatusSeeOther)
}

var domainRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

// detect retient le nom de domaine de la première visite par un tunnel existant. Il ne sert à rien
// tant que l'administrateur ne l'a pas confirmé, puis vérifié depuis Internet.
func (s *Server) detect(w http.ResponseWriter, r *http.Request, host string) {
	if strings.HasPrefix(r.URL.Path, "/admin/static/") {
		mux := http.NewServeMux()
		s.static(mux)
		mux.ServeHTTP(w, r)
		return
	}
	if store.Setting(s.DB, KeyPending) != waiting || r.Method != http.MethodGet || !domainRe.MatchString(host) || strings.HasSuffix(host, ".trycloudflare.com") {
		http.Error(w, "Cette adresse n'est pas (encore) celle du relais.", http.StatusMisdirectedRequest)
		return
	}
	if store.Setting(s.DB, keySeen) != host {
		if err := store.SetSetting(s.DB, keySeen, host); err != nil {
			http.Error(w, "Erreur interne.", http.StatusInternalServerError)
			return
		}
	}
	s.render(w, r, http.StatusOK, "message", View{Title: "Adresse détectée", Data: "Le relais a bien reçu cette visite. Revenez dans l'autre onglet pour confirmer cette adresse."})
}

// addressRoutes : changement d'adresse dans les réglages.
func (s *Server) addressRoutes(mux *http.ServeMux) {
	f := &addressFlow{s: s, base: addressPath, nav: "reglages"}
	denied := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/connexion", http.StatusSeeOther)
	}
	guard := func(next http.HandlerFunc) http.HandlerFunc { return s.protect(scopeAdmin, denied, next) }
	mux.HandleFunc("GET "+addressPath, guard(func(w http.ResponseWriter, r *http.Request) { f.show(w, r, http.StatusOK, "") }))
	f.routes(mux, guard)
}

// addressFlow est le choix de l'adresse publique : dans l'assistant, puis dans les réglages.
type addressFlow struct {
	s    *Server
	base string
	nav  string
}

type addressView struct {
	Step     int
	Base     string
	Settings bool   // dans les réglages : une adresse existe déjà
	Current  string // adresse actuelle
	Pending  string // adresse à vérifier
	External bool
	Seen     string
	Service  string
	TokenURL string
	Zones    []cloudflare.Zone
	Zone     string
	Sub      string
}

func (f *addressFlow) routes(mux *http.ServeMux, guard func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("GET "+f.base+"/etat", guard(f.state))
	mux.HandleFunc("GET "+f.base+"/domaines", guard(func(w http.ResponseWriter, r *http.Request) { f.zonesPage(w, r, http.StatusOK, "", "", "supply") }))
	for name, h := range map[string]http.HandlerFunc{
		"domaines": f.zones, "creer": f.create, "existant": f.existing, "confirmer": f.confirm, "verifier": f.verify, "annuler": f.cancel,
	} {
		mux.HandleFunc("POST "+f.base+"/"+name, guard(h))
	}
}

func (f *addressFlow) view(step int) addressView {
	s := f.s
	return addressView{Step: step, Base: f.base, Settings: f.nav != "", Current: s.Address(), Service: s.Host.LocalService(), TokenURL: cloudflare.TokenURL}
}

func (f *addressFlow) page(w http.ResponseWriter, r *http.Request, status int, page, title, problem string, v addressView) {
	f.s.render(w, r, status, page, View{Title: title, Nav: f.nav, Error: problem, Data: v})
}

// show reprend là où on en était, même après un redémarrage.
func (f *addressFlow) show(w http.ResponseWriter, r *http.Request, status int, problem string) {
	s := f.s
	switch p := store.Setting(s.DB, KeyPending); p {
	case "":
		f.page(w, r, status, "adresse", "Adresse publique", problem, f.view(3))
	case waiting:
		v := f.view(3)
		v.Seen = store.Setting(s.DB, keySeen)
		f.page(w, r, status, "adresse-existant", "Tunnel existant", problem, v)
	default:
		v := f.view(4)
		v.Pending, v.External = p, store.Setting(s.DB, keyExternal) != ""
		f.page(w, r, status, "adresse-verifier", "Vérification de l'adresse", problem, v)
	}
}

func (f *addressFlow) back(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, f.base, http.StatusSeeOther)
}

func (f *addressFlow) state(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"ready":` + strconv.FormatBool(store.Setting(f.s.DB, keySeen) != "") + `}`))
}

func (f *addressFlow) zones(w http.ResponseWriter, r *http.Request) {
	s := f.s
	token := strings.TrimSpace(r.PostFormValue("jeton"))
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	zones, err := s.Host.Zones(ctx, token)
	if err != nil {
		f.page(w, r, http.StatusBadRequest, "adresse", "Adresse publique", sentence(err.Error()), f.view(3))
		return
	}
	s.wizard.put(s.session(r).hash, heldToken{token: token, zones: zones, until: time.Now().Add(apiTokenLife)})
	http.Redirect(w, r, f.base+"/domaines", http.StatusSeeOther)
}

func (f *addressFlow) zonesPage(w http.ResponseWriter, r *http.Request, status int, problem, zone, sub string) {
	h, ok := f.s.wizard.get(f.s.session(r).hash)
	if !ok {
		f.back(w, r)
		return
	}
	v := f.view(3)
	v.Zones, v.Zone, v.Sub = h.zones, zone, sub
	f.page(w, r, status, "adresse-domaines", "Choix du domaine", problem, v)
}

func (f *addressFlow) create(w http.ResponseWriter, r *http.Request) {
	s := f.s
	h, ok := s.wizard.get(s.session(r).hash)
	if !ok {
		f.page(w, r, http.StatusBadRequest, "adresse", "Adresse publique", "Le jeton Cloudflare n'est plus en mémoire : collez-le à nouveau.", f.view(3))
		return
	}
	id, sub := r.PostFormValue("domaine"), strings.ToLower(strings.TrimSpace(r.PostFormValue("sous_domaine")))
	var zone cloudflare.Zone
	for _, z := range h.zones {
		if z.ID == id {
			zone = z
		}
	}
	if zone.ID == "" || sub == "" {
		f.zonesPage(w, r, http.StatusBadRequest, "Choisissez un domaine et un sous-domaine.", id, sub)
		return
	}
	// Une fois la création lancée, elle va au bout même si la page est fermée.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 90*time.Second)
	defer cancel()
	address, err := s.Host.CreateTunnel(ctx, h.token, zone, strings.TrimSuffix(sub, ".")+"."+zone.Name)
	if err != nil {
		status := http.StatusBadGateway
		var taken *cloudflare.TakenError
		if errors.As(err, &taken) {
			status = http.StatusConflict
		}
		f.zonesPage(w, r, status, sentence(err.Error()), id, sub)
		return
	}
	s.wizard.drop(h.token) // Il a servi une fois : il est oublié.
	if address == s.Address() {
		f.clear()
		s.flash(r, "Cette adresse est déjà celle du relais.")
		f.back(w, r)
		return
	}
	f.await(w, r, address, false)
}

// await enregistre une adresse à vérifier.
func (f *addressFlow) await(w http.ResponseWriter, r *http.Request, address string, external bool) {
	ext := ""
	if external {
		ext = "1"
	}
	err := f.s.DB.Tx(func(tx *sql.Tx) error {
		return errors.Join(store.SetSetting(tx, KeyPending, address), store.SetSetting(tx, keyExternal, ext), store.SetSetting(tx, keySeen, ""))
	})
	if err != nil {
		f.s.Log.Error("adresse", "erreur", err.Error())
		f.show(w, r, http.StatusServiceUnavailable, "Erreur interne : réessayez.")
		return
	}
	f.back(w, r)
}

func (f *addressFlow) clear() {
	for _, k := range []string{KeyPending, keyExternal, keySeen} {
		if err := store.SetSetting(f.s.DB, k, ""); err != nil {
			f.s.Log.Error("adresse", "erreur", err.Error())
		}
	}
}

func (f *addressFlow) existing(w http.ResponseWriter, r *http.Request) {
	f.await(w, r, waiting, true)
}

func (f *addressFlow) confirm(w http.ResponseWriter, r *http.Request) {
	s := f.s
	seen := store.Setting(s.DB, keySeen)
	if store.Setting(s.DB, KeyPending) != waiting || seen == "" || r.PostFormValue("domaine") != seen {
		f.show(w, r, http.StatusConflict, "L'adresse détectée a changé : vérifiez-la.")
		return
	}
	f.await(w, r, "https://"+seen, true)
}

func (f *addressFlow) cancel(w http.ResponseWriter, r *http.Request) {
	f.clear()
	f.s.Host.AddressCancelled()
	f.back(w, r)
}

func (f *addressFlow) verify(w http.ResponseWriter, r *http.Request) {
	s := f.s
	address := store.Setting(s.DB, KeyPending)
	if u, err := url.Parse(address); err != nil || u.Scheme != "https" || u.Host == "" {
		f.back(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 55*time.Second)
	defer cancel()
	if err := s.Host.Verify(ctx, address); err != nil {
		f.show(w, r, http.StatusBadGateway, sentence(err.Error()))
		return
	}
	first := !s.Installed()
	external := store.Setting(s.DB, keyExternal) != ""
	now := strconv.FormatInt(s.Now().Unix(), 10)
	err := s.DB.Tx(func(tx *sql.Tx) error {
		if store.Setting(tx, KeyPending) != address {
			return errors.New("l'adresse a changé pendant la vérification")
		}
		for k, v := range map[string]string{KeyAddress: address, KeyAddressed: now, KeyPending: "", keyExternal: "", keySeen: ""} {
			if err := store.SetSetting(tx, k, v); err != nil {
				return err
			}
		}
		if !first {
			return nil
		}
		if err := errors.Join(store.SetSetting(tx, KeyInstalled, now), store.SetSetting(tx, "code_hash", "")); err != nil {
			return err
		}
		_, err := tx.Exec("DELETE FROM sessions")
		return err
	})
	if err != nil {
		s.Log.Error("adresse", "erreur", err.Error())
		f.show(w, r, http.StatusServiceUnavailable, "L'adresse n'a pas pu être enregistrée : réessayez.")
		return
	}
	s.Log.Info("adresse publique enregistrée", "adresse", address)
	s.Host.AddressConfirmed(address, external)
	v := f.view(5)
	v.Current = address
	s.render(w, r, http.StatusOK, "adresse-fin", View{Title: "C'est prêt", Data: v})
	if first {
		s.Host.Finished()
	}
}
