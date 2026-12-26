package relay

import (
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flocom/supplyharbor/internal/aliexpress"
	"github.com/flocom/supplyharbor/internal/cj"
	"github.com/flocom/supplyharbor/internal/fake"
	"github.com/flocom/supplyharbor/internal/supplier"
)

// Soixante boutiques, deux applications AliExpress, trois acheteurs et deux comptes CJ.
func TestDozensOfShops(t *testing.T) {
	e := newEnv(t, func(tm *Timing) { tm.CJInterval = time.Millisecond })
	e.ali.Apps["60001234"] = "autreSecretApplication"
	app, err := e.SaveApp(0, "Autre", "60001234", "autreSecretApplication", 100)
	must(t, err)
	third, err := e.AddAliExpress("Trois", app)
	must(t, err)
	must(t, e.authorize(third, fake.Buyer{ID: "acheteur-Trois"}))
	aes, cjs := []int64{e.ae("Un"), e.ae("Deux"), third}, []int64{e.cj("Alpha", keyA), e.cj("Bravo", keyB)}
	_, err = e.DB.Exec("UPDATE ae_apps SET rate_ms = 1")
	must(t, err)
	var shops []*Shop
	for i := range 60 {
		shops = append(shops, e.shop("S"+strconv.Itoa(10+i), aes[i%3], cjs[i%2]))
	}
	var wg sync.WaitGroup
	for _, h := range shops {
		wg.Add(1)
		go func() {
			defer wg.Done()
			check := func(a Answer, err *Error) {
				if err != nil || a.Status != 200 {
					t.Errorf("%s : %v", h.Code, err)
				}
			}
			for p := range 5 { // Toutes les boutiques vendent les mêmes produits.
				check(e.call(h, "aliexpress", product(p)))
				check(e.call(h, "cj", cjRead("product/query", map[string]string{"pid": strconv.Itoa(p)})))
			}
			check(e.call(h, "cj", cjRead("product/getCategory", nil)))
			check(e.buyAE(h, aeOrder("1001"))) // Et ont toutes une commande 1001.
			check(e.buyCJ(h, cjOrder("1001")))
			if a, err := e.call(h, "cj", cjGet("1001")); err != nil || !strings.Contains(string(a.Body), `"1001"`) {
				t.Errorf("suivi de %s : %v %s", h.Code, err, a.Body)
			}
		}()
	}
	wg.Wait()
	e.n(3*5, "fiches AliExpress", e.ali.N(aliexpress.OpProduct)) // Une fois par compte, pas par boutique.
	e.n(2*5, "fiches CJ", e.cjs.N("GET product/query"))
	e.n(2, "catégories", e.cjs.N("GET product/getCategory"))
	if n, m := len(e.ali.Orders()), len(e.cjs.Orders()); n != 60 || m != 60 {
		t.Fatalf("%d et %d commandes, attendu 60 de chaque", n, m)
	}
	e.flushSaved()
	days, err := e.Calls("", 14)
	must(t, err)
	if len(days) != 1 || days[0].Saved != 60*11-27 {
		t.Errorf("appels évités : %+v", days)
	}
	detail, err := e.Calls(days[0].Day, 0)
	must(t, err)
	if len(detail) < 120 {
		t.Errorf("détail : %d lignes", len(detail))
	}
}

func TestStaleRescue(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", e.ae("Un"), e.cj("Alpha", keyA))
	stock := cjRead("product/stock/queryByVid", map[string]string{"vid": "1"})
	e.ok(e.call(h, "aliexpress", product(1)))
	e.ok(e.call(h, "cj", stock))
	e.advance(40 * time.Minute)
	cut := func(op string) { e.ali.Fail(op, fake.Cut, fake.Cut, fake.Cut) }

	cut(aliexpress.OpProduct) // Panne : la fiche de 40 minutes dépanne.
	if a := e.ok(e.call(h, "aliexpress", product(1))); !a.Stale || !strings.Contains(string(a.Body), "acheteur-Un") {
		t.Fatalf("%+v", a)
	}
	cut(aliexpress.OpProduct) // fresh veut la vérité, ou une erreur.
	in := product(1)
	in.Fresh = true
	e.refuse("supplier_unreachable")(e.call(h, "aliexpress", in))
	cut(aliexpress.OpProduct) // Rien en mémoire : l'erreur reste une erreur.
	e.refuse("supplier_unreachable")(e.call(h, "aliexpress", product(2)))
	e.cjs.Fail("GET product/stock/queryByVid", fake.Cut, fake.Cut, fake.Cut) // Un vieux stock ne dépanne jamais.
	e.refuse("supplier_unreachable")(e.call(h, "cj", stock))

	// Lectures en pause : aucun appel, la fiche reste servie. Une fois le fournisseur revenu, elle est relue.
	e.ali.Fail(aliexpress.OpProduct, fake.Limit, fake.Limit, fake.Limit)
	e.ok(e.call(h, "aliexpress", product(3)))
	n := e.ali.N(aliexpress.OpProduct)
	if a := e.ok(e.call(h, "aliexpress", product(1))); !a.Stale {
		t.Error("pas de dépannage pendant la pause")
	}
	e.n(n, "pendant la pause", e.ali.N(aliexpress.OpProduct))
	acc, _ := e.Account(h.AEAccount)
	must(t, e.ClearPause(acc))
	if a := e.ok(e.call(h, "aliexpress", product(1))); a.Stale || a.Cached {
		t.Error("fiche non relue")
	}
	e.advance(3 * time.Hour) // Trop vieux.
	cut(aliexpress.OpProduct)
	e.refuse("supplier_unreachable")(e.call(h, "aliexpress", product(1)))
}

