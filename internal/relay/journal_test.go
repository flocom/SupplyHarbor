package relay

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flocom/supplyharbor/internal/aliexpress"
	"github.com/flocom/supplyharbor/internal/cj"
	"github.com/flocom/supplyharbor/internal/fake"
)

func (e *env) journal(f Filter) []Event {
	e.t.Helper()
	if f.Limit == 0 {
		f.Limit = 100
	}
	list, err := e.Journal(f)
	must(e.t, err)
	return list
}

func find(list []Event, op, result string) *Event {
	for i := range list {
		if list[i].Op == op && (result == "" || list[i].Result == result) {
			return &list[i]
		}
	}
	return nil
}

// Une ligne par demande de boutique, avec sa provenance, sa durée et ses essais.
func TestJournalReads(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", e.ae("Un"), e.cj("Alpha", keyA))
	e.ali.Fail(aliexpress.OpProduct, fake.Limit)
	e.ok(e.buyAE(h, product(1005001)))
	e.ok(e.buyAE(h, product(1005001)))
	e.refuse("forbidden_operation")(e.buyAE(h, aeRead("aliexpress.secret Jeanne Dupont", nil)))
	list := e.journal(Filter{Kind: KindRead, Shop: h.ID})
	if len(list) != 3 {
		t.Fatalf("%d lignes : %+v", len(list), list)
	}
	first, again, no := list[2], list[1], list[0]
	if first.Result != ResultOK || first.Tries != 2 || first.Item != "1005001" || first.HTTP != 200 || first.Account != 1 || first.Level != "ok" {
		t.Errorf("première : %+v", first)
	}
	if again.Result != ResultCache || again.Tries != 0 {
		t.Errorf("seconde : %+v", again)
	}
	if no.Result != "forbidden_operation" || no.Op != "" || no.Level != "bad" {
		t.Errorf("interdite : %+v", no)
	}
	if p := e.journal(Filter{Problems: true, Kind: KindRead}); len(p) != 1 {
		t.Errorf("problèmes : %+v", p)
	}
	if p := e.journal(Filter{At: again.At, ID: again.ID, Kind: KindRead}); len(p) != 1 || p[0].ID != first.ID {
		t.Errorf("page suivante : %+v", p)
	}
	hours, err := e.Hours(e.Day(), h.ID, 0)
	must(t, err)
	var asked, saved, fail int64
	for _, x := range hours {
		asked, saved, fail = asked+x.Asked, saved+x.Saved, fail+x.Fail
	}
	if len(hours) < 23 || asked != 3 || saved != 1 || fail != 1 {
		t.Errorf("heures : %d %d %d", asked, saved, fail)
	}
	ops, err := e.Ops(e.Day())
	must(t, err)
	if o := ops[0]; o.Op != aliexpress.OpProduct || o.N != 2 || o.Saved != 1 || o.Errors != 1 || o.Limited != 1 {
		t.Errorf("opérations : %+v", ops)
	}
	groups, err := e.ErrorGroups(7)
	must(t, err)
	if len(groups) != 1 || groups[0].N != 1 || !strings.HasPrefix(groups[0].Code, "limite:") {
		t.Errorf("erreurs : %+v", groups)
	}
}

// L'histoire d'une commande s'écrit toute seule, sans adresse ni nom.
func TestJournalOrder(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", e.ae("Un"), e.cj("Alpha", keyA))
	e.ok(e.buyAE(h, aeOrder("77", "12 rue des Lilas")))
	e.ok(e.buyAE(h, aeOrder("77", "12 rue des Lilas")))
	o := e.order(h, "aliexpress", "77")
	e.ali.Pay()
	e.ok(e.call(h, "aliexpress", aeGet(o.Numbers[0])))
	list := e.journal(Filter{Order: o.ID, Main: true})
	if c := find(list, Created, ""); c == nil || c.Kind != KindOrder || c.Item != "77" || c.Shop != h.ID || c.Account != o.AccountID {
		t.Errorf("création : %+v", list)
	}
	if find(list, Paid, "") == nil {
		t.Errorf("paiement : %+v", list)
	}
	all := e.journal(Filter{})
	if find(all, aliexpress.OpCreate, ResultRepeat) == nil {
		t.Errorf("achat répété : %+v", all)
	}
	if x := find(all, aliexpress.OpOrder, ResultOK); x == nil || x.Kind != KindTrack || x.Order != o.ID {
		t.Errorf("suivi : %+v", all)
	}
	must(t, e.SetShopModes(h.ID, false, false, false))
	e.refuse("purchases_disabled")(e.buyCJ(h, cjOrder("78")))
	if x := find(e.journal(Filter{Kind: KindOrder}), cj.OpCreate, "purchases_disabled"); x == nil || x.Item != "78" || x.Level != "warn" {
		t.Error("achat refusé absent du journal")
	}
	for _, x := range e.journal(Filter{}) {
		if strings.Contains(x.Item+x.Text+x.Op+x.Result, "Lilas") || strings.Contains(x.Item+x.Text, "rue X") {
			t.Errorf("adresse dans le journal : %+v", x)
		}
	}
}

