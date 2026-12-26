package web

import (
	"errors"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/flocom/supplyharbor/internal/relay"
	"github.com/flocom/supplyharbor/internal/supplier"
)

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }

// accountView est un compte prêt à afficher. Les secrets de relay.Account ne sont pas lisibles d'ici.
type accountView struct {
	*relay.Account
	On        bool
	PauseEnd  int64
	Limit     int64 // date limite de reconnexion
	Soon      bool
	Shops     []string
	Open      int
	Last      int64
	LowPoints bool
}

// Tag résume l'état du compte.
func (a *accountView) Tag() label {
	switch {
	case a.Disabled:
		return label{"Désactivé", "warn"}
	case a.SuspendedAt > 0:
		return label{"Suspendu par CJ", "bad"}
	case !a.On && a.Supplier == supplier.AliExpress && a.ExtID == "" && a.Limit == 0:
		return label{"À connecter", "warn"}
	case !a.On:
		return label{"À reconnecter", "bad"}
	case a.Stopped:
		return label{"Achats arrêtés", "bad"}
	case a.PauseEnd > 0:
		return label{"Lectures en pause", "warn"}
	}
	return label{"En service", "ok"}
}

func (s *Server) accountView(a *relay.Account, shops []*relay.Shop) (*accountView, error) {
	now := s.Now()
	v := &accountView{Account: a, On: a.Connected(now), Limit: a.Deadline()}
	v.Soon = v.Limit > 0 && v.Limit-now.Unix() < 7*24*3600
	if t := s.Relay.PauseOf(a); !t.IsZero() {
		v.PauseEnd = t.Unix()
	}
	v.LowPoints = a.PointsLeft >= 0 && a.PointsTotal > 0 && a.PointsLeft*5 < a.PointsTotal
	for _, h := range shops {
		if h.AccountFor(a.Supplier) == a.ID {
			v.Shops = append(v.Shops, h.Name)
		}
	}
	v.Last = s.Relay.LastPurchase(a.ID)
	var err error
	v.Open, err = s.Relay.OpenOrders(a.ID)
	return v, err
}

