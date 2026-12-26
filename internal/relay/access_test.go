package relay

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flocom/supplyharbor/internal/aliexpress"
	"github.com/flocom/supplyharbor/internal/fake"
	"github.com/flocom/supplyharbor/internal/supplier"
)

func TestAuthenticate(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", 0, 0)
	l := e.link(h.ID)
	if l.URL != e.address {
		t.Fatal("adresse absente du code de liaison")
	}
	body := []byte(`{"a":1}`)
	ts := strconv.FormatInt(e.Now().Unix(), 10)
	try := func(id, ts, nonce, secret, verb, path string, b []byte) string {
		sig := Signature(secret, ts, nonce, "POST", "/v1/cj/call", body)
		got, err := e.Authenticate(id, ts, nonce, sig, verb, path, b)
		if err != nil {
			return err.Code
		}
		if got.ID != h.ID {
			t.Fatal("mauvaise boutique")
		}
		return ""
	}
	n := func(i int) string { return "nonce-nonce-nonce-" + strconv.Itoa(i) }
	old := strconv.FormatInt(e.Now().Add(-6*time.Minute).Unix(), 10)
	ahead := strconv.FormatInt(e.Now().Add(6*time.Minute).Unix(), 10)
	near := strconv.FormatInt(e.Now().Add(-4*time.Minute).Unix(), 10)
	for i, c := range []struct{ id, ts, nonce, secret, verb, path, body, want string }{
		{l.ID, ts, n(0), l.Secret, "POST", "/v1/cj/call", `{"a":1}`, ""},
		{l.ID, ts, n(0), l.Secret, "POST", "/v1/cj/call", `{"a":1}`, "replayed"},
		{l.ID, near, n(1), l.Secret, "POST", "/v1/cj/call", `{"a":1}`, ""},
		{l.ID, old, n(2), l.Secret, "POST", "/v1/cj/call", `{"a":1}`, "clock_skew"},
		{l.ID, ahead, n(3), l.Secret, "POST", "/v1/cj/call", `{"a":1}`, "clock_skew"},
		{l.ID, ts, n(4), "autre", "POST", "/v1/cj/call", `{"a":1}`, "bad_signature"},
		{l.ID, ts, n(5), l.Secret, "GET", "/v1/cj/call", `{"a":1}`, "bad_signature"},
		{l.ID, ts, n(6), l.Secret, "POST", "/v1/aliexpress/call", `{"a":1}`, "bad_signature"},
		{l.ID, ts, n(7), l.Secret, "POST", "/v1/cj/call", `{"a":2}`, "bad_signature"},
		{"sh_inconnue_1", ts, n(8), "", "POST", "/v1/cj/call", `{"a":1}`, "bad_signature"},
		{"", ts, n(9), "", "POST", "/v1/cj/call", `{"a":1}`, "bad_signature"},
		{l.ID, ts, "court", l.Secret, "POST", "/v1/cj/call", `{"a":1}`, "bad_signature"},
	} {
		if got := try(c.id, c.ts, c.nonce, c.secret, c.verb, c.path, []byte(c.body)); got != c.want {
			t.Errorf("cas %d : %q, attendu %q", i, got, c.want)
		}
	}
	// Un nonce reste refusé après le ménage, tant que son horodatage est valable.
	e.purge()
	if got := try(l.ID, ts, n(0), l.Secret, "POST", "/v1/cj/call", body); got != "replayed" {
		t.Errorf("nonce oublié trop tôt : %q", got)
	}
	// Renouveler ou révoquer coupe l'ancien secret.
	l2 := e.link(h.ID)
	if try(l.ID, ts, n(20), l.Secret, "POST", "/v1/cj/call", body) == "" || try(l2.ID, ts, n(21), l2.Secret, "POST", "/v1/cj/call", body) != "" {
		t.Error("renouvellement de la liaison")
	}
	must(t, e.RevokeLink(h.ID))
	if try(l2.ID, ts, n(22), l2.Secret, "POST", "/v1/cj/call", body) == "" || try("", ts, n(23), "", "POST", "/v1/cj/call", body) == "" {
		t.Error("liaison révoquée encore acceptée")
	}
}

