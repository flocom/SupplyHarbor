package relay

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flocom/supplyharbor/internal/aliexpress"
	"github.com/flocom/supplyharbor/internal/cj"
	"github.com/flocom/supplyharbor/internal/fake"
)

// Le piège CJ : deux boutiques, même compte, même numéro de commande.
func TestSameNumberInTwoShops(t *testing.T) {
	e := newEnv(t)
	acc := e.cj("Alpha", keyA)
	a, b := e.shop("AA", 0, acc), e.shop("BB", 0, acc)
	ra, rb := e.ok(e.buyCJ(a, cjOrder("1001"))), e.ok(e.buyCJ(b, cjOrder("1001")))
	list := e.cjs.Orders()
	if len(list) != 2 || list[0].Ref != "AA-1001" || list[1].Ref != "BB-1001" {
		t.Fatalf("commandes CJ : %+v", list)
	}
	for _, r := range []Answer{ra, rb} {
		if !strings.Contains(string(r.Body), `"orderNumber":"1001"`) || strings.Contains(string(r.Body), "A-1001") || r.OrderState != Created {
			t.Errorf("référence non remise au format de la boutique : %s", r.Body)
		}
	}
	if strings.Contains(string(rb.Body), list[0].ID) {
		t.Error("la boutique B a reçu la commande de A")
	}
	if r := e.ok(e.call(a, "cj", cjGet(list[0].ID))); !strings.Contains(string(r.Body), `"orderNum":"1001"`) {
		t.Errorf("suivi : %s", r.Body)
	}
	// Encaisse demande aussi par numéro de commande.
	if r := e.ok(e.call(b, "cj", cjGet("1001"))); !strings.Contains(string(r.Body), list[1].ID) {
		t.Errorf("suivi par référence : %s", r.Body)
	}
}

func TestAliExpressReference(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", e.ae("Un"), 0)
	r := e.ok(e.buyAE(h, aeOrder("mpp-12-abc")))
	o := e.state(h, "aliexpress", "mpp-12-abc", Created)
	if got := e.ali.Orders(); len(got) != 1 || got[0].Ref != "AA-mpp-12-abc" || o.Numbers[0] != got[0].Number || !strings.Contains(string(r.Body), got[0].Number) {
		t.Fatalf("%+v %s", got, r.Body)
	}
	if r := e.ok(e.call(h, "aliexpress", aeGet(o.Numbers[0]))); !strings.Contains(string(r.Body), `"mpp-12-abc"`) {
		t.Errorf("suivi : %s", r.Body)
	}
	e.ali.Pay()
	e.ok(e.call(h, "aliexpress", aeGet(o.Numbers[0])))
	e.state(h, "aliexpress", "mpp-12-abc", Paid)
	for _, ref := range []string{"", "a b", "Jeanne Dupont", strings.Repeat("9", 63)} {
		if _, err := e.buyAE(h, aeOrder(ref)); err == nil || err.Status != 400 {
			t.Errorf("référence %q acceptée", ref)
		}
	}
	e.n(1, "achats", e.ali.N(aliexpress.OpCreate))
}

func TestLimitedPurchase(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", e.ae("Un"), e.cj("Alpha", keyA))
	// Bloqué une puis deux fois : créé une seule fois.
	e.ali.Fail(aliexpress.OpCreate, fake.Limit)
	e.ok(e.buyAE(h, aeOrder("1")))
	e.ali.Fail(aliexpress.OpCreate, fake.Limit, fake.HTTP429)
	e.ok(e.buyAE(h, aeOrder("2")))
	e.cjs.Fail(cj.OpCreate, fake.Limit, fake.HTTP429)
	e.ok(e.buyCJ(h, cjOrder("1")))
	if len(e.ali.Orders()) != 2 || len(e.cjs.Orders()) != 1 {
		t.Fatal("commandes en trop ou en moins")
	}
	// Trois fois : refusée, et une nouvelle tentative est permise, même pendant la pause des lectures.
	e.ali.Fail(aliexpress.OpCreate, fake.Limit, fake.Limit, fake.Limit)
	r := e.ok(e.buyAE(h, aeOrder("3")))
	if r.OrderState != Refused || !strings.Contains(string(r.Body), "ApiCallLimit") || r.RetryAfter == 0 {
		t.Fatalf("%+v %s", r, r.Body)
	}
	e.refuse("paused")(e.call(h, "aliexpress", product(1)))
	e.ok(e.buyAE(h, aeOrder("3")))
	e.state(h, "aliexpress", "3", Created)
	if len(e.ali.Orders()) != 3 {
		t.Fatal("troisième commande")
	}
	// Un blocage au code inhabituel ne garantit rien : aucun renvoi automatique.
	n := e.ali.N(aliexpress.OpCreate)
	e.ali.Fail(aliexpress.OpCreate, "accesscontrol.call-limited")
	e.ok(e.buyAE(h, aeOrder("4")))
	e.n(n+1, "code de limite inhabituel", e.ali.N(aliexpress.OpCreate))
	e.state(h, "aliexpress", "4", Refused)
}

