package web

import (
	"context"
	"database/sql"
	"encoding/json"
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
	accessPath  = "/admin/reglages/acces"
	// RescuePath est l'accès de secours.
	RescuePath = "/acces"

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
		if x := s.session(r); x == nil || x.scope != scopeCode {
			s.codePage(w, r, http.StatusOK, "")
			return
		}
		f.show(w, r, http.StatusOK, "")
	})
	mux.HandleFunc("POST "+setupPath+"/code", s.enterCode)
	f.routes(mux, guard)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.Installed() && !strings.HasPrefix(r.URL.Path, staticPath) {
			http.Error(w, "L'installation est terminée : cet accès est fermé.", http.StatusGone)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

type stepView struct {
	Step int // 1 : code, 2 : adresse, 3 : connexion, 4 : vérification
}

func (s *Server) codePage(w http.ResponseWriter, r *http.Request, status int, problem string) {
	s.render(w, r, status, "installation-code", View{Title: "Installation", Error: problem, Data: stepView{1}})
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
		if _, err := s.open(w, r, scopeCode); err != nil {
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

var domainRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

// detect retient le nom de domaine de la première visite par un tunnel existant. Il ne sert à rien
// tant que l'administrateur ne l'a pas confirmé, puis vérifié depuis Internet.
func (s *Server) detect(w http.ResponseWriter, r *http.Request, host string) {
	if strings.HasPrefix(r.URL.Path, staticPath) {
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
	guard := func(next http.HandlerFunc) http.HandlerFunc { return s.protect(scopeAdmin, s.denied, next) }
	mux.HandleFunc("GET "+addressPath, guard(func(w http.ResponseWriter, r *http.Request) { f.show(w, r, http.StatusOK, "") }))
	f.routes(mux, guard)
	only := &addressFlow{s: s, base: accessPath, nav: "reglages", only: true}
	mux.HandleFunc("GET "+accessPath, guard(func(w http.ResponseWriter, r *http.Request) { only.show(w, r, http.StatusOK, "") }))
	only.routes(mux, guard)
}

// rescueRoutes : accès de secours, hors de /admin, ouvert par un code demandé sur le serveur. Il ne
// sert qu'à relier de nouveau l'administration à Cloudflare.
func (s *Server) rescueRoutes(mux *http.ServeMux) {
	f := &addressFlow{s: s, base: RescuePath, only: true}
	page := func(w http.ResponseWriter, r *http.Request, status int, problem string) {
		s.render(w, r, status, "secours", View{Title: "Accès de secours", Error: problem})
	}
	home := func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, RescuePath, http.StatusSeeOther) }
	mux.HandleFunc("GET "+RescuePath, func(w http.ResponseWriter, r *http.Request) {
		if x := s.session(r); x == nil || x.scope != scopeCode {
			page(w, r, http.StatusOK, "")
			return
		}
		f.show(w, r, http.StatusOK, "")
	})
	mux.HandleFunc("POST "+RescuePath+"/code", func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxForm)
		if !sameSite(r) {
			page(w, r, http.StatusForbidden, "Cette page a expiré : rechargez-la et recommencez.")
			return
		}
		if !s.mayTry(r) {
			page(w, r, http.StatusTooManyRequests, tooMany)
			return
		}
		res, err := s.useCode(CodeAccess, r.PostFormValue("code"))
		if err == nil && res == codeOK {
			_, err = s.open(w, r, scopeCode)
		}
		switch {
		case err != nil:
			s.Log.Error("accès de secours", "erreur", err.Error())
			page(w, r, http.StatusServiceUnavailable, "Erreur interne : demandez un nouveau code.")
		case res == codeOK:
			home(w, r)
		case res == codeWrong:
			page(w, r, http.StatusForbidden, "Code incorrect.")
		case res == codeExhausted:
			page(w, r, http.StatusForbidden, "Code incorrect. Après 5 essais, il est annulé : demandez-en un nouveau avec la commande.")
		default:
			page(w, r, http.StatusForbidden, "Aucun code valable. Lancez la commande pour en obtenir un nouveau.")
		}
	})
	f.routes(mux, func(next http.HandlerFunc) http.HandlerFunc { return s.protect(scopeCode, home, next) })
}