func TestOAuth(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	app := e.application()
	one, err := e.AddAliExpress("Un", app)
	must(t, err)
	two, err := e.AddAliExpress("Deux", app)
	must(t, err)

	link1, err := e.StartAuth(one, "S1")
	must(t, err)
	u, _ := url.Parse(link1)
	q := u.Query()
	if q.Get("redirect_uri") != e.address+"/oauth/callback" || q.Get("client_id") != appKey || q.Get("force_auth") != "true" || q.Get("response_type") != "code" || u.Path != "/oauth/authorize" {
		t.Fatal("adresse d'autorisation : ", link1)
	}
	bad := func(state, code, session, want string) {
		t.Helper()
		if _, err := e.FinishAuth(ctx, state, code, session); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("attendu « %s », reçu %v", want, err)
		}
	}
	bad(q.Get("state"), "x", "AUTRE", "autre session")
	bad(q.Get("state"), "x", "", "autre session")
	bad("faux", "x", "S1", "ne correspond pas")
	e.n(0, "token", e.ali.N("/auth/token/create")) // Rien n'est parti chez AliExpress.
	a, err := e.FinishAuth(ctx, q.Get("state"), e.ali.Code(fake.Buyer{ID: "B1", Label: "acheteur1"}), "S1")
	must(t, err)
	if a.ID != one || a.ExtLabel != "acheteur1" || !a.Connected(e.Now()) || a.Deadline() == 0 {
		t.Fatalf("compte : %+v", a)
	}
	bad(q.Get("state"), "x", "S1", "aucune connexion") // Une demande ne sert qu'une fois.

	// Sans state : accepté pour la même session seulement. Le même acheteur ne peut pas être relié deux fois.
	_, err = e.StartAuth(two, "S1")
	must(t, err)
	bad("", e.ali.Code(fake.Buyer{ID: "B1", Label: "acheteur1"}), "S2", "autre session")
	bad("", e.ali.Code(fake.Buyer{ID: "B1", Label: "acheteur1"}), "S1", "déjà relié")
	_, err = e.StartAuth(two, "S1")
	must(t, err)
	a, err = e.FinishAuth(ctx, "", e.ali.Code(fake.Buyer{ID: "B2", Label: "acheteur2"}), "S1")
	must(t, err)
	if a.ID != two || a.ExtID == "" || !a.Disabled { // Sans state, l'administrateur vérifie l'acheteur avant d'activer.
		t.Fatal("deuxième compte")
	}
	must(t, e.SetDisabled(two, false))

	// Un autre acheteur n'écrase pas le compte.
	if err := e.authorize(one, fake.Buyer{ID: "B3", Label: "intrus"}); err == nil || !strings.Contains(err.Error(), "autre acheteur") {
		t.Fatal(err)
	}
	h1, h2 := e.shop("S1", one, 0), e.shop("S2", two, 0)
	in := aeRead(aliexpress.OpProduct, map[string]any{"product_id": "7"})
	if r := e.ok(e.call(h1, "aliexpress", in)); !strings.Contains(string(r.Body), `"B1"`) {
		t.Errorf("boutique 1 : %s", r.Body)
	}
	if r := e.ok(e.call(h2, "aliexpress", in)); !strings.Contains(string(r.Body), `"B2"`) {
		t.Errorf("boutique 2 : %s (cache mélangé entre comptes ?)", r.Body)
	}

	// Trop tard, et code refusé.
	_, err = e.StartAuth(one, "S1")
	must(t, err)
	e.advance(16 * time.Minute)
	bad("", e.ali.Code(fake.Buyer{ID: "B1"}), "S1", "15 minutes")
	_, err = e.StartAuth(one, "S1")
	must(t, err)
	bad("", "inconnu", "S1", "refusé l'autorisation")
	_, err = e.StartAuth(one, "S1")
	must(t, err)
	_, err = e.StartAuth(two, "S1") // La dernière demande remplace la précédente.
	must(t, err)
	a, err = e.FinishAuth(ctx, "", e.ali.Code(fake.Buyer{ID: "B2"}), "S1")
	must(t, err)
	if a.ID != two {
		t.Error("la mauvaise demande a été suivie")
	}
}