func TestUncertainAliExpress(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", e.ae("Un"), 0)
	for i, m := range []fake.Mode{fake.Cut, fake.Lost, fake.Err500, fake.Lost500, fake.Garbage, "code-inconnu"} {
		ref := strconv.Itoa(i)
		e.ali.Fail(aliexpress.OpCreate, m)
		e.refuse("order_uncertain")(e.buyAE(h, aeOrder(ref)))
		e.refuse("order_uncertain")(e.buyAE(h, aeOrder(ref))) // La boutique insiste : toujours rien d'envoyé.
		e.n(i+1, "envois après "+string(m), e.ali.N(aliexpress.OpCreate))
		e.state(h, "aliexpress", ref, Uncertain)
	}
	e.Upkeep(context.Background())
	e.n(6, "aucun renvoi en tâche de fond", e.ali.N(aliexpress.OpCreate))
	if n := e.alerts("incertaine"); n != 6 {
		t.Errorf("%d alertes", n)
	}
	// Résolution à la main : « créée, n° … » puis « non créée ».
	o := e.order(h, "aliexpress", "1")
	must(t, e.Resolve(o.ID, []string{e.ali.Orders()[0].Number}))
	if r := e.ok(e.buyAE(h, aeOrder("1"))); !r.Cached || !strings.Contains(string(r.Body), e.ali.Orders()[0].Number) {
		t.Errorf("résultat résolu : %s", r.Body)
	}
	o = e.order(h, "aliexpress", "0")
	if err := e.Resolve(o.ID, []string{e.ali.Orders()[0].Number}); err == nil {
		t.Error("un numéro déjà attribué a été accepté")
	}
	if err := e.Resolve(o.ID, []string{"<script>"}); err == nil {
		t.Error("numéro invalide accepté")
	}
	must(t, e.Resolve(o.ID, nil))
	if err := e.Resolve(o.ID, nil); err == nil {
		t.Error("résolue deux fois")
	}
	e.ok(e.buyAE(h, aeOrder("0")))
	e.n(7, "nouvel envoi permis", e.ali.N(aliexpress.OpCreate))
	if n := e.alerts("incertaine"); n != 4 {
		t.Errorf("%d alertes ouvertes, attendu 4", n)
	}
}

func TestUncertainCJ(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", 0, e.cj("Alpha", keyA))
	// Réponse perdue, commande créée : retrouvée par sa référence, adoptée, jamais renvoyée.
	for i, m := range []fake.Mode{fake.Lost, fake.Lost500} {
		ref := "p" + strconv.Itoa(i)
		e.cjs.Fail(cj.OpCreate, m)
		r := e.ok(e.buyCJ(h, cjOrder(ref)))
		list := e.cjs.Orders()
		if len(list) != i+1 || !strings.Contains(string(r.Body), list[i].ID) || !strings.Contains(string(r.Body), `"orderNumber":"`+ref+`"`) {
			t.Fatalf("adoption : %s", r.Body)
		}
		e.state(h, "cj", ref, Created)
	}
	// Rien trouvé : reste incertaine, sans renvoi, puis nouvelles recherches espacées.
	e.cjs.Fail(cj.OpCreate, fake.Cut)
	e.refuse("order_uncertain")(e.buyCJ(h, cjOrder("c")))
	sent := e.cjs.N(cj.OpCreate)
	for range 6 {
		e.advance(time.Hour)
		e.Upkeep(context.Background())
	}
	o := e.state(h, "cj", "c", Uncertain)
	if o.Lookups != 4 {
		t.Errorf("%d recherches, attendu 4", o.Lookups)
	}
	e.refuse("order_uncertain")(e.buyCJ(h, cjOrder("c")))
	e.n(sent, "aucun renvoi", e.cjs.N(cj.OpCreate))
	// La recherche elle-même échoue : rien n'est conclu.
	e.cjs.Fail(cj.OpCreate, fake.Lost)
	e.cjs.Fail(cj.OpOrder, fake.Cut)
	e.refuse("order_uncertain")(e.buyCJ(h, cjOrder("d")))
	e.advance(time.Minute)
	e.Upkeep(context.Background())
	e.state(h, "cj", "d", Created)
	if e.alerts("incertaine:"+itoa(e.order(h, "cj", "d").ID)) != 0 {
		t.Error("alerte non fermée")
	}
	// Un refus d'accès pendant la recherche ne veut pas dire « absente ».
	e.cjs.Fail(cj.OpCreate, "1603000")
	e.cjs.Fail(cj.OpOrder, "1600003")
	must(t, e.SetShopModes(h.ID, true, true, true))
	e.refuse("order_uncertain")(e.buyCJ(h, cjOrder("e", "payType", 2)))
	// Bloquée par CJ et vraiment absente : refus sûr.
	e.cjs.Fail(cj.OpCreate, "1603000")
	if r := e.ok(e.buyCJ(h, cjOrder("f", "payType", 2))); r.OrderState != Refused {
		t.Errorf("%+v", r)
	}
}

