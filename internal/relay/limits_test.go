package relay

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flocom/supplyharbor/internal/aliexpress"
	"github.com/flocom/supplyharbor/internal/fake"
	"github.com/flocom/supplyharbor/internal/queue"
	"github.com/flocom/supplyharbor/internal/supplier"
)

func product(i int) Input {
	return aeRead(aliexpress.OpProduct, map[string]any{"product_id": strconv.Itoa(i)})
}

func TestRates(t *testing.T) {
	e := newEnv(t, func(tm *Timing) { tm.CJInterval, tm.CJGap = 60*time.Millisecond, 15*time.Millisecond })
	acc, cja, cjb := e.ae("Un"), e.cj("Alpha", keyA), e.cj("Bravo", keyB)
	_, err := e.DB.Exec("UPDATE ae_apps SET rate_ms = 40")
	must(t, err)
	must(t, e.UpdateAccount(cjb, "Bravo", "", 4, false, 0))
	a, b := e.shop("AA", acc, cja), e.shop("BB", acc, cjb)
	e.ok(e.call(a, "cj", cjRead("setting/get", nil))) // Jetons pris avant la mesure.
	e.ok(e.call(b, "cj", cjRead("setting/get", nil)))
	var wg sync.WaitGroup
	for i := range 4 {
		for _, h := range []*Shop{a, b} {
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _ = e.call(h, "aliexpress", aeRead(aliexpress.OpSearch, map[string]any{"keyWord": h.Code + strconv.Itoa(i)}))
			}()
			go func() {
				defer wg.Done()
				_, _ = e.call(h, "cj", cjRead("product/listV2", map[string]string{"p": h.Code + strconv.Itoa(i)}))
			}()
		}
	}
	wg.Wait()
	// La file espace les départs (voir le paquet queue). Ici on voit les arrivées, qui se rapprochent
	// quand la machine est chargée : on juge donc la durée de l'ensemble, pas chaque écart.
	gap := func(name string, calls []fake.Call, want time.Duration) {
		t.Helper()
		if len(calls) != 8 {
			t.Fatalf("%s : %d appels", name, len(calls))
		}
		if d := calls[7].At.Sub(calls[0].At); d < 7*want*6/10 {
			t.Errorf("%s : 8 appels en %v, attendu %v", name, d, 7*want)
		}
	}
	gap("application AliExpress partagée", e.ali.Calls(aliexpress.OpSearch), 40*time.Millisecond)
	list := e.cjs.Calls("GET product/listV2")
	per := map[string][]fake.Call{}
	for _, c := range list {
		per[c.Token] = append(per[c.Token], c)
	}
	if len(per) != 2 || len(list) != 8 {
		t.Fatalf("%d jetons, %d appels", len(per), len(list))
	}
	var spans []time.Duration
	for _, l := range per {
		spans = append(spans, l[len(l)-1].At.Sub(l[0].At))
	}
	if fast, slow := min(spans[0], spans[1]), max(spans[0], spans[1]); slow < 150*time.Millisecond || fast > slow*8/10 {
		t.Errorf("niveaux non respectés : %v et %v", fast, slow)
	}
}

func TestPriorityAndFairness(t *testing.T) {
	e := newEnv(t)
	a := e.shop("AA", e.ae("Un"), 0)
	b := e.shop("BB", a.AEAccount, 0)
	_, err := e.DB.Exec("UPDATE ae_apps SET rate_ms = 250") // Assez lent pour que l'ordre d'arrivée soit l'ordre de départ, même sur une machine chargée.
	must(t, err)
	acc, err := e.Account(a.AEAccount)
	must(t, err)
	q := e.queueOf(acc)
	q.Block(800 * time.Millisecond) // Tout s'accumule, puis part dans l'ordre.
	var wg sync.WaitGroup
	queued := 0
	launch := func(h *Shop, in Input) {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = e.call(h, "aliexpress", in) }()
		queued++
		for end := time.Now().Add(700 * time.Millisecond); time.Now().Before(end); time.Sleep(time.Millisecond) {
			if all, _ := q.Len(0); all == queued {
				return
			}
		}
	}
	for i := range 4 {
		launch(a, aeRead(aliexpress.OpSearch, map[string]any{"keyWord": "a" + strconv.Itoa(i)}))
	}
	launch(b, aeRead(aliexpress.OpSearch, map[string]any{"keyWord": "b0"}))
	launch(a, product(1))
	launch(a, aeRead(aliexpress.OpFreight, map[string]any{"q": "1"}))
	in := product(2)
	in.Priority = "customer"
	launch(a, in)
	launch(a, aeOrder("9"))
	wg.Wait()
	var got []string
	for _, c := range e.ali.Calls("") {
		switch c.Op {
		case aliexpress.OpCreate:
			got = append(got, "achat")
		case aliexpress.OpFreight:
			got = append(got, "port")
		case aliexpress.OpProduct:
			got = append(got, "produit"+c.Body["product_id"].(string))
		case aliexpress.OpSearch:
			got = append(got, c.Body["keyWord"].(string))
		}
	}
	line := strings.Join(got, " ")
	if !strings.HasPrefix(line, "achat produit2 port produit1 ") {
		t.Fatalf("ordre : %s", line)
	}
	// La boutique B n'attend pas les quatre recherches de A.
	if i := strings.Index(line, "b0"); i < 0 || i > strings.Index(line, "a1") {
		t.Errorf("partage : %s", line)
	}
}

