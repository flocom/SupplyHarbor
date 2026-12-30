package web

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/flocom/supplyharbor/internal/relay"
	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/supplier"
)

func (s *Server) adminRoutes(mux *http.ServeMux) {
	on := func(pattern string, h http.HandlerFunc) { mux.HandleFunc(pattern, s.protect(scopeAdmin, s.denied, h)) }

	mux.HandleFunc("GET /admin/connexion", s.loginPage)
	mux.HandleFunc("POST /admin/connexion", s.login)
	on("POST /admin/deconnexion", func(w http.ResponseWriter, r *http.Request) {
		s.logout(w, r)
		http.Redirect(w, r, "/admin/connexion", http.StatusSeeOther)
	})
	on("/admin/", func(w http.ResponseWriter, r *http.Request) {
		s.message(w, r, http.StatusNotFound, "Page introuvable", "Cette page n'existe pas.")
	})
	on("GET /admin", s.home)
	on("POST /admin/arret", s.do("/admin", s.stopAll))
	on("POST /admin/alertes/{id}/fermer", s.do("/admin", func(_ *http.Request, id int64) (string, string, error) {
		return "", "Alerte fermée.", s.Relay.CloseAlert(id)
	}))
	on("POST /admin/alertes/fermer", s.do("/admin", func(*http.Request, int64) (string, string, error) {
		return "", "Alertes fermées.", s.Relay.CloseAlert(0)
	}))

	s.accountRoutes(on)
	s.shopRoutes(on)
	s.orderRoutes(on)
	s.settingRoutes(on)
	s.addressRoutes(mux)
}

// action traite un formulaire. to : page suivante (” : celle par défaut) ; done : message affiché.
type action func(r *http.Request, id int64) (to, done string, err error)

// do exécute une action puis redirige. « {id} » dans back est remplacé par l'identifiant de l'adresse.
func (s *Server) do(back string, fn action) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(r)
		if !ok {
			s.message(w, r, http.StatusNotFound, "Page introuvable", "Cette page n'existe pas.")
			return
		}
		to, done, err := fn(r, id)
		if err != nil {
			s.flash(r, "!"+sentence(err.Error()))
		} else if done != "" {
			s.flash(r, done)
			s.noted(r, to, done)
		}
		if to == "" || err != nil {
			to = strings.ReplaceAll(back, "{id}", strconv.FormatInt(id, 10))
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
	}
}

func pathID(r *http.Request) (int64, bool) {
	v := r.PathValue("id")
	if v == "" {
		return 0, true
	}
	id, err := strconv.ParseInt(v, 10, 64)
	return id, err == nil && id > 0
}

func formID(r *http.Request, field string) int64 {
	id, _ := strconv.ParseInt(r.PostFormValue(field), 10, 64)
	return id
}

func checked(r *http.Request, field string) bool { return r.PostFormValue(field) != "" }

// page affiche une page de l'administration, avec le message laissé par l'action précédente.
func (s *Server) page(w http.ResponseWriter, r *http.Request, name string, v View) {
	if x := s.session(r); x != nil {
		t := s.takeFlash(x.hash)
		if e, bad := strings.CutPrefix(t, "!"); bad {
			v.Error = e
		} else {
			v.Flash = t
		}
	}
	s.render(w, r, http.StatusOK, name, v)
}

func (s *Server) broken(w http.ResponseWriter, r *http.Request, err error) {
	s.Log.Error("administration", "chemin", s.route(r), "erreur", err.Error())
	s.message(w, r, http.StatusInternalServerError, "Erreur interne", "La page n'a pas pu être préparée. Réessayez ; les journaux du conteneur donnent la raison.")
}

func (s *Server) missing(w http.ResponseWriter, r *http.Request) {
	s.message(w, r, http.StatusNotFound, "Introuvable", "Cet élément n'existe pas ou plus.")
}

// names donne les noms des comptes et boutiques dans les tableaux.
type names struct {
	s        *Server
	accounts map[int64]string
	shops    map[int64]string
}

func (s *Server) names() *names {
	return &names{s: s, accounts: map[int64]string{}, shops: map[int64]string{}}
}

// Account nomme un compte, même supprimé.
func (n *names) Account(id int64) string {
	if t, ok := n.accounts[id]; ok {
		return t
	}
	t := "—"
	if a, err := n.s.Relay.Account(id); err == nil && a != nil {
		t = a.Name
		if a.DeletedAt > 0 {
			t += " (supprimé)"
		}
	}
	n.accounts[id] = t
	return t
}

