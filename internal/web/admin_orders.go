package web

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/flocom/supplyharbor/internal/relay"
)

type option struct{ Value, Text string }

type ordersData struct {
	*names
	Orders []*relay.Order
	Shops  []*relay.Shop
	States []option
	Picked string
	ShopID int64
	Limit  int
	Full   bool
}

type orderData struct {
	*names
	O *relay.Order
}

type hooksData struct {
	*names
	Failed, Unassigned, Recent []*relay.Webhook
	Shops                      []*relay.Shop
}

type pauseRow struct {
	Name  string
	Until int64
}

type activityData struct {
	*names
	Days   []relay.CallRow
	Day    string // jour détaillé
	Calls  []relay.CallRow
	Errors []relay.ErrorRow
	Pauses []pauseRow
	Chart  chart
}

const orderLimit = 200

func (s *Server) orderRoutes(on func(string, http.HandlerFunc)) {
	on("GET /admin/commandes", s.orders)
	on("GET /admin/commandes/{id}", s.order)
	on("POST /admin/commandes/{id}/creee", s.do("/admin/commandes/{id}", func(r *http.Request, id int64) (string, string, error) {
		numbers := strings.FieldsFunc(r.PostFormValue("numbers"), func(c rune) bool { return strings.ContainsRune(" ,;\t\r\n", c) })
		if len(numbers) == 0 {
			return "", "", errors.New("indiquez le numéro de commande du fournisseur")
		}
		return "", "Commande marquée « créée ». Son suivi reprend.", s.Relay.Resolve(id, numbers)
	}))
	on("POST /admin/commandes/{id}/non-creee", s.do("/admin/commandes/{id}", func(_ *http.Request, id int64) (string, string, error) {
		return "", "Commande marquée « non créée ». La boutique peut la repasser.", s.Relay.Resolve(id, nil)
	}))

	const hooks = "/admin/webhooks"
	on("GET /admin/webhooks", s.webhooks)
	on("POST /admin/webhooks/{id}/relancer", s.do(hooks, func(_ *http.Request, id int64) (string, string, error) {
		return "", "Message relancé.", s.Relay.Retry(id)
	}))
	on("POST /admin/webhooks/{id}/effacer", s.do(hooks, func(_ *http.Request, id int64) (string, string, error) {
		return "", "Message effacé.", s.Relay.Discard(id)
	}))
	on("POST /admin/webhooks/{id}/attribuer", s.do(hooks, func(r *http.Request, id int64) (string, string, error) {
		return "", "Message attribué. Il part vers la boutique.", s.Relay.Assign(id, formID(r, "shop"))
	}))
	on("GET /admin/activite", s.activity)
}

func (s *Server) orders(w http.ResponseWriter, r *http.Request) {
	d := ordersData{names: s.names(), Picked: r.URL.Query().Get("etat"), Limit: orderLimit}
	d.ShopID, _ = strconv.ParseInt(r.URL.Query().Get("boutique"), 10, 64)
	if _, ok := stateLabels[d.Picked]; !ok {
		d.Picked = ""
	}
	for _, st := range []string{relay.Uncertain, relay.Created, relay.Paid, relay.Refused, relay.Sent, relay.Prepared} {
		d.States = append(d.States, option{st, stateLabels[st].Text})
	}
	var err error
	if d.Shops, err = s.Relay.Shops(); err == nil {
		d.Orders, err = s.Relay.Orders(d.Picked, d.ShopID, orderLimit)
	}
	if err != nil {
		s.broken(w, r, err)
		return
	}
	d.Full = len(d.Orders) == orderLimit
	s.page(w, r, "commandes", View{Title: "Commandes", Nav: "commandes", Data: d})
}

func (s *Server) order(w http.ResponseWriter, r *http.Request) {
	id, _ := pathID(r)
	o, err := s.Relay.Order(id)
	if err != nil {
		s.broken(w, r, err)
		return
	}
	if o == nil {
		s.missing(w, r)
		return
	}
	s.page(w, r, "commande", View{Title: "Commande " + o.Reference, Nav: "commandes", Data: orderData{s.names(), o}})
}

func (s *Server) webhooks(w http.ResponseWriter, r *http.Request) {
	d := hooksData{names: s.names()}
	var err error
	if d.Failed, err = s.Relay.Webhooks(relay.HookFailed, 100); err == nil {
		d.Unassigned, err = s.Relay.Webhooks(relay.HookUnassigned, 100)
	}
	if err == nil {
		d.Recent, err = s.Relay.Webhooks("", 50)
	}
	if err == nil {
		d.Shops, err = s.Relay.Shops()
	}
	if err != nil {
		s.broken(w, r, err)
		return
	}
	s.page(w, r, "webhooks", View{Title: "Webhooks CJ", Nav: "webhooks", Data: d})
}

// Hook décrit l'état d'un webhook.
func (hooksData) Hook(state string) label {
	switch state {
	case relay.HookPending:
		return label{"En attente", "warn"}
	case relay.HookDelivered:
		return label{"Transmis", "ok"}
	case relay.HookFailed:
		return label{"En échec", "bad"}
	case relay.HookUnassigned:
		return label{"À attribuer", "bad"}
	case relay.HookExpired:
		return label{"Effacé", ""}
	}
	return label{state, ""}
}

func (s *Server) activity(w http.ResponseWriter, r *http.Request) {
	d := activityData{names: s.names()}
	var err error
	if d.Days, err = s.Relay.Calls("", chartDays); err == nil {
		for _, x := range d.Days { // Le jour demandé s'il existe, sinon le plus récent.
			if d.Day == "" || x.Day == r.URL.Query().Get("jour") {
				d.Day = x.Day
			}
		}
	}
	if err == nil && d.Day != "" {
		d.Calls, err = s.Relay.Calls(d.Day, 0)
	}
	if err == nil {
		d.Errors, err = s.Relay.Errors(100)
	}
	accounts, err2 := s.Relay.Accounts("")
	if err = errors.Join(err, err2); err != nil {
		s.broken(w, r, err)
		return
	}
	d.Chart = newChart(d.Days, s.Now().In(s.Relay.Zone()), d.Day)
	seen := map[string]bool{} // Une pause vaut pour toute l'application : une seule ligne.
	for _, a := range accounts {
		name := a.Name
		if a.AppName != "" {
			name = "Application « " + a.AppName + " »"
		}
		if t := s.Relay.PauseOf(a); !t.IsZero() && !seen[name] {
			seen[name] = true
			d.Pauses = append(d.Pauses, pauseRow{name, t.Unix()})
		}
	}
	s.page(w, r, "activite", View{Title: "Activité", Nav: "activite", Data: d})
}