func TestNeverCached(t *testing.T) {
	for _, m := range []supplier.Supplier{&aliexpress.Module{}, &cj.Module{}} {
		for _, op := range []string{aliexpress.OpCreate, aliexpress.OpOrder, aliexpress.OpTracking, cj.OpCreate, cj.OpOrder, cj.OpBalance, "POST product/addToMyProduct"} {
			if s, ok := m.Lookup(op); ok && (s.TTL > 0 || s.Stale > 0) {
				t.Errorf("%s ne doit jamais être gardé", op)
			}
		}
	}
}

// Des points épuisés pour une recherche : on ne redemande pas, mais les autres opérations passent.
func TestNoPointsStopsAsking(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", 0, e.cj("Alpha", keyA))
	const op = "GET product/listV2"
	e.cjs.Fail(op, "16900500")
	e.ok(e.call(h, "cj", cjRead("product/listV2", map[string]string{"p": "1"})))
	e.refuse("paused")(e.call(h, "cj", cjRead("product/listV2", map[string]string{"p": "2"})))
	e.n(1, "recherches", e.cjs.N(op))
	e.ok(e.call(h, "cj", cjRead("product/query", map[string]string{"pid": "1"})))
	e.ok(e.buyCJ(h, cjOrder("1")))
	e.advance(6 * time.Minute)
	e.ok(e.call(h, "cj", cjRead("product/listV2", map[string]string{"p": "2"})))
}

// Une pause posée pendant que d'autres lectures attendent leur tour : elles ne partent pas.
func TestPauseEmptiesQueue(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", e.ae("Un"), 0)
	acc, _ := e.Account(h.AEAccount)
	e.queueOf(acc).Block(200 * time.Millisecond)
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e.refuse("paused")(e.call(h, "aliexpress", product(i)))
		}()
	}
	for end := time.Now().Add(150 * time.Millisecond); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if n, _ := e.queueOf(acc).Len(0); n == 10 {
			break
		}
	}
	e.pause(acc)
	wg.Wait()
	e.n(0, "lectures", e.ali.N(aliexpress.OpProduct))
}

// Une demande en file profite de la réponse apportée par une demande plus urgente, et inversement.
func TestQueuedReadReusesAnswer(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", e.ae("Un"), 0)
	acc, _ := e.Account(h.AEAccount)
	q := e.queueOf(acc)
	q.Block(300 * time.Millisecond)
	var wg sync.WaitGroup
	for i, p := range []string{"", "customer", ""} { // Le client arrive après, passe devant et sert tout le monde.
		wg.Add(1)
		go func() {
			defer wg.Done()
			in := product(1)
			in.Priority = p
			e.ok(e.call(h, "aliexpress", in))
		}()
		for end := time.Now().Add(100 * time.Millisecond); time.Now().Before(end); time.Sleep(time.Millisecond) {
			if n, _ := q.Len(0); n == min(i+1, 2) {
				break
			}
		}
	}
	wg.Wait()
	e.n(1, "même fiche", e.ali.N(aliexpress.OpProduct))
}

// Une boutique hors ligne avec des centaines de messages ne retarde pas les autres.
func TestOfflineShopDoesNotStarve(t *testing.T) {
	e := newEnv(t)
	off, on := fake.NewShop(), fake.NewShop()
	defer off.Close()
	defer on.Close()
	off.Down(true)
	id := e.cj("Alpha", keyA)
	a, b := e.shop("AA", 0, id), e.shop("BB", 0, id)
	must(t, e.UpdateShop(a.ID, a.Name, off.URL+"/h", 0, id))
	must(t, e.UpdateShop(b.ID, b.Name, on.URL+"/h", 0, id))
	off.SetSecret(e.link(a.ID).Secret)
	on.SetSecret(e.link(b.ID).Secret)
	add := func(shop int64, i int) {
		_, err := e.DB.Exec("INSERT INTO webhooks(account_id, message_id, type, shop_id, state, payload, next_at, created_at) VALUES(?,?,'ORDER',?,'pending',?,0,?)",
			id, strconv.Itoa(i), shop, e.Vault.SealBytes("webhook", []byte(`{"n":1}`)), e.Now().Unix())
		must(t, err)
	}
	for i := range 300 {
		add(a.ID, i)
	}
	add(b.ID, 999)
	e.tick()
	if got, _, _ := on.Seen(); len(got) != 1 {
		t.Fatal("la boutique en ligne attend derrière celle qui est coupée")
	}
	e.tick()
	if _, _, tries := off.Seen(); tries != 1 {
		t.Errorf("%d essais aussitôt chez une boutique coupée", tries)
	}
	off.Down(false)
	for range 16 { // Tout finit par arriver.
		e.advance(61 * time.Second)
		e.tick()
	}
	if got, _, _ := off.Seen(); len(got) != 300 {
		t.Errorf("%d messages sur 300", len(got))
	}
}

func TestCacheIsCompressedAndBounded(t *testing.T) {
	c, now := newCache(64<<10), time.Now()
	body := []byte(strings.Repeat(`{"sku_id":"12000","price":"3.20"},`, 3000))
	for i := range 200 {
		c.put(strconv.Itoa(i), body, now, time.Minute, 0)
	}
	if c.size > c.max || len(c.items) < 30 { // Sans compression, aucune de ces fiches de 100 Ko ne tiendrait.
		t.Fatalf("%d entrées, %d octets", len(c.items), c.size)
	}
	if got, ok := c.get("199", now, false); !ok || string(got) != string(body) {
		t.Error("contenu abîmé")
	}
	if _, ok := c.get("199", now.Add(time.Hour), true); ok || len(c.items) != c.order.Len() {
		t.Error("entrée périmée encore là")
	}
}