func TestJournalPurge(t *testing.T) {
	e := newEnv(t)
	e.Record(Event{Kind: KindRead, Op: "vieux"})
	e.Record(Event{Kind: KindAdmin, Text: "Réglage"})
	e.Alert("essai", "Une alerte")
	e.Alert("essai", "Une alerte")
	if l := e.journal(Filter{}); len(l) != 3 || find(l, "", "") == nil {
		t.Fatalf("%+v", l)
	}
	e.advance(16 * 24 * time.Hour)
	e.purge()
	if l := e.journal(Filter{}); len(l) != 2 { // Les lectures partent après 15 jours, le reste après 90.
		t.Errorf("%+v", l)
	}
	e.advance(90 * 24 * time.Hour)
	e.purge()
	if l := e.journal(Filter{}); len(l) != 0 {
		t.Errorf("%+v", l)
	}
}

// Les chiffres du jour et l'histogramme comptent la même chose : des demandes, pas des appels.
func TestTotalsMatchHours(t *testing.T) {
	e := newEnv(t)
	a, b := e.shop("AA", e.ae("Un"), 0), e.shop("BB", 1, 0)
	e.ali.Fail(aliexpress.OpProduct, fake.Limit)
	e.ok(e.buyAE(a, product(1005001)))
	e.ok(e.buyAE(b, product(1005001)))
	e.ok(e.buyAE(a, aeOrder("9")))
	for _, x := range []struct{ shop, asked, served, orders int64 }{{0, 2, 1, 1}, {a.ID, 1, 0, 1}, {b.ID, 1, 1, 0}} {
		n, err := e.Totals(e.Day(), x.shop, 0)
		must(t, err)
		hours, err := e.Hours(e.Day(), x.shop, 0)
		must(t, err)
		var asked int64
		for _, h := range hours {
			asked += h.Asked
		}
		if n.Asked != x.asked || asked != x.asked || n.Served != x.served || n.Orders != x.orders || n.Errors != 0 || !n.Detail {
			t.Errorf("boutique %d : %+v, heures %d", x.shop, n, asked)
		}
	}
	// Un jour d'avant le journal garde ses totaux d'appels.
	_, err := e.DB.Exec("DELETE FROM journal")
	must(t, err)
	if n, err := e.Totals(e.Day(), 0, 0); err != nil || n.Detail || n.Asked < 3 || n.Served != 1 || n.Errors != 1 {
		t.Errorf("sans journal : %+v %v", n, err)
	}
}

// La durée du fournisseur ne compte ni la file d'attente ni les pauses entre deux essais.
func TestJournalNetTime(t *testing.T) {
	e := newEnv(t, func(tm *Timing) { tm.LimitDelays = []time.Duration{300 * time.Millisecond} })
	h := e.shop("AA", e.ae("Un"), 0)
	e.ali.Fail(aliexpress.OpProduct, fake.Limit)
	e.ok(e.buyAE(h, product(1005001)))
	x := e.journal(Filter{Kind: KindRead})[0]
	if x.MS < 300 || x.Net >= x.MS-250 {
		t.Errorf("%+v", x)
	}
}

// Deux boutiques partagent une demande refusée : l'erreur se voit chez les deux.
func TestSharedRefusal(t *testing.T) {
	e := newEnv(t)
	a := e.shop("AA", e.ae("Un"), 0)
	b := e.shop("BB", a.AEAccount, 0)
	acc, err := e.Account(a.AEAccount)
	must(t, err)
	e.queueOf(acc).Block(400 * time.Millisecond) // les deux boutiques se rejoignent dans la file
	e.ali.Fail(aliexpress.OpProduct, "isv.402")
	var wg sync.WaitGroup
	for _, h := range []*Shop{a, b} {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = e.buyAE(h, product(2)) }()
	}
	wg.Wait()
	bad := e.journal(Filter{Problems: true, Kind: KindRead})
	if len(bad) != 2 || bad[0].Result != bad[1].Result || !strings.HasPrefix(bad[0].Result, "refus:") || bad[0].Shop == bad[1].Shop || bad[0].Tries+bad[1].Tries != 1 {
		t.Errorf("%+v", bad)
	}
}