func TestRefreshOnce(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", e.ae("Un"), 0)
	many := func() {
		var wg sync.WaitGroup
		for i := range 12 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := e.call(h, "aliexpress", aeRead(aliexpress.OpProduct, map[string]any{"product_id": strconv.Itoa(i)})); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
	}
	e.advance(24*time.Hour - 20*time.Minute) // Moins de 30 minutes avant la fin.
	many()
	e.n(1, "renouvellement", e.ali.N("/auth/token/refresh"))
	// Jeton refusé avant l'heure : un seul renouvellement là aussi.
	e.ali.Expire()
	e.cache = newCache(1 << 20)
	many()
	e.n(2, "renouvellement", e.ali.N("/auth/token/refresh"))
	// La tâche de fond renouvelle sans attendre une demande.
	e.advance(24*time.Hour - 20*time.Minute)
	e.Upkeep(context.Background())
	e.n(3, "renouvellement", e.ali.N("/auth/token/refresh"))

	// CJ : jeton refusé (1600001), renouvelé une fois, demande rejouée.
	c := e.shop("CC", 0, e.cj("CJ", keyA))
	e.ok(e.call(c, "cj", cjRead("product/query", map[string]string{"pid": "1"})))
	e.cjs.Expire()
	if r := e.ok(e.call(c, "cj", cjRead("product/query", map[string]string{"pid": "2"}))); r.Status != 200 || !strings.Contains(string(r.Body), "Alpha") {
		t.Errorf("rejeu après jeton refusé : %s", r.Body)
	}
	e.n(2, "product/query CJ, deuxième fiche", e.cjs.N("GET product/query")-1)
}

func TestNotRefreshable(t *testing.T) {
	e := newEnv(t)
	id, err := e.AddAliExpress("Un", e.application())
	must(t, err)
	must(t, e.authorize(id, fake.Buyer{ID: "B", NoRefresh: true}))
	h := e.shop("AA", id, 0)
	e.advance(24*time.Hour - 10*time.Minute)
	e.ok(e.call(h, "aliexpress", aeRead(aliexpress.OpProduct, map[string]any{"product_id": "1"})))
	e.n(0, "renouvellement interdit", e.ali.N("/auth/token/refresh"))
	e.advance(time.Hour)
	e.refuse("account_disconnected")(e.call(h, "aliexpress", aeRead(aliexpress.OpProduct, map[string]any{"product_id": "2"})))
}

func TestDeadlineAlerts(t *testing.T) {
	e := newEnv(t)
	e.ae("Un")
	ctx := context.Background()
	e.Upkeep(ctx)
	if e.alerts("echeance") != 0 {
		t.Fatal("alerte trop tôt")
	}
	for i, d := range []time.Duration{23*24*time.Hour + time.Hour, 4 * 24 * time.Hour, 2 * 24 * time.Hour, 25 * time.Hour} {
		e.advance(d)
		e.watchAccounts(ctx)
		e.watchAccounts(ctx)
		if n := e.alerts("echeance"); n != i+1 {
			t.Fatalf("étape %d : %d alerte(s)", i, n)
		}
	}
	a, _ := e.Accounts("")
	must(t, e.authorize(a[0].ID, fake.Buyer{ID: "acheteur-Un"}))
	if e.alerts("echeance") != 0 {
		t.Error("alertes non fermées après reconnexion")
	}
}