// addressFlow est le choix de l'adresse publique : dans l'assistant, puis dans les réglages.
type addressFlow struct {
	s    *Server
	base string
	nav  string
	only bool // l'adresse ne change pas : seule la connexion est refaite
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
	Only     bool
	Host     string // nom protégé
	Email    string
	Team     string
	AUD      string
}

func (f *addressFlow) routes(mux *http.ServeMux, guard func(http.HandlerFunc) http.HandlerFunc) {
	list := map[string]http.HandlerFunc{"proteger": f.protect, "manuel": f.manual, "verifier": f.verify, "annuler": f.cancel}
	for name := range list { // Après une connexion, Cloudflare ramène à l'adresse demandée, mais en GET.
		mux.HandleFunc("GET "+f.base+"/"+name, guard(f.back))
	}
	for name, h := range list {
		mux.HandleFunc("POST "+f.base+"/"+name, guard(h))
	}
	if f.only {
		return
	}
	mux.HandleFunc("GET "+f.base+"/etat", guard(f.state))
	mux.HandleFunc("GET "+f.base+"/domaines", guard(func(w http.ResponseWriter, r *http.Request) { f.zonesPage(w, r, http.StatusOK, "", "", "supply", "") }))
	for name, h := range map[string]http.HandlerFunc{
		"domaines": f.zones, "creer": f.create, "existant": f.existing, "confirmer": f.confirm,
	} {
		mux.HandleFunc("POST "+f.base+"/"+name, guard(h))
	}
}

func (f *addressFlow) view(step int) addressView {
	s := f.s
	return addressView{Step: step, Base: f.base, Settings: f.nav != "", Current: s.Address(), Service: s.Host.LocalService(), TokenURL: cloudflare.TokenURL, Only: f.only}
}

// accessPage demande comment relier /admin de l'adresse en attente à Cloudflare.
func (f *addressFlow) accessPage(w http.ResponseWriter, r *http.Request, status int, problem string, v addressView) {
	v.Step, v.Host = 3, hostOf(f.target())
	if v.Email == "" {
		v.Email = f.s.session(r).email
	}
	f.page(w, r, status, "acces", "Connexion par Cloudflare", problem, v)
}

// target est l'adresse dont /admin est à protéger.
func (f *addressFlow) target() string {
	if f.only {
		return f.s.Address()
	}
	return store.Setting(f.s.DB, KeyPending)
}

func (f *addressFlow) page(w http.ResponseWriter, r *http.Request, status int, page, title, problem string, v addressView) {
	f.s.render(w, r, status, page, View{Title: title, Nav: f.nav, Error: problem, Data: v})
}

// show reprend là où on en était, même après un redémarrage.
func (f *addressFlow) show(w http.ResponseWriter, r *http.Request, status int, problem string) {
	s := f.s
	p := store.Setting(s.DB, KeyPending)
	if _, ready := readAccess(s.DB, keyAccessPending); !ready && (f.only || p != "" && p != waiting) || f.only && p != s.Address() {
		f.accessPage(w, r, status, problem, f.view(3))
		return
	}
	switch p {
	case "":
		f.page(w, r, status, "adresse", "Adresse publique", problem, f.view(2))
	case waiting:
		v := f.view(2)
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
		f.page(w, r, http.StatusBadRequest, "adresse", "Adresse publique", sentence(err.Error()), f.view(2))
		return
	}
	s.wizard.put(s.session(r).hash, heldToken{token: token, zones: zones, until: time.Now().Add(apiTokenLife)})
	http.Redirect(w, r, f.base+"/domaines", http.StatusSeeOther)
}

func (f *addressFlow) zonesPage(w http.ResponseWriter, r *http.Request, status int, problem, zone, sub, email string) {
	h, ok := f.s.wizard.get(f.s.session(r).hash)
	if !ok {
		f.back(w, r)
		return
	}
	v := f.view(2)
	v.Zones, v.Zone, v.Sub, v.Email = h.zones, zone, sub, email
	if email == "" {
		v.Email = f.s.session(r).email
	}
	f.page(w, r, status, "adresse-domaines", "Choix du domaine", problem, v)
}