func TestBusy(t *testing.T) {
	e := newEnv(t, func(tm *Timing) { tm.CustomerWait, tm.ReadWait = 20*time.Millisecond, 40*time.Millisecond })
	h := e.shop("AA", e.ae("Un"), 0)
	acc, _ := e.Account(h.AEAccount)
	e.queueOf(acc).Block(5 * time.Second)
	for _, p := range []string{"customer", ""} {
		in := product(1)
		in.Priority = p
		at := time.Now()
		_, err := e.call(h, "aliexpress", in)
		if err == nil || err.Code != "busy" || err.RetryAfter < 1 || time.Since(at) > 2*time.Second {
			t.Fatalf("priorité %q : %v", p, err)
		}
	}
	in := product(1)
	in.Priority = "urgent"
	e.refuse("bad_request")(e.call(h, "aliexpress", in))
}

func TestLimitedReads(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", e.ae("Un"), e.cj("Alpha", keyA))
	for n := 1; n <= 2; n++ { // Une fois, deux fois : la lecture finit par passer.
		for range n {
			e.ali.Fail(aliexpress.OpProduct, fake.Limit)
		}
		before := e.ali.N(aliexpress.OpProduct)
		if r := e.ok(e.call(h, "aliexpress", product(n))); !strings.Contains(string(r.Body), "acheteur-Un") {
			t.Fatalf("blocage %d fois : %s", n, r.Body)
		}
		e.n(before+n+1, "essais", e.ali.N(aliexpress.OpProduct))
	}
	three := func(i int) Answer {
		e.ali.Fail(aliexpress.OpProduct, fake.Limit, fake.Limit, fake.Limit)
		return e.ok(e.call(h, "aliexpress", product(i)))
	}
	r := three(3)
	if !strings.Contains(string(r.Body), "ApiCallLimit") || r.RetryAfter < 890 || r.RetryAfter > 900 {
		t.Fatalf("troisième échec : %s, %d s", r.Body, r.RetryAfter)
	}
	calls := e.ali.N(aliexpress.OpProduct)
	e.refuse("paused")(e.call(h, "aliexpress", product(4)))
	e.n(calls, "lecture pendant la pause", e.ali.N(aliexpress.OpProduct))
	// Une fiche encore en mémoire reste servie ; achats, suivi et CJ continuent.
	if r := e.ok(e.call(h, "aliexpress", product(1))); !r.Cached {
		t.Error("cache non servi pendant la pause")
	}
	e.ok(e.buyAE(h, aeOrder("1")))
	e.ok(e.call(h, "aliexpress", aeGet(e.order(h, "aliexpress", "1").Numbers[0])))
	e.ok(e.call(h, "cj", cjRead("product/query", nil)))

	want := []int{1800, 3600, 7200, 14400, 21600, 21600}
	for i, w := range want { // Récidives : le double à chaque fois, 6 heures au plus.
		a, _ := e.Account(h.AEAccount)
		e.advance(e.PauseOf(a).Sub(e.Now()) + time.Minute)
		if _, err := e.DB.Exec("UPDATE accounts SET access_expires = ?", e.Now().Add(48*time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
		if r := three(100 + i); r.RetryAfter < w-10 || r.RetryAfter > w {
			t.Fatalf("récidive %d : %d s, attendu %d", i, r.RetryAfter, w)
		}
	}
	if e.alerts("pause") == 0 {
		t.Error("pas d'alerte pour une pause longue")
	}
	a, _ := e.Account(h.AEAccount)
	must(t, e.ClearPause(a))
	e.ok(e.call(h, "aliexpress", product(200)))
}

func TestPauseIsPerApplication(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", e.ae("Un"), 0)
	e.ali.Apps["60001234"] = "autreSecretApplication"
	app, err := e.SaveApp(0, "Autre", "60001234", "autreSecretApplication", 100)
	must(t, err)
	id, err := e.AddAliExpress("Deux", app)
	must(t, err)
	must(t, e.authorize(id, fake.Buyer{ID: "autre"}))
	b := e.shop("BB", id, 0)
	e.ali.Fail(aliexpress.OpProduct, fake.Limit, fake.Limit, fake.Limit)
	e.ok(e.call(h, "aliexpress", product(1)))
	e.refuse("paused")(e.call(h, "aliexpress", product(2)))
	e.ok(e.call(b, "aliexpress", product(2)))
}

func TestCJLimits(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", 0, e.cj("Alpha", keyA))
	for i, m := range []fake.Mode{fake.Limit, fake.HTTP429} {
		e.cjs.Fail("GET product/query", m, m)
		if r := e.ok(e.call(h, "cj", cjRead("product/query", map[string]string{"pid": strconv.Itoa(i)}))); r.Status != 200 {
			t.Fatalf("%s : %d", m, r.Status)
		}
	}
	e.n(6, "essais", e.cjs.N("GET product/query"))
	// Points épuisés : pas de nouvel essai.
	e.cjs.Fail("GET product/listV2", "16900500")
	r := e.ok(e.call(h, "cj", cjRead("product/listV2", nil)))
	e.n(1, "sans points", e.cjs.N("GET product/listV2"))
	if r.RetryAfter == 0 {
		t.Error("retry_after absent")
	}
	// Sous 20 % de points, les tâches de fond ralentissent, pas les achats.
	e.cjs.Set(func() { e.cjs.Points = 9000 })
	e.ok(e.call(h, "cj", cjRead("product/query", map[string]string{"pid": "a"})))
	a, _ := e.Account(h.CJAccount)
	if a.PointsLeft != 9000 || !a.lowPoints(e.Now()) {
		t.Fatalf("points : %d", a.PointsLeft)
	}
	if _, err := e.queueOf(a).Acquire(context.Background(), 1, queue.Search, time.Second); err == nil {
		t.Error("les recherches ne ralentissent pas")
	}
	e.ok(e.buyCJ(h, cjOrder("1")))
}

func TestReadFailures(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", e.ae("Un"), 0)
	e.ali.Fail(aliexpress.OpProduct, fake.Cut, fake.Err500)
	e.ok(e.call(h, "aliexpress", product(1)))
	e.n(3, "deux relances", e.ali.N(aliexpress.OpProduct))
	e.ali.Fail(aliexpress.OpProduct, fake.Cut, fake.Err500, fake.Cut)
	e.refuse("supplier_unreachable")(e.call(h, "aliexpress", product(2)))
	e.n(6, "pas de quatrième essai", e.ali.N(aliexpress.OpProduct))
	e.ali.Fail(aliexpress.OpProduct, fake.Garbage)
	e.refuse("supplier_unreadable")(e.call(h, "aliexpress", product(3)))
	// Une erreur du fournisseur est rendue telle quelle, et jamais gardée en mémoire.
	e.ali.Fail(aliexpress.OpProduct, "isv.product-not-found")
	if r := e.ok(e.call(h, "aliexpress", product(4))); !strings.Contains(string(r.Body), "error_response") {
		t.Error(string(r.Body))
	}
	if r := e.ok(e.call(h, "aliexpress", product(4))); r.Cached || strings.Contains(string(r.Body), "error_response") {
		t.Error("erreur gardée en cache")
	}
}

func TestCacheAndMerge(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", e.ae("Un"), e.cj("Alpha", keyA))
	b := e.shop("BB", h.AEAccount, h.CJAccount)
	e.ali.Fail(aliexpress.OpProduct, fake.Hold)
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(context.Background())
	wg.Add(1)
	go func() { defer wg.Done(); _, _ = e.Call(ctx, h, "aliexpress", product(1)) }()
	e.ali.Arrived()
	for _, x := range []*Shop{h, b, h, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r, err := e.call(x, "aliexpress", product(1)); err != nil || r.Status != 200 {
				t.Error("lecture fusionnée : ", err)
			}
		}()
	}
	time.Sleep(20 * time.Millisecond)
	cancel() // La première boutique abandonne : les autres reçoivent quand même la réponse.
	e.ali.Release()
	wg.Wait()
	e.n(1, "lectures identiques", e.ali.N(aliexpress.OpProduct))

	in := product(1)
	if !e.ok(e.call(h, "aliexpress", in)).Cached {
		t.Error("cache")
	}
	in.Fresh = true
	if e.ok(e.call(h, "aliexpress", in)).Cached {
		t.Error("fresh ignoré")
	}
	e.advance(31 * time.Minute)
	if e.ok(e.call(h, "aliexpress", product(1))).Cached {
		t.Error("cache de plus de 30 minutes")
	}
	// Jamais de cache pour un solde ou une commande.
	e.ok(e.buyCJ(h, cjOrder("1")))
	num := e.order(h, "cj", "1").Numbers[0]
	for range 2 {
		if e.ok(e.call(h, "cj", cjRead("shopping/pay/getBalance", nil))).Cached || e.ok(e.call(h, "cj", cjGet(num))).Cached {
			t.Error("solde ou commande en cache")
		}
	}
	// Une écriture n'est ni fusionnée ni relancée.
	e.cjs.Fail("POST product/addToMyProduct", fake.Cut)
	add := Input{Request: supplier.Request{Op: "POST product/addToMyProduct", Verb: "POST", Path: "product/addToMyProduct", Params: map[string]any{"productId": "1"}}}
	e.refuse("supplier_unreachable")(e.call(h, "cj", add))
	e.n(1, "écriture coupée", e.cjs.N("POST product/addToMyProduct"))
}

func TestFourthCJAccount(t *testing.T) {
	e := newEnv(t)
	keys := []string{keyA, keyB, "CJ3333@api@cleTrois", "CJ4444@api@cleQuatre"}
	var shops []*Shop
	for i, k := range keys {
		shops = append(shops, e.shop("S"+strconv.Itoa(i), 0, e.cj("Compte "+strconv.Itoa(i), k)))
	}
	read := func(i int) (Answer, *Error) {
		return e.call(shops[i], "cj", cjRead("shopping/pay/getBalance", nil))
	}
	e.ok(read(0))
	e.ok(read(1))
	if e.alerts("cj3") != 0 {
		t.Fatal("alerte trop tôt")
	}
	e.ok(read(2))
	if e.alerts("cj3") != 1 {
		t.Fatal("pas d'alerte au 3e compte")
	}
	before := e.cjs.N("")
	e.refuse("cj_ip_limit")(read(3))
	e.refuse("cj_ip_limit")(e.buyCJ(shops[3], cjOrder("1")))
	if _, err := e.Test(context.Background(), shops[3].CJAccount); err == nil {
		t.Error("le bouton de test contourne la limite")
	}
	e.n(before, "4e compte", e.cjs.N(""))
	if o, _ := loadOrder(e.DB, "reference = '1'"); o != nil {
		t.Error("une intention d'achat a été laissée")
	}
	e.ok(read(0)) // Les trois premiers continuent.
	must(t, e.UpdateAccount(shops[3].CJAccount, "Compte 3", "", 2, true, 0))
	e.ok(read(3)) // Liste blanche.
	must(t, e.UpdateAccount(shops[3].CJAccount, "Compte 3", "", 2, false, 0))
	e.refuse("cj_ip_limit")(read(3))
	e.advance(25 * time.Hour)
	e.ok(read(3)) // La fenêtre de 24 h est passée.
}

func TestCJTokenRefusedTwice(t *testing.T) {
	e := newEnv(t, func(tm *Timing) { tm.TokenBackoff = time.Hour })
	h := e.shop("AA", 0, e.cj("Alpha", keyA))
	e.ok(e.call(h, "cj", cjRead("shopping/pay/getBalance", nil)))
	// CJ refuse un jeton qu'il continue pourtant de rendre pendant 24 h.
	e.cjs.Fail("GET shopping/pay/getBalance", "1600001", "1600001", "1600001", "1600001")
	r := e.ok(e.call(h, "cj", cjRead("shopping/pay/getBalance", nil)))
	if !strings.Contains(string(r.Body), "1600001") {
		t.Fatal(string(r.Body))
	}
	n := e.cjs.N("POST authentication/getAccessToken") + e.cjs.N("POST authentication/refreshAccessToken")
	_, _ = e.call(h, "cj", cjRead("shopping/pay/getBalance", nil))
	e.n(n, "jetons redemandés en boucle", e.cjs.N("POST authentication/getAccessToken")+e.cjs.N("POST authentication/refreshAccessToken"))
}
