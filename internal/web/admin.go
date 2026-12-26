package web

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/flocom/supplyharbor/internal/relay"
	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/supplier"
)

// KeySaved : date à laquelle l'administrateur a téléchargé la clé de chiffrement.
const KeySaved = "cle_telechargee"

func (s *Server) adminRoutes(mux *http.ServeMux) {
	login := func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin/connexion", http.StatusSeeOther)
	}
	on := func(pattern string, h http.HandlerFunc) { mux.HandleFunc(pattern, s.protect(scopeAdmin, login, h)) }

	mux.HandleFunc("GET /admin/connexion", s.loginPage)
	mux.HandleFunc("POST /admin/connexion", s.login)
	mux.HandleFunc("GET /admin/oubli", s.forgotPage)
	mux.HandleFunc("POST /admin/oubli", s.forgot)
	on("POST /admin/deconnexion", func(w http.ResponseWriter, r *http.Request) {
		s.logout(w, r)
		login(w, r)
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
		return "Relais"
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

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if x := s.session(r); x != nil && x.scope == scopeAdmin {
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
	if err := s.open(w, r, scopeAdmin); err != nil {
		s.broken(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) forgotPage(w http.ResponseWriter, r *http.Request) {
	s.render(w, r, http.StatusOK, "oubli", View{Title: "Mot de passe oublié"})
}

func (s *Server) forgot(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxForm)
	fail := func(status int, text string) {
		s.render(w, r, status, "oubli", View{Title: "Mot de passe oublié", Error: text})
	}
	if !sameSite(r) {
		fail(http.StatusForbidden, "Demande refusée : ouvrez cette page directement.")
		return
	}
	pw, err := newPassword(r) // Avant le code : une faute de frappe ne doit pas le consommer.
	if err != nil {
		fail(http.StatusBadRequest, sentence(err.Error()))
		return
	}
	if !s.mayTry(r) {
		fail(http.StatusTooManyRequests, tooMany)
		return
	}
	res, err := s.useCode(CodePassword, r.PostFormValue("code"))
	if err != nil {
		s.broken(w, r, err)
		return
	}
	switch res {
	case codeOK:
	case codeWrong:
		fail(http.StatusUnauthorized, "Code incorrect.")
		return
	case codeExhausted:
		fail(http.StatusUnauthorized, "Code incorrect. Après 5 essais, il est annulé : demandez-en un nouveau avec la commande.")
		return
	default:
		fail(http.StatusUnauthorized, "Aucun code valable. Lancez la commande pour en obtenir un nouveau.")
		return
	}
	if err := s.SetPassword(pw); err != nil {
		s.broken(w, r, err)
		return
	}
	s.limits.reset("mdp:" + client(r))
	if err := s.open(w, r, scopeAdmin); err != nil {
		s.broken(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

// newPassword lit un nouveau mot de passe saisi deux fois.
func newPassword(r *http.Request) (string, error) {
	pw := r.PostFormValue("new_password")
	if len([]rune(pw)) < minPassword {
		return "", errors.New("choisissez un mot de passe d'au moins " + strconv.Itoa(minPassword) + " caractères")
	}
	if len(pw) > 200 {
		return "", errors.New("mot de passe trop long")
	}
	if pw != r.PostFormValue("new_password2") {
		return "", errors.New("les deux mots de passe sont différents")
	}
	return pw, nil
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
	KeySaved bool
}

func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	d := homeData{Stopped: s.Relay.Stopped(), Address: s.Address(), KeySaved: store.Setting(s.DB, KeySaved) != ""}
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
	Address   string
	Tunnel    string
	Chat      string
	Telegram  bool
	Zone      string
	Zones     []string
	KeySaved  bool
	KeyAt     int64
	Backups   []string
	Version   string
	Manual    bool // mises à jour automatiques coupées
	MinLength int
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
	on("POST /admin/reglages/motdepasse", s.changePassword)
	on("POST /admin/reglages/cle", s.downloadKey)
}

func (s *Server) settings(w http.ResponseWriter, r *http.Request) {
	d := settingData{
		Address: s.Address(), Tunnel: s.Host.TunnelState(), Version: s.Host.Version(), Manual: store.Setting(s.DB, KeyManualUpdate) != "", Zone: s.Relay.Zone().String(), MinLength: minPassword,
		Zones: []string{"Europe/Paris", "Europe/Brussels", "Europe/Zurich", "America/Montreal", "America/Guadeloupe", "America/Martinique", "America/Cayenne", "Indian/Reunion", "Pacific/Noumea", "Pacific/Tahiti", "Asia/Bangkok", "Etc/UTC"},
	}
	d.Chat, d.Telegram = s.Relay.Telegram()
	d.KeyAt, _ = strconv.ParseInt(store.Setting(s.DB, KeySaved), 10, 64)
	d.KeySaved = d.KeyAt > 0
	if s.Relay.BackupDir != "" {
		var err error
		if d.Backups, err = store.Backups(s.Relay.BackupDir); err != nil {
			s.broken(w, r, err)
			return
		}
	}
	s.page(w, r, "reglages", View{Title: "Réglages", Nav: "reglages", Data: d})
}

func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	fail := func(text string) {
		s.flash(r, "!"+text)
		http.Redirect(w, r, "/admin/reglages", http.StatusSeeOther)
	}
	pw, err := newPassword(r)
	if err != nil {
		fail(sentence(err.Error()))
		return
	}
	if !s.mayTry(r) {
		fail(tooMany)
		return
	}
	if !s.CheckPassword(r.PostFormValue("password")) {
		fail("Mot de passe actuel incorrect.")
		return
	}
	s.limits.reset("mdp:" + client(r))
	if err := s.SetPassword(pw); err != nil {
		s.broken(w, r, err)
		return
	}
	if err := s.open(w, r, scopeAdmin); err != nil {
		s.broken(w, r, err)
		return
	}
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

var errKeyTaken = errors.New("la clé a déjà été téléchargée")

// downloadKey donne la clé de chiffrement, une seule fois, après une nouvelle saisie du mot de passe.
func (s *Server) downloadKey(w http.ResponseWriter, r *http.Request) {
	fail := func(text string) {
		s.flash(r, "!"+text)
		http.Redirect(w, r, "/admin/reglages", http.StatusSeeOther)
	}
	if !s.mayTry(r) {
		fail(tooMany)
		return
	}
	if !s.CheckPassword(r.PostFormValue("password")) {
		fail("Mot de passe incorrect : la clé n'a pas été donnée.")
		return
	}
	s.limits.reset("mdp:" + client(r))
	err := s.DB.Tx(func(tx *sql.Tx) error {
		if store.Setting(tx, KeySaved) != "" {
			return errKeyTaken
		}
		return store.SetSetting(tx, KeySaved, strconv.FormatInt(s.Now().Unix(), 10))
	})
	if errors.Is(err, errKeyTaken) {
		fail("La clé a déjà été téléchargée. Pour la relire, passez par le serveur : le README donne la commande.")
		return
	}
	if err != nil {
		s.broken(w, r, err)
		return
	}
	s.Log.Warn("clé de chiffrement téléchargée par l'administrateur")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="supplyharbor-cle-secrete.txt"`)
	_, _ = w.Write([]byte(s.Vault.Text() + "\n"))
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