func (s *Server) accountViews(sup string, shops []*relay.Shop) ([]*accountView, error) {
	list, err := s.Relay.Accounts(sup)
	if err != nil {
		return nil, err
	}
	var out []*accountView
	for _, a := range list {
		v, err := s.accountView(a, shops)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

type accountsData struct {
	Callback string
	Apps     []relay.App
	AE, CJ   []*accountView
	CJInUse  []string
	Used     int
	IP       string
}

type accountData struct {
	A         *accountView
	Caps      capView
	Threshold string
	Levels    []int
	IP        string
}

func (s *Server) accountRoutes(on func(string, http.HandlerFunc)) {
	const list, one = "/admin/comptes", "/admin/comptes/{id}"
	on("GET /admin/comptes", s.accounts)
	on("GET /admin/comptes/{id}", s.account)
	on("POST /admin/applications", s.do(list, func(r *http.Request, _ int64) (string, string, error) {
		ms, err := rate(r)
		if err != nil {
			return "", "", err
		}
		_, err = s.Relay.SaveApp(0, r.PostFormValue("name"), r.PostFormValue("app_key"), r.PostFormValue("app_secret"), ms)
		return "", "Application ajoutée. Ajoutez maintenant un compte acheteur.", err
	}))
	on("POST /admin/applications/{id}", s.do(list, func(r *http.Request, id int64) (string, string, error) {
		ms, err := rate(r)
		if err != nil {
			return "", "", err
		}
		_, err = s.Relay.SaveApp(id, r.PostFormValue("name"), "", r.PostFormValue("app_secret"), ms)
		return "", "Application enregistrée.", err
	}))
	on("POST /admin/applications/{id}/supprimer", s.do(list, func(_ *http.Request, id int64) (string, string, error) {
		return "", "Application supprimée.", s.Relay.DeleteApp(id)
	}))
	on("POST /admin/comptes/aliexpress", s.do(list, func(r *http.Request, _ int64) (string, string, error) {
		id, err := s.Relay.AddAliExpress(r.PostFormValue("name"), formID(r, "app"))
		return list + "/" + strconv.FormatInt(id, 10), "Compte ajouté. Il reste à le connecter.", err
	}))
	on("POST /admin/comptes/cj", s.do(list, func(r *http.Request, _ int64) (string, string, error) {
		id, err := s.Relay.AddCJ(r.PostFormValue("name"), r.PostFormValue("api_key"), int(formID(r, "level")), checked(r, "whitelist"))
		return list + "/" + strconv.FormatInt(id, 10), "Compte ajouté. Testez-le.", err
	}))
	on("POST /admin/comptes/{id}", s.do(one, func(r *http.Request, id int64) (string, string, error) {
		low := int64(0)
		if t := strings.TrimSpace(r.PostFormValue("balance_min")); t != "" {
			n, err := parseMoney(t)
			if err != nil {
				return "", "", errors.New("solde minimum invalide")
			}
			low = n
		}
		return "", "Compte enregistré.", s.Relay.UpdateAccount(id, r.PostFormValue("name"), r.PostFormValue("api_key"), int(formID(r, "level")), checked(r, "whitelist"), low)
	}))
	on("POST /admin/comptes/{id}/connecter", s.connect)
	on("POST /admin/comptes/{id}/tester", s.do(one, func(r *http.Request, id int64) (string, string, error) {
		text, err := s.Relay.Test(r.Context(), id)
		return "", text, err
	}))
	on("POST /admin/comptes/{id}/solde", s.do(one, func(r *http.Request, id int64) (string, string, error) {
		a, err := s.Relay.Account(id)
		if err != nil || a == nil || a.Supplier != supplier.CJ || a.DeletedAt > 0 {
			return "", "", errors.Join(err, errors.New("compte CJ inconnu"))
		}
		cents, err := s.Relay.Balance(r.Context(), a)
		return "", "Solde CJ : " + relay.Money(cents) + " USD.", err
	}))
	on("POST /admin/comptes/{id}/webhook", s.do(one, func(r *http.Request, id int64) (string, string, error) {
		return "", "Adresse des webhooks enregistrée chez CJ.", s.Relay.RegisterWebhook(r.Context(), id)
	}))
	on("POST /admin/comptes/{id}/reactive", s.do(one, func(_ *http.Request, id int64) (string, string, error) {
		return "", "Compte remis en service. Testez-le.", s.Relay.Reactivate(id)
	}))
	on("POST /admin/comptes/{id}/pause", s.do(one, func(_ *http.Request, id int64) (string, string, error) {
		a, err := s.Relay.Account(id)
		if err != nil || a == nil {
			return "", "", errors.Join(err, errors.New("compte inconnu"))
		}
		return "", "Pause levée.", s.Relay.ClearPause(a)
	}))
	on("POST /admin/comptes/{id}/desactiver", s.do(one, func(r *http.Request, id int64) (string, string, error) {
		if r.PostFormValue("on") == "1" {
			return "", "Compte désactivé. Le suivi de ses commandes continue.", s.Relay.SetDisabled(id, true)
		}
		return "", "Compte réactivé.", s.Relay.SetDisabled(id, false)
	}))
	on("POST /admin/comptes/{id}/arret", s.do(one, func(r *http.Request, id int64) (string, string, error) {
		if r.PostFormValue("on") == "1" {
			return "", "Achats de ce compte arrêtés.", s.Relay.SetStopped(id, true)
		}
		return "", "Achats de ce compte repris.", s.Relay.SetStopped(id, false)
	}))
	on("POST /admin/comptes/{id}/plafonds", s.do(one, s.saveCaps(relay.CapAccount)))
	on("POST /admin/comptes/{id}/supprimer", s.do(one, func(_ *http.Request, id int64) (string, string, error) {
		return list, "Compte supprimé.", s.Relay.DeleteAccount(id)
	}))
}

func rate(r *http.Request) (int64, error) {
	t := strings.TrimSpace(r.PostFormValue("rate_ms"))
	if t == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil || n <= 0 {
		return 0, errors.New("rythme invalide : un nombre de millisecondes")
	}
	return n, nil
}

func (s *Server) accounts(w http.ResponseWriter, r *http.Request) {
	d := accountsData{Callback: s.Relay.CallbackURL()}
	shops, err := s.Relay.Shops()
	if err == nil {
		d.Apps, err = s.Relay.Apps()
	}
	if err == nil {
		d.AE, err = s.accountViews(supplier.AliExpress, shops)
	}
	if err == nil {
		d.CJ, err = s.accountViews(supplier.CJ, shops)
	}
	if err == nil {
		d.CJInUse, err = s.Relay.CJInUse()
	}
	if err != nil {
		s.broken(w, r, err)
		return
	}
	d.Used = len(d.CJInUse)
	d.IP = s.Host.PublicIP(r.Context())
	s.page(w, r, "comptes", View{Title: "Comptes fournisseurs", Nav: "comptes", Data: d})
}

func (s *Server) account(w http.ResponseWriter, r *http.Request) {
	id, _ := pathID(r)
	a, err := s.Relay.Account(id)
	if err != nil {
		s.broken(w, r, err)
		return
	}
	if a == nil || a.DeletedAt > 0 {
		s.missing(w, r)
		return
	}
	shops, err := s.Relay.Shops()
	if err != nil {
		s.broken(w, r, err)
		return
	}
	d := accountData{Levels: []int{1, 2, 4, 6}}
	if d.A, err = s.accountView(a, shops); err != nil {
		s.broken(w, r, err)
		return
	}
	if a.Supplier == supplier.CJ {
		d.IP = s.Host.PublicIP(r.Context())
	}
	if a.BalanceMin > 0 {
		d.Threshold = relay.Money(a.BalanceMin)
	}
	if d.Caps, err = s.capView(relay.CapAccount, id, r.URL.Path+"/plafonds", s.session(r).csrf); err != nil {
		s.broken(w, r, err)
		return
	}
	s.page(w, r, "compte", View{Title: a.Name + " (" + supplierName(a.Supplier) + ")", Nav: "comptes", Data: d})
}

type connectData struct {
	Name, URL, Label string
	Back             int64
}

// connect prépare l'autorisation. Le lien vers AliExpress est un simple lien : la règle form-action
// de la page interdit de sortir du relais depuis un formulaire.
func (s *Server) connect(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		s.missing(w, r)
		return
	}
	address, err := s.Relay.StartAuth(id, s.session(r).token)
	if err == nil {
		if u, e := url.Parse(address); e != nil || u.Host == "" {
			err = errors.New("adresse AliExpress invalide")
		}
	}
	if err != nil {
		s.flash(r, "!"+sentence(err.Error()))
		http.Redirect(w, r, "/admin/comptes", http.StatusSeeOther)
		return
	}
	a, err := s.Relay.Account(id)
	if err != nil || a == nil {
		s.missing(w, r)
		return
	}
	s.page(w, r, "connecter", View{Title: "Connecter « " + a.Name + " »", Nav: "comptes", Data: connectData{a.Name, address, a.ExtLabel, id}})
}