func TestRestartDuringPurchase(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", e.ae("Un"), e.cj("Alpha", keyA))
	e.ok(e.buyCJ(h, cjOrder("0")))
	old := e.Service
	e.ali.Fail(aliexpress.OpCreate, fake.Hold)
	e.cjs.Fail(cj.OpCreate, fake.Hold)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = old.Call(context.Background(), h, "aliexpress", aeOrder("1"))
	}()
	go func() { defer wg.Done(); _, _ = old.Call(context.Background(), h, "cj", cjOrder("1")) }()
	e.ali.Arrived()
	e.cjs.Arrived()
	if s := e.order(h, "aliexpress", "1").State; s != Sent {
		t.Fatalf("l'intention devait être écrite avant l'appel : %s", s)
	}
	// Une intention jamais envoyée peut être retentée.
	_, err := e.DB.Exec("INSERT INTO orders(shop_id, supplier, reference, sent_reference, account_id, state, created_at, updated_at) VALUES(?,'aliexpress','2','AA-2',?,'preparee',0,0)", h.ID, h.AEAccount)
	must(t, err)

	copyState := func() (ae, c string) {
		return e.order(h, "aliexpress", "1").State, e.order(h, "cj", "1").State
	}
	e.restart()
	if a, c := copyState(); a != Uncertain || c != Uncertain {
		t.Fatalf("après redémarrage : %s et %s", a, c)
	}
	e.state(h, "aliexpress", "2", Refused)
	e.refuse("order_uncertain")(e.buyAE(h, aeOrder("1")))
	e.n(1, "achat AliExpress", e.ali.N(aliexpress.OpCreate))
	e.Upkeep(context.Background())
	if e.alerts("incertaine") == 0 {
		t.Error("pas d'alerte après redémarrage")
	}
	e.ok(e.buyAE(h, aeOrder("2")))
	e.ali.Release()
	e.cjs.Release()
	wg.Wait()
	if len(e.cjs.Orders()) != 2 {
		t.Error("commande CJ en double")
	}
}

func TestDisconnectedShop(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", e.ae("Un"), 0)
	e.ali.Fail(aliexpress.OpCreate, fake.Hold)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _, _ = e.Call(ctx, h, "aliexpress", aeOrder("1")) }()
	e.ali.Arrived()
	cancel()
	// Pendant l'appel : une demande identique n'en lance pas une seconde.
	e.refuse("order_in_progress")(e.buyAE(h, aeOrder("1")))
	// Un arrêt propre attend la fin de l'achat.
	drained := make(chan struct{})
	go func() { e.Drain(context.Background()); close(drained) }()
	select {
	case <-drained:
		t.Fatal("arrêt sans attendre l'achat")
	case <-time.After(30 * time.Millisecond):
	}
	e.refuse("stopping")(e.buyAE(h, aeOrder("2")))
	e.ali.Release()
	<-done
	<-drained
	e.state(h, "aliexpress", "1", Created)
	e.restart()
	if r := e.ok(e.buyAE(h, aeOrder("1"))); !r.Cached || !strings.Contains(string(r.Body), e.ali.Orders()[0].Number) {
		t.Errorf("résultat perdu : %s", r.Body)
	}
	e.n(1, "achat", e.ali.N(aliexpress.OpCreate))
}