func TestForbiddenAndIsolation(t *testing.T) {
	e := newEnv(t)
	acc, cja := e.ae("Un"), e.cj("CJ", keyA)
	a, b := e.shop("AA", acc, cja), e.shop("BB", acc, cja)
	calls := e.ali.N("") + e.cjs.N("")
	for _, in := range []Input{
		aeRead("aliexpress.ds.image.searchV2", nil), aeRead("aliexpress.solution.order.get", nil), aeRead("", nil),
	} {
		e.refuse("forbidden_operation")(e.call(a, "aliexpress", in))
	}
	for _, in := range []Input{
		cjRead("authentication/logout", nil), cjRead("shopping/order/list", nil),
		{Request: supplier.Request{Op: "POST webhook/set"}}, {Request: supplier.Request{Op: "PATCH shopping/order/confirmOrder"}}, cjRead("product/query/../../shopping/order/list", nil),
	} {
		e.refuse("forbidden_operation")(e.call(a, "cj", in))
	}
	e.n(calls, "appels fournisseur", e.ali.N("")+e.cjs.N(""))

	e.ok(e.buyAE(a, aeOrder("100")))
	e.ok(e.buyCJ(a, cjOrder("100")))
	aeNum, cjNum := e.order(a, "aliexpress", "100").Numbers[0], e.order(a, "cj", "100").Numbers[0]
	e.ok(e.call(a, "aliexpress", aeGet(aeNum)))
	e.ok(e.call(a, "cj", cjGet(cjNum)))
	calls = e.ali.N("") + e.cjs.N("")
	for _, n := range []string{aeNum, "100", "AA-100"} {
		e.refuse("order_unknown")(e.call(b, "aliexpress", aeGet(n)))
		e.refuse("order_unknown")(e.call(b, "aliexpress", aeRead(aliexpress.OpTracking, map[string]any{"ae_order_id": n})))
	}
	for _, n := range []string{cjNum, "100", "AA-100"} {
		e.refuse("order_unknown")(e.call(b, "cj", cjGet(n)))
	}
	e.n(calls, "lectures refusées avant tout appel", e.ali.N("")+e.cjs.N(""))

	// Ruse : la boutique B nomme sa commande comme le numéro de la commande de A.
	e.ok(e.buyAE(b, aeOrder(aeNum)))
	e.ok(e.call(b, "aliexpress", aeGet(aeNum)))
	list := e.ali.Calls(aliexpress.OpOrder)
	if q := list[len(list)-1].Body["single_order_query"].(map[string]any); q["order_id"] == aeNum {
		t.Error("la boutique B a lu la commande de A")
	}
	e.ok(e.buyCJ(b, cjOrder(cjNum)))
	if r := e.ok(e.call(b, "cj", cjGet(cjNum))); strings.Contains(string(r.Body), `"orderNum":"100"`) || strings.Contains(string(r.Body), "AA-") {
		t.Errorf("la boutique B a lu la commande CJ de A : %s", r.Body)
	}
	// Champs glissés à côté du numéro : ils ne partent pas.
	in := cjGet(e.order(b, "cj", cjNum).Numbers[0])
	in.Request.Query["orderNumber"] = "AA-100"
	e.ok(e.call(b, "cj", in))
	last := e.cjs.Calls("GET shopping/order/getOrderDetail")
	if len(last[len(last)-1].Body) != 1 {
		t.Error("champ inconnu transmis à CJ")
	}

	// Sans compte relié, rien.
	c := e.shop("CC", 0, 0)
	e.refuse("no_account")(e.call(c, "cj", cjRead("product/query", nil)))
	e.refuse("no_account")(e.buyAE(c, aeOrder("1")))

	// L'openId sert à signer les webhooks : il n'est jamais donné aux boutiques.
	if r := e.ok(e.call(a, "cj", cjRead("setting/get", nil))); strings.Contains(string(r.Body), openA) || !strings.Contains(string(r.Body), "qpsLimit") {
		t.Errorf("réglages CJ : %s", r.Body)
	}
}

func TestAccountsSeparate(t *testing.T) {
	e := newEnv(t)
	a, b := e.shop("AA", 0, e.cj("Alpha", keyA)), e.shop("BB", 0, e.cj("Bravo", keyB))
	e.ok(e.call(a, "cj", cjRead("product/query", nil)))
	e.cjs.Fail("GET product/variant/query", "1600014")
	if r := e.ok(e.call(a, "cj", cjRead("product/variant/query", nil))); r.Status != 200 {
		t.Fatal("le refus de CJ doit être rendu tel quel")
	}
	e.refuse("account_suspended")(e.call(a, "cj", cjRead("product/query", map[string]string{"pid": "9"})))
	e.refuse("account_suspended")(e.buyCJ(a, cjOrder("1")))
	if e.alerts("suspendu") != 1 {
		t.Error("pas d'alerte de suspension")
	}
	e.ok(e.call(b, "cj", cjRead("product/query", nil)))
	e.ok(e.buyCJ(b, cjOrder("1")))
	must(t, e.Reactivate(e.reload(a.ID).CJAccount))
	e.ok(e.buyCJ(a, cjOrder("1")))
	if e.alerts("suspendu") != 0 {
		t.Error("alerte non fermée")
	}
}