func (f *addressFlow) create(w http.ResponseWriter, r *http.Request) {
	s := f.s
	h, ok := s.wizard.get(s.session(r).hash)
	if !ok {
		f.page(w, r, http.StatusBadRequest, "adresse", "Adresse publique", "Le jeton Cloudflare n'est plus en mémoire : collez-le à nouveau.", f.view(2))
		return
	}
	id, sub, email := r.PostFormValue("domaine"), strings.ToLower(strings.TrimSpace(r.PostFormValue("sous_domaine"))), strings.TrimSpace(r.PostFormValue("email"))
	var zone cloudflare.Zone
	for _, z := range h.zones {
		if z.ID == id {
			zone = z
		}
	}
	if zone.ID == "" || sub == "" {
		f.zonesPage(w, r, http.StatusBadRequest, "Choisissez un domaine et un sous-domaine.", id, sub, email)
		return
	}
	if _, err := cloudflare.CleanEmail(email); err != nil {
		f.zonesPage(w, r, http.StatusBadRequest, sentence(err.Error()), id, sub, email)
		return
	}
	// Une fois la création lancée, elle va au bout même si la page est fermée.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 90*time.Second)
	defer cancel()
	address, err := s.Host.CreateTunnel(ctx, h.token, zone, strings.TrimSuffix(sub, ".")+"."+zone.Name)
	var access cloudflare.Access
	_, linked := s.Access()
	if err == nil && (address != s.Address() || !linked) {
		access, err = s.Host.Protect(ctx, h.token, zone, hostOf(address), email)
	}
	if err != nil {
		status := http.StatusBadGateway
		var taken *cloudflare.TakenError
		var conflict *cloudflare.ConflictError
		if errors.As(err, &taken) || errors.As(err, &conflict) {
			status = http.StatusConflict
		}
		f.zonesPage(w, r, status, sentence(err.Error()), id, sub, email)
		return
	}
	s.wizard.drop(h.token) // Il a servi une fois : il est oublié.
	if address == s.Address() && linked {
		f.clear()
		s.flash(r, "Cette adresse est déjà celle du relais.")
		f.back(w, r)
		return
	}
	if f.await(w, r, address, false, &access) {
		f.next(w, r, address)
	}
}

// next passe à la vérification. Si l'adresse ne change pas, elle se fait tout de suite : Cloudflare
// garde déjà /admin et couperait la page suivante.
func (f *addressFlow) next(w http.ResponseWriter, r *http.Request, address string) {
	if address == f.s.Address() {
		f.verify(w, r)
		return
	}
	f.back(w, r)
}