func TestSimultaneous(t *testing.T) {
	e := newEnv(t)
	acc := e.cj("Alpha", keyA)
	a, b := e.shop("AA", 0, acc), e.shop("BB", 0, acc)
	var wg sync.WaitGroup
	for range 10 {
		for _, h := range []*Shop{a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if _, err := e.buyCJ(h, cjOrder("7")); err != nil && err.Code != "order_in_progress" {
					t.Error(err)
				}
			}()
		}
	}
	wg.Wait()
	e.n(2, "un achat par boutique", e.cjs.N(cj.OpCreate))
}

func TestConflictAndKnownResult(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", e.ae("Un"), e.cj("Alpha", keyA))
	e.ok(e.buyAE(h, aeOrder("1", "rue A")))
	first := e.ok(e.buyAE(h, aeOrder("1", "rue A")))
	if !first.Cached {
		t.Error("deuxième demande envoyée")
	}
	e.refuse("reference_conflict")(e.buyAE(h, aeOrder("1", "rue B")))
	if e.alerts("conflit") != 1 {
		t.Error("pas d'alerte")
	}
	e.n(1, "achat", e.ali.N(aliexpress.OpCreate))
	// Après un refus clair, un contenu corrigé est permis.
	e.cjs.Fail(cj.OpCreate, "1605001")
	if r := e.ok(e.buyCJ(h, cjOrder("1"))); r.OrderState != Refused || !strings.Contains(string(r.Body), "1605001") {
		t.Fatal(string(r.Body))
	}
	e.ok(e.buyCJ(h, cjOrder("1", "shippingAddress", "corrigée")))
	e.state(h, "cj", "1", Created)
	// Le résultat enregistré est rendu même si les achats sont coupés ensuite.
	must(t, e.StopAll(true))
	if !e.ok(e.buyAE(h, aeOrder("1", "rue A"))).Cached {
		t.Error("résultat connu refusé")
	}
	// Une autre commande en suspens pour la même vente bloque un second envoi sous une autre référence.
	must(t, e.StopAll(false))
	e.ali.Fail(aliexpress.OpCreate, fake.Lost)
	x, y := aeOrder("mpp-5-a"), aeOrder("mpp-5-b")
	x.Meta.Order, y.Meta.Order = "5", "5"
	e.refuse("order_uncertain")(e.buyAE(h, x))
	e.refuse("order_uncertain")(e.buyAE(h, y))
	e.n(2, "achats AliExpress", e.ali.N(aliexpress.OpCreate))
}

// CJ répond « succès » avec le numéro d'une autre commande : le relais ne confond pas.
func TestNumberAlreadyUsed(t *testing.T) {
	e := newEnv(t)
	acc := e.cj("Alpha", keyA)
	a, b := e.shop("AA", 0, acc), e.shop("BB", 0, acc)
	e.ok(e.buyCJ(a, cjOrder("1")))
	id := e.order(a, "cj", "1").Numbers[0]
	e.cjs.Set(func() { e.cjs.ForceID = id })
	e.refuse("number_already_used")(e.buyCJ(b, cjOrder("2")))
	o := e.state(b, "cj", "2", Uncertain)
	if len(o.Numbers) != 0 || e.alerts("incertaine") != 1 {
		t.Errorf("%+v", o)
	}
	e.refuse("order_unknown")(e.call(b, "cj", cjGet(id)))
	e.refuse("order_uncertain")(e.buyCJ(b, cjOrder("2")))
	// Une autre référence dans la réponse : même prudence.
	e.cjs.Set(func() { e.cjs.ForceID, e.cjs.NoEcho = "", true })
	r, err := e.buyCJ(b, cjOrder("3"))
	if err == nil && !strings.Contains(string(r.Body), e.cjs.Orders()[2].ID) {
		t.Errorf("réponse d'une autre commande rendue : %s", r.Body)
	}
}