// Shop nomme une boutique. 0 : le relais lui-même.
func (n *names) Shop(id int64) string {
	if id == 0 {
		return "Le relais lui-même"
	}
	if t, ok := n.shops[id]; ok {
		return t
	}
	t := "—"
	if h, err := n.s.Relay.Shop(id); err == nil && h != nil {
		t = h.Name
	}
	n.shops[id] = t
	return t
}

// label est une étiquette colorée.
type label struct{ Text, Class string }

var stateLabels = map[string]label{
	relay.Prepared:  {"En préparation", ""},
	relay.Sent:      {"En cours d'envoi", "warn"},
	relay.Created:   {"Créée", "ok"},
	relay.Paid:      {"Payée", "ok"},
	relay.Refused:   {"Refusée", ""},
	relay.Uncertain: {"Incertaine", "bad"},
}

// State décrit l'état d'une commande.
func (*names) State(state string) label {
	if l, ok := stateLabels[state]; ok {
		return l
	}
	return label{Text: state}
}

// --- Connexion ---

const (
	loginTries  = 5
	loginWindow = 15 * time.Minute
	loginGlobal = 60 // par heure ; au-delà, chaque adresse n'a plus que loginSlow essais
	loginSlow   = 2
)

// mayTry compte un essai de mot de passe. Beaucoup d'essais venus d'ailleurs réduisent le nombre
// d'essais par adresse, sans jamais fermer la porte à l'administrateur.
func (s *Server) mayTry(r *http.Request) bool {
	now := s.Now()
	n := loginTries
	if !s.busy.allow("mdp", loginGlobal, time.Hour, now) {
		n = loginSlow
	}
	return s.limits.allow("mdp:"+client(r), n, loginWindow, now)
}

const tooMany = "Trop d'essais. Attendez 15 minutes, puis recommencez."

// denied répond à qui n'est pas reconnu.
func (s *Server) denied(w http.ResponseWriter, r *http.Request) {
	if s.legacy() {
		http.Redirect(w, r, "/admin/connexion", http.StatusSeeOther)
		return
	}
	s.render(w, r, http.StatusForbidden, "refus", View{Title: "Connexion par Cloudflare"})
}