// protect crée l'application Access avec un jeton d'API, oublié aussitôt.
func (f *addressFlow) protect(w http.ResponseWriter, r *http.Request) {
	s, address := f.s, f.target()
	host := hostOf(address)
	if host == "" {
		f.back(w, r)
		return
	}
	v := f.view(3)
	v.Email = strings.TrimSpace(r.PostFormValue("email"))
	fail := func(status int, err error) { f.accessPage(w, r, status, sentence(err.Error()), v) }
	email, err := cloudflare.CleanEmail(v.Email)
	if err != nil {
		fail(http.StatusBadRequest, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 90*time.Second)
	defer cancel()
	token := strings.TrimSpace(r.PostFormValue("jeton"))
	zones, err := s.Host.Zones(ctx, token)
	if err != nil {
		fail(http.StatusBadRequest, err)
		return
	}
	zone, ok := cloudflare.ZoneOf(zones, host)
	if !ok {
		fail(http.StatusBadRequest, errors.New("ce jeton ne voit pas le domaine de "+host+" : ajoutez ce domaine au jeton"))
		return
	}
	access, err := s.Host.Protect(ctx, token, zone, host, email)
	if err != nil {
		status := http.StatusBadGateway
		var conflict *cloudflare.ConflictError
		if errors.As(err, &conflict) {
			status = http.StatusConflict
		}
		fail(status, err)
		return
	}
	f.keep(w, r, address, access)
}

// manual relie une application Access créée à la main.
func (f *addressFlow) manual(w http.ResponseWriter, r *http.Request) {
	address := f.target()
	if hostOf(address) == "" {
		f.back(w, r)
		return
	}
	access, err := cloudflare.NewAccess(r.PostFormValue("equipe"), r.PostFormValue("aud"))
	if err != nil {
		v := f.view(3)
		v.Team, v.AUD = r.PostFormValue("equipe"), r.PostFormValue("aud")
		f.accessPage(w, r, http.StatusBadRequest, sentence(err.Error()), v)
		return
	}
	f.keep(w, r, address, access)
}

func (f *addressFlow) keep(w http.ResponseWriter, r *http.Request, address string, access cloudflare.Access) {
	external := store.Setting(f.s.DB, keyExternal) != ""
	if f.only {
		external = false
		f.s.Host.AddressCancelled() // Un changement d'adresse commencé est abandonné.
	}
	if f.await(w, r, address, external, &access) {
		f.next(w, r, address)
	}
}

// await enregistre une adresse à vérifier, et ce qui garde son administration (nil : pas encore choisi).
func (f *addressFlow) await(w http.ResponseWriter, r *http.Request, address string, external bool, access *cloudflare.Access) bool {
	ext, guard := "", ""
	if external {
		ext = "1"
	}
	if access != nil {
		b, _ := json.Marshal(access) // Deux textes : jamais d'erreur.
		guard = string(b)
	}
	err := f.s.DB.Tx(func(tx *sql.Tx) error {
		return errors.Join(store.SetSetting(tx, KeyPending, address), store.SetSetting(tx, keyExternal, ext), store.SetSetting(tx, keySeen, ""), store.SetSetting(tx, keyAccessPending, guard))
	})
	if err != nil {
		f.s.Log.Error("adresse", "erreur", err.Error())
		f.show(w, r, http.StatusServiceUnavailable, "Erreur interne : réessayez.")
		return false
	}
	return true
}

func (f *addressFlow) clear() {
	for _, k := range []string{KeyPending, keyExternal, keySeen, keyAccessPending} {
		if err := store.SetSetting(f.s.DB, k, ""); err != nil {
			f.s.Log.Error("adresse", "erreur", err.Error())
		}
	}
}

func (f *addressFlow) existing(w http.ResponseWriter, r *http.Request) {
	if f.await(w, r, waiting, true, nil) {
		f.back(w, r)
	}
}

func (f *addressFlow) confirm(w http.ResponseWriter, r *http.Request) {
	s := f.s
	seen := store.Setting(s.DB, keySeen)
	if store.Setting(s.DB, KeyPending) != waiting || seen == "" || r.PostFormValue("domaine") != seen {
		f.show(w, r, http.StatusConflict, "L'adresse détectée a changé : vérifiez-la.")
		return
	}
	if f.await(w, r, "https://"+seen, true, nil) {
		f.back(w, r)
	}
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
	access, ok := readAccess(s.DB, keyAccessPending)
	if !ok || f.only && address != s.Address() {
		f.back(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 75*time.Second)
	defer cancel()
	if err := s.Host.Verify(ctx, address, access); err != nil {
		f.show(w, r, http.StatusBadGateway, sentence(err.Error()))
		return
	}
	first, moved := !s.Installed(), address != s.Address()
	external := store.Setting(s.DB, keyExternal) != ""
	now := strconv.FormatInt(s.Now().Unix(), 10)
	err := s.DB.Tx(func(tx *sql.Tx) error {
		if store.Setting(tx, KeyPending) != address {
			return errors.New("l'adresse a changé pendant la vérification")
		}
		set := map[string]string{KeyAddress: address, KeyPending: "", keyExternal: "", keySeen: "", keyAccess: store.Setting(tx, keyAccessPending), keyAccessPending: "", KeyPassword: "", "code_hash": ""}
		if guard, ok := readAccess(tx, keyAccessPending); !ok || guard != access {
			return errors.New("la connexion a changé pendant la vérification")
		}
		if moved {
			set[KeyAddressed] = now
		}
		if first {
			set[KeyInstalled] = now
		}
		for k, v := range set {
			if err := store.SetSetting(tx, k, v); err != nil {
				return err
			}
		}
		_, err := tx.Exec("DELETE FROM sessions") // Tout le monde repasse par Cloudflare.
		return err
	})
	if err != nil {
		s.Log.Error("adresse", "erreur", err.Error())
		f.show(w, r, http.StatusServiceUnavailable, "L'adresse n'a pas pu être enregistrée : réessayez.")
		return
	}
	s.Log.Info("administration reliée à Cloudflare", "équipe", access.Team)
	if moved {
		s.Log.Info("adresse publique enregistrée", "adresse", address)
		s.Host.AddressConfirmed(address, external)
	}
	v := f.view(5)
	v.Current, v.Only = address, !moved
	s.render(w, r, http.StatusOK, "adresse-fin", View{Title: "C'est prêt", Data: v})
	if first {
		s.Host.Finished()
	}
}