func TestAccountChange(t *testing.T) {
	e := newEnv(t)
	ca, cb := e.cj("Alpha", keyA), e.cj("Bravo", keyB)
	aa, ab := e.ae("Un"), e.ae("Deux")
	h := e.shop("AA", aa, ca)
	e.ok(e.buyCJ(h, cjOrder("1")))
	e.ok(e.buyAE(h, aeOrder("1")))
	must(t, e.UpdateShop(h.ID, "Boutique", "", ab, cb))
	e.ok(e.buyCJ(h, cjOrder("2")))
	e.ok(e.buyAE(h, aeOrder("2")))
	l, al := e.cjs.Orders(), e.ali.Orders()
	if l[0].Account != keyA || l[1].Account != keyB || al[0].Buyer == al[1].Buyer {
		t.Fatalf("%+v %+v", l, al)
	}
	for i, ref := range []string{"1", "2"} { // Chaque commande est lue avec le compte qui l'a passée.
		if r := e.ok(e.call(h, "cj", cjGet(l[i].ID))); !strings.Contains(string(r.Body), l[i].ID) {
			t.Errorf("suivi CJ %s : %s", ref, r.Body)
		}
		if r := e.ok(e.call(h, "aliexpress", aeGet(al[i].Number))); !strings.Contains(string(r.Body), "PLACE_ORDER_SUCCESS") {
			t.Errorf("suivi AliExpress %s : %s", ref, r.Body)
		}
	}
	// Compte avec commandes ouvertes : désactivable, pas supprimable ; le suivi continue.
	if err := e.DeleteAccount(ca); err == nil || !strings.Contains(err.Error(), "ouverte") {
		t.Fatal("suppression acceptée : ", err)
	}
	must(t, e.SetDisabled(ca, true))
	e.ok(e.call(h, "cj", cjGet(l[0].ID)))
	must(t, e.UpdateShop(h.ID, "Boutique", "", ab, ca))
	e.refuse("account_disabled")(e.buyCJ(h, cjOrder("3")))
	e.refuse("account_disabled")(e.call(h, "cj", cjRead("product/query", nil)))
	if err := e.DeleteAccount(ab); err == nil {
		t.Error("compte relié à une boutique supprimé")
	}
	// Commandes terminées et boutique déliée : la suppression passe et efface les secrets.
	_, err := e.DB.Exec("UPDATE orders SET final = 1")
	must(t, err)
	must(t, e.UpdateShop(h.ID, "Boutique", "", ab, cb))
	must(t, e.DeleteAccount(ca))
	if a, _ := e.Account(ca); a.apiKey+a.access+a.refresh+a.openID != "" {
		t.Error("secrets gardés après suppression")
	}
	id, err := e.AddCJ("Alpha", keyA, 1, false) // La même clé reprend son historique.
	must(t, err)
	if id != ca {
		t.Error("nouveau compte pour la même clé")
	}
	if _, err := e.AddCJ("Doublon", keyA, 1, false); err == nil {
		t.Error("même clé enregistrée deux fois")
	}
}

func TestPayTypeAndSandbox(t *testing.T) {
	e := newEnv(t)
	id, err := e.AddShop("NN", "Neuve", "", e.ae("Un"), e.cj("Alpha", keyA))
	must(t, err)
	h := e.reload(id)
	e.refuse("purchases_disabled")(e.buyCJ(h, cjOrder("1")))
	e.refuse("purchases_disabled")(e.buyAE(h, aeOrder("1")))
	must(t, e.SetShopModes(id, true, false, false))
	r := e.ok(e.buyCJ(h, cjOrder("1", "isSandbox", 0))) // La boutique ne peut pas forcer le mode réel.
	if l := e.cjs.Orders(); !l[0].Sandbox || !r.Sandbox {
		t.Fatal("commande réelle en mode d'essai")
	}
	for _, p := range []any{2, "2", 1, "x", 2.0} {
		in := cjOrder("2")
		in.Request.Params["payType"] = p
		e.refuse("paytype_forbidden")(e.buyCJ(h, in))
	}
	e.refuse("bad_request")(e.buyCJ(h, cjOrder("2", "PayType", 2)))
	e.refuse("bad_request")(e.buyCJ(h, cjOrder("2", "issandbox", 0)))
	e.n(1, "achats", e.cjs.N(cj.OpCreate))

	must(t, e.SetShopModes(id, true, true, true))
	if r := e.ok(e.buyCJ(h, cjOrder("3", "payType", "2"))); r.OrderState != Paid || r.Sandbox {
		t.Errorf("%+v", r)
	}
	in := cjOrder("4")
	delete(in.Request.Params, "payType") // Absent : créer sans payer.
	e.ok(e.buyCJ(h, in))
	if l := e.cjs.Orders(); l[1].PayType != 2 || l[2].PayType != 3 || l[2].Sandbox {
		t.Errorf("%+v", l)
	}
	if e.ok(e.buyCJ(h, cjOrder("5", "isSandbox", 1))); !e.order(h, "cj", "5").Sandbox {
		t.Error("essai demandé par la boutique ignoré")
	}
}