// legacy : relais installé avant la 1.3.0, encore ouvert par un mot de passe.
func (s *Server) legacy() bool {
	return store.Setting(s.DB, keyAccess) == "" && store.Setting(s.DB, KeyPassword) != ""
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if !s.legacy() || s.identify(w, r) != nil {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
		return
	}
	s.render(w, r, http.StatusOK, "connexion", View{Title: "Connexion"})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxForm)
	fail := func(status int, text string) {
		s.render(w, r, status, "connexion", View{Title: "Connexion", Error: text})
	}
	if !s.legacy() {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
		return
	}
	if !sameSite(r) {
		fail(http.StatusForbidden, "Demande refusée : ouvrez cette page directement.")
		return
	}
	if !s.mayTry(r) {
		fail(http.StatusTooManyRequests, tooMany)
		return
	}
	if !s.CheckPassword(r.PostFormValue("password")) {
		s.Log.Warn("connexion refusée")
		fail(http.StatusUnauthorized, "Mot de passe incorrect.")
		return
	}
	s.limits.reset("mdp:" + client(r))
	if _, err := s.open(w, r, scopeAdmin); err != nil {
		s.broken(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

// --- Accueil ---

type homeData struct {
	Counts   relay.Counts
	Alerts   []relay.Alert
	Accounts []*accountView
	Shops    int
	Stopped  bool
	Tunnel   label
	Address  string
	Legacy   bool
	Chart    chart
	Broken   []*accountView // comptes qui demandent une action
	Recent   []*eventView
}

// Todo compte ce qui attend l'administrateur.
func (d homeData) Todo() int {
	n := len(d.Alerts) + len(d.Broken)
	for _, c := range []int{d.Counts.Uncertain, d.Counts.Unassigned, d.Counts.Failed} {
		n += min(c, 1)
	}
	return n
}

func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	d := homeData{Stopped: s.Relay.Stopped(), Address: s.Address(), Legacy: s.legacy()}
	var err error
	if d.Counts, err = s.Relay.Counts(); err != nil {
		s.broken(w, r, err)
		return
	}
	if d.Alerts, err = s.Relay.Alerts(50); err != nil {
		s.broken(w, r, err)
		return
	}
	shops, err := s.Relay.Shops()
	if err != nil {
		s.broken(w, r, err)
		return
	}
	d.Shops = len(shops)
	if d.Accounts, err = s.accountViews("", shops); err != nil {
		s.broken(w, r, err)
		return
	}
	for _, a := range d.Accounts {
		if a.Tag().Class == "bad" || a.Tag().Text == "À connecter" || a.Soon {
			d.Broken = append(d.Broken, a)
		}
	}
	days, err := s.Relay.Calls("", chartDays)
	if err != nil {
		s.broken(w, r, err)
		return
	}
	d.Chart = newChart(days, s.Now().In(s.Relay.Zone()), "")
	recent, err := s.Relay.Journal(relay.Filter{Main: true, Limit: 8})
	if err != nil {
		s.broken(w, r, err)
		return
	}
	d.Recent = s.names().events(recent)
	switch t := s.Host.TunnelState(); t {
	case "connecté":
		d.Tunnel = label{"Tunnel connecté", "ok"}
	case "externe":
		d.Tunnel = label{"Tunnel géré par vous", ""}
	default:
		d.Tunnel = label{"Tunnel " + t, "bad"}
	}
	s.page(w, r, "accueil", View{Title: "Accueil", Nav: "accueil", Data: d})
}

func (s *Server) stopAll(r *http.Request, _ int64) (string, string, error) {
	if r.PostFormValue("on") == "1" {
		return "", "Arrêt d'urgence posé : plus aucun achat ne part.", s.Relay.StopAll(true)
	}
	return "", "Arrêt d'urgence levé : les achats reprennent.", s.Relay.StopAll(false)
}

// --- Réglages ---

// KeyManualUpdate est posé quand les mises à jour automatiques sont coupées.
const KeyManualUpdate = "maj_manuelle"

type settingData struct {
	Address  string
	Tunnel   string
	Chat     string
	Telegram bool
	Zone     string
	Zones    []string
	Backups  []string
	Version  string
	Manual   bool   // mises à jour automatiques coupées
	Team     string // équipe Cloudflare (” : ancien mot de passe)
	Who      string
}

func (s *Server) settingRoutes(on func(string, http.HandlerFunc)) {
	const back = "/admin/reglages"
	on("GET /admin/reglages", s.settings)
	on("POST /admin/reglages/telegram", s.do(back, func(r *http.Request, _ int64) (string, string, error) {
		if checked(r, "off") {
			return "", "Alertes Telegram coupées.", s.Relay.SetTelegram("", "")
		}
		chat := strings.TrimSpace(r.PostFormValue("chat"))
		if chat == "" {
			return "", "", errors.New("indiquez le destinataire Telegram")
		}
		return "", "Telegram enregistré. Envoyez un message d'essai pour vérifier.", s.Relay.SetTelegram(strings.TrimSpace(r.PostFormValue("token")), chat)
	}))
	on("POST /admin/reglages/telegram/essai", s.do(back, func(r *http.Request, _ int64) (string, string, error) {
		return "", "Message d'essai envoyé.", s.Relay.SendTelegram(r.Context(), "message d'essai. Les alertes arriveront ici.")
	}))
	on("POST /admin/reglages/fuseau", s.do(back, func(r *http.Request, _ int64) (string, string, error) {
		z := strings.TrimSpace(r.PostFormValue("zone"))
		if strings.EqualFold(z, "UTC") {
			z = "Etc/UTC"
		}
		if _, err := time.LoadLocation(z); err != nil || z == "" || z == "Local" {
			return "", "", errors.New("fuseau inconnu : choisissez par exemple Europe/Paris")
		}
		return "", "Fuseau enregistré.", store.SetSetting(s.DB, "fuseau", z)
	}))
	on("POST /admin/reglages/sauvegarde", s.do(back, func(r *http.Request, _ int64) (string, string, error) {
		return "", "Sauvegarde du jour écrite.", s.Relay.Backup(r.Context())
	}))
	on("POST /admin/reglages/maj", s.do(back, func(r *http.Request, _ int64) (string, string, error) {
		if checked(r, "off") {
			return "", "Mises à jour automatiques coupées.", store.SetSetting(s.DB, KeyManualUpdate, "1")
		}
		return "", "Mises à jour automatiques activées.", store.SetSetting(s.DB, KeyManualUpdate, "")
	}))
	on("POST /admin/reglages/maj/maintenant", s.do(back, func(r *http.Request, _ int64) (string, string, error) {
		done, err := s.Host.UpdateNow(r.Context())
		return "", done, err
	}))
	on("POST /admin/reglages/sauvegarde/telecharger", s.downloadBackup)
}

func (s *Server) settings(w http.ResponseWriter, r *http.Request) {
	d := settingData{
		Address: s.Address(), Tunnel: s.Host.TunnelState(), Version: s.Host.Version(), Manual: store.Setting(s.DB, KeyManualUpdate) != "", Zone: s.Relay.Zone().String(),
		Zones: []string{"Europe/Paris", "Europe/Brussels", "Europe/Zurich", "America/Montreal", "America/Guadeloupe", "America/Martinique", "America/Cayenne", "Indian/Reunion", "Pacific/Noumea", "Pacific/Tahiti", "Asia/Bangkok", "Etc/UTC"},
	}
	if a, ok := s.Access(); ok {
		d.Team, d.Who = a.Team, s.session(r).email
	}
	d.Chat, d.Telegram = s.Relay.Telegram()
	if s.Relay.BackupDir != "" {
		var err error
		if d.Backups, err = store.Backups(s.Relay.BackupDir); err != nil {
			s.broken(w, r, err)
			return
		}
	}
	s.page(w, r, "reglages", View{Title: "Réglages", Nav: "reglages", Data: d})
}

// downloadBackup envoie une sauvegarde. Elle contient la clé : c'est un formulaire, jamais un lien.
func (s *Server) downloadBackup(w http.ResponseWriter, r *http.Request) {
	list, err := store.Backups(s.Relay.BackupDir)
	if err != nil {
		s.broken(w, r, err)
		return
	}
	name := r.PostFormValue("name")
	if !slices.Contains(list, name) {
		s.flash(r, "!Cette sauvegarde n'existe plus.")
		http.Redirect(w, r, "/admin/reglages", http.StatusSeeOther)
		return
	}
	f, err := os.Open(filepath.Join(s.Relay.BackupDir, name))
	if err != nil {
		s.broken(w, r, err)
		return
	}
	defer f.Close()
	s.Log.Warn("sauvegarde téléchargée par l'administrateur", "fichier", name)
	s.noted(r, "", "Sauvegarde téléchargée.")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	_, _ = io.Copy(w, f)
}

// --- Plafonds ---

type capRow struct{ Currency, Amount string }

type capView struct {
	Action string
	CSRF   string
	Count  string
	Rows   []capRow
}

func (s *Server) capView(scope string, id int64, target, csrf string) (capView, error) {
	caps, err := s.Relay.Caps(scope, id)
	v := capView{Action: target, CSRF: csrf}
	if err != nil {
		return v, err
	}
	if n, ok := caps[""]; ok {
		v.Count = strconv.FormatInt(n, 10)
	}
	for _, cur := range sortedKeys(caps) {
		if cur != "" {
			v.Rows = append(v.Rows, capRow{cur, relay.Money(caps[cur])})
		}
	}
	return v, nil
}

// readCaps lit le formulaire des plafonds. Un champ vide retire le plafond.
func readCaps(r *http.Request) (map[string]int64, error) {
	caps := map[string]int64{}
	if t := strings.TrimSpace(r.PostFormValue("count")); t != "" {
		n, err := strconv.ParseInt(t, 10, 32)
		if err != nil || n < 0 {
			return nil, errors.New("nombre d'achats par jour invalide")
		}
		caps[""] = n
	}
	add := func(cur, text string) error {
		cur, text = strings.ToUpper(strings.TrimSpace(cur)), strings.TrimSpace(text)
		if text == "" {
			return nil
		}
		n, err := parseMoney(text)
		if err != nil || len(cur) != 3 {
			return errors.New("plafond en " + cur + " invalide")
		}
		caps[cur] = n
		return nil
	}
	for k, v := range r.PostForm {
		if cur, ok := strings.CutPrefix(k, "cap_"); ok && len(v) > 0 {
			if err := add(cur, v[0]); err != nil {
				return nil, err
			}
		}
	}
	if err := add(r.PostFormValue("new_currency"), r.PostFormValue("new_amount")); err != nil {
		return nil, errors.New("nouvelle devise : 3 lettres (par exemple GBP) et un montant")
	}
	return caps, nil
}

func parseMoney(text string) (int64, error) {
	text = strings.NewReplacer(",", ".", " ", "", " ", "", " ", "").Replace(text)
	return relay.ParseAmount(text)
}

func (s *Server) saveCaps(scope string) action {
	return func(r *http.Request, id int64) (string, string, error) {
		caps, err := readCaps(r)
		if err != nil {
			return "", "", err
		}
		return "", "Plafonds enregistrés.", s.Relay.SetCaps(scope, id, caps)
	}
}

func supplierName(id string) string {
	if id == supplier.CJ {
		return "CJ"
	}
	return "AliExpress"
}