func TestCJBusinessCodes(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", 0, e.cj("Alpha", keyA))
	must(t, e.SetShopModes(h.ID, true, true, true))
	for i, code := range []fake.Mode{"1603001", "1604000"} { // Créée mais non payée : jamais recréée.
		ref := string(code)
		e.cjs.Fail(cj.OpCreate, code)
		r := e.ok(e.buyCJ(h, cjOrder(ref, "payType", 2)))
		o := e.state(h, "cj", ref, Created)
		if r.OrderState != Created || len(o.Numbers) != 1 || o.Note == "" || !strings.Contains(string(r.Body), ref) {
			t.Fatalf("%s : %s", code, r.Body)
		}
		if again := e.ok(e.buyCJ(h, cjOrder(ref, "payType", 2))); !again.Cached || !strings.Contains(string(again.Body), o.Numbers[0]) {
			t.Errorf("%s redemandée : %s", code, again.Body)
		}
		e.n(i+1, "achats", e.cjs.N(cj.OpCreate))
	}
	if e.alerts("note:") != 2 {
		t.Error("pas d'alerte pour une commande non payée")
	}
	// 1603003 : référence d'une commande annulée ou expédiée. Aucune recherche n'y change rien.
	e.cjs.Fail(cj.OpCreate, "1603003")
	e.refuse("order_uncertain")(e.buyCJ(h, cjOrder("9")))
	e.refuse("order_uncertain")(e.buyCJ(h, cjOrder("9")))
	e.Upkeep(context.Background())
	e.n(3, "achats", e.cjs.N(cj.OpCreate))
	e.n(0, "recherches", e.cjs.N(cj.OpOrder))
	// Jeton refusé pendant un achat : pas de renvoi automatique, mais la tentative suivante passe.
	e.cjs.Expire()
	if r := e.ok(e.buyCJ(h, cjOrder("10"))); r.OrderState != Refused {
		t.Fatalf("%+v", r)
	}
	e.ok(e.buyCJ(h, cjOrder("10")))
	e.state(h, "cj", "10", Created)
}

func TestCaps(t *testing.T) {
	e := newEnv(t)
	acc := e.cj("Alpha", keyA)
	a, b := e.shop("AA", 0, acc), e.shop("BB", 0, acc)
	pay := func(ref, total, cur string) Input {
		in := cjOrder(ref)
		in.Meta = Meta{Total: total, Currency: cur}
		return in
	}
	for _, m := range [][2]string{{"", "USD"}, {"10", ""}, {"0", "USD"}, {"-3", "USD"}, {"abc", "USD"}, {"10", "DOLLAR"}, {"1e3", "USD"}} {
		e.refuse("missing_total")(e.buyCJ(a, pay("x", m[0], m[1])))
	}
	must(t, e.SetCaps(CapShop, a.ID, map[string]int64{"": 3, "USD": 2500}))
	e.ok(e.buyCJ(a, pay("1", "15.00", "USD")))
	e.refuse("cap_reached")(e.buyCJ(a, pay("2", "10.01", "USD")))
	e.refuse("cap_reached")(e.buyCJ(a, pay("2", "10.0001", "USD"))) // Arrondi au centime supérieur.
	e.refuse("cap_reached")(e.buyCJ(a, pay("2", "1", "EUR")))       // Aucun plafond en euros : pas d'addition de devises.
	e.ok(e.buyCJ(a, pay("2", "10.00", "USD")))
	must(t, e.SetCaps(CapShop, a.ID, map[string]int64{"": 3}))
	e.ok(e.buyCJ(a, pay("3", "999", "EUR")))
	e.refuse("cap_reached")(e.buyCJ(a, pay("4", "1", "EUR")))
	if e.alerts("plafond") != 1 {
		t.Errorf("%d alertes de plafond", e.alerts("plafond"))
	}
	// Un refus du fournisseur ne compte pas ; une commande incertaine compte.
	must(t, e.SetCaps(CapShop, b.ID, map[string]int64{"": 1}))
	e.cjs.Fail(cj.OpCreate, "1605001")
	e.ok(e.buyCJ(b, pay("1", "1", "USD")))
	e.cjs.Fail(cj.OpCreate, fake.Cut)
	e.refuse("order_uncertain")(e.buyCJ(b, pay("2", "1", "USD")))
	e.refuse("cap_reached")(e.buyCJ(b, pay("3", "1", "USD")))
	// Plafond du compte, partagé par les boutiques.
	must(t, e.SetCaps(CapShop, b.ID, map[string]int64{}))
	must(t, e.SetCaps(CapAccount, acc, map[string]int64{"": 5}))
	e.ok(e.buyCJ(b, pay("3", "1", "USD")))
	e.refuse("cap_reached")(e.buyCJ(b, pay("4", "1", "USD")))
	// Le lendemain, les compteurs repartent. Les essais ne comptent pas.
	e.advance(24 * time.Hour)
	must(t, e.SetCaps(CapAccount, acc, map[string]int64{"": 4}))
	must(t, e.SetShopModes(b.ID, true, false, false))
	for i := range 6 {
		e.ok(e.buyCJ(b, pay("essai"+strconv.Itoa(i), "1", "USD")))
	}
	must(t, e.SetShopModes(b.ID, true, true, false))

	// Dix achats en même temps au bord du plafond : quatre passent, pas un de plus.
	var wg sync.WaitGroup
	var mu sync.Mutex
	got := map[string]int{}
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.buyCJ(b, pay(fmt.Sprintf("s%d", i), "1", "USD"))
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				got[err.Code]++
			} else {
				got["ok"]++
			}
		}()
	}
	wg.Wait()
	if got["ok"] != 4 || got["cap_reached"] != 6 {
		t.Errorf("%v", got)
	}
}

func TestEmergencyStop(t *testing.T) {
	e := newEnv(t)
	acc := e.ae("Un")
	h := e.shop("AA", acc, 0)
	must(t, e.StopAll(true))
	e.refuse("purchases_stopped")(e.buyAE(h, aeOrder("1")))
	e.ok(e.call(h, "aliexpress", product(1)))
	must(t, e.StopAll(false))
	must(t, e.SetStopped(acc, true))
	e.refuse("purchases_stopped")(e.buyAE(h, aeOrder("1")))
	must(t, e.SetStopped(acc, false))
	e.n(0, "achats", e.ali.N(aliexpress.OpCreate))

	// L'arrêt vaut aussi pour un achat qui attend son tour dans la file.
	a, _ := e.Account(acc)
	q := e.queueOf(a)
	q.Block(400 * time.Millisecond)
	done := make(chan *Error)
	go func() { _, err := e.buyAE(h, aeOrder("1")); done <- err }()
	for all := 0; all == 0; all, _ = q.Len(0) {
		time.Sleep(time.Millisecond)
	}
	must(t, e.StopAll(true))
	if err := <-done; err == nil || err.Code != "purchases_stopped" {
		t.Fatal(err)
	}
	e.n(0, "achats", e.ali.N(aliexpress.OpCreate))
	e.state(h, "aliexpress", "1", Refused)
	must(t, e.StopAll(false))
	e.ok(e.buyAE(h, aeOrder("1")))
}

func TestImport(t *testing.T) {
	e := newEnv(t)
	acc := e.cj("Alpha", keyA)
	a, b := e.shop("AA", 0, acc), e.shop("BB", 0, acc)
	e.ok(e.buyCJ(b, cjOrder("9")))
	old := e.cjs.Orders()[0]
	if err := e.Import(a.ID, acc, "50", old.ID); err == nil {
		t.Fatal("numéro d'une autre boutique importé")
	}
	must(t, e.Import(a.ID, acc, "50", "SD-ANCIENNE-1"))
	must(t, e.Import(a.ID, acc, "50", "SD-ANCIENNE-1")) // Rejouer un import ne gêne pas.
	must(t, e.Import(b.ID, acc, "50", "SD-ANCIENNE-2")) // Même référence, autre boutique.
	e.ok(e.call(a, "cj", cjGet("SD-ANCIENNE-1")))
	e.refuse("order_unknown")(e.call(b, "cj", cjGet("SD-ANCIENNE-1")))
	for _, x := range [][2]string{{"", "SD-3333"}, {"51", ""}, {"Jeanne Dupont", "SD-3333"}, {"9", "SD-3333"}} {
		if err := e.Import(b.ID, acc, x[0], x[1]); err == nil {
			t.Errorf("import %v accepté", x)
		}
	}
	// Une référence importée n'est pas rachetée.
	if r, err := e.buyCJ(a, cjOrder("50")); err != nil || !r.Cached {
		t.Error("commande importée passée une seconde fois : ", err)
	}
	e.n(1, "achats", e.cjs.N(cj.OpCreate))
}

func TestNotSent(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", 0, e.cj("Alpha", keyA))
	e.ok(e.buyCJ(h, cjOrder("1")))
	e.cjs.Close() // Plus personne n'écoute : aucune connexion possible.
	e.refuse("supplier_unreachable")(e.buyCJ(h, cjOrder("2")))
	e.state(h, "cj", "2", Refused)
}

func TestOrphans(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AA", e.ae("Un"), 0)
	for _, s := range []string{Sent, Prepared} {
		_, err := e.DB.Exec("INSERT INTO orders(shop_id, supplier, reference, sent_reference, account_id, state, created_at, updated_at) VALUES(?,'aliexpress',?,?,?,?,?,?)", h.ID, s, "AA-"+s, h.AEAccount, s, e.Now().Unix(), e.Now().Unix())
		must(t, err)
	}
	e.orphans()
	e.state(h, "aliexpress", Sent, Sent)
	e.advance(6 * time.Minute)
	e.orphans()
	e.state(h, "aliexpress", Sent, Uncertain)
	e.state(h, "aliexpress", Prepared, Refused)
	// Un achat en cours, même très lent, n'est pas orphelin.
	e.ali.Fail(aliexpress.OpCreate, fake.Hold)
	done := make(chan struct{})
	go func() { defer close(done); _, _ = e.buyAE(h, aeOrder("lent")) }()
	e.ali.Arrived()
	e.advance(10 * time.Minute)
	e.orphans()
	e.state(h, "aliexpress", "lent", Sent)
	e.ali.Release()
	<-done
	e.state(h, "aliexpress", "lent", Created)
}

func TestParseAmount(t *testing.T) {
	for in, want := range map[string]int64{"1": 100, "1.5": 150, "1.05": 105, "1.051": 106, "1.050": 105, "0.001": 1, " 12.30 ": 1230} {
		if got, err := ParseAmount(in); err != nil || got != want {
			t.Errorf("%q : %d, %v", in, got, err)
		}
	}
	for _, in := range []string{"", ".5", "-1", "1,5", "1e9", "NaN", "99999999999"} {
		if _, err := ParseAmount(in); err == nil {
			t.Errorf("%q accepté", in)
		}
	}
	if Money(5) != "0,05" || Money(123456) != "1234,56" {
		t.Error(Money(5), Money(123456))
	}
}

func TestRename(t *testing.T) {
	for in, want := range map[string]string{
		`{"a":"AA-1","b":["xAA-1"],"n":123456789012345678901.50,"AA-1":1}`: `{"a":"1","b":["x1"],"n":123456789012345678901.50,"1":1}`,
		`{"a":"é \"AA-1\" AA-1"}`: `{"a":"é \"1\" 1"}`,
		`{"a":"AA-`:               `{"a":"AA-`,
		`AA-1`:                    `AA-1`,
	} {
		if got := string(rename([]byte(in), "AA-1", "1")); got != want {
			t.Errorf("%s → %s, attendu %s", in, got, want)
		}
	}
}

// Un achat encore dans la file quand le relais s'arrête ne part pas, et pourra être redemandé.
func TestShutdownQueuedPurchase(t *testing.T) {
	e := newEnv(t)
	acc := e.ae("Un")
	h := e.shop("AA", acc, 0)
	a, _ := e.Account(acc)
	q := e.queueOf(a)
	q.Block(300 * time.Millisecond)
	done := make(chan *Error)
	go func() { _, err := e.buyAE(h, aeOrder("1")); done <- err }()
	for all := 0; all == 0; all, _ = q.Len(0) {
		time.Sleep(time.Millisecond)
	}
	go e.Drain(context.Background())
	if err := <-done; err == nil || err.Code != "stopping" {
		t.Fatal(err)
	}
	e.n(0, "achats", e.ali.N(aliexpress.OpCreate))
	e.state(h, "aliexpress", "1", Refused)
	e.restart()
	e.ok(e.buyAE(h, aeOrder("1")))
	e.n(1, "achats", e.ali.N(aliexpress.OpCreate))
}
