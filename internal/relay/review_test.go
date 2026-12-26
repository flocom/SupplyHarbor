package relay

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flocom/supplyharbor/internal/cj"
	"github.com/flocom/supplyharbor/internal/fake"
	"github.com/flocom/supplyharbor/internal/supplier"
)

// Défauts trouvés par une relecture indépendante. Chaque test échouait avant sa correction.

// Une commande confirmée pendant la recherche CJ ne redevient pas « refusée ».
func TestConfirmedDuringLookup(t *testing.T) {
	confirm := map[string]func(e *hookEnv){
		"à la main": func(e *hookEnv) {
			must(t, e.Resolve(e.state(e.a, supplier.CJ, "1001", Uncertain).ID, []string{"SD2600009999"}))
		},
		"par webhook": func(e *hookEnv) { e.send(200, orderMsg("m1", "SD2600009999", "AA-1001", "UNSHIPPED")) },
	}
	for name, how := range confirm {
		t.Run(name, func(t *testing.T) {
			e := newHooks(t)
			must(t, e.SetShopModes(e.a.ID, true, true, true))
			e.cjs.Fail(cj.OpCreate, "1603000")
			e.cjs.Fail(cj.OpOrder, fake.Hold)
			in := cjOrder("1001", "payType", 2)
			type result struct {
				a Answer
				e *Error
			}
			done := make(chan result)
			go func() { a, err := e.buyCJ(e.a, in); done <- result{a, err} }()
			e.cjs.Arrived()
			how(e)
			e.cjs.Release()
			r := <-done
			if !strings.Contains(string(e.ok(r.a, r.e).Body), "SD2600009999") {
				t.Errorf("réponse : %s", r.a.Body)
			}
			if o := e.order(e.a, supplier.CJ, "1001"); o.State != Created && o.State != Paid {
				t.Errorf("état %s", o.State)
			}
			e.ok(e.buyCJ(e.a, in))
			e.n(1, "création", e.cjs.N(cj.OpCreate))
		})
	}
}

// Une lecture périmée n'écrase ni l'état, ni un nouvel essai.
func TestStaleRead(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AB", 0, e.cj("Alpha", keyA))
	e.cjs.Fail(cj.OpCreate, fake.Cut)
	e.cjs.Fail(cj.OpOrder, "1600000")
	e.refuse("order_uncertain")(e.buyCJ(h, cjOrder("1")))
	old := e.order(h, "cj", "1")
	must(t, e.Resolve(old.ID, nil))
	e.ok(e.buyCJ(h, cjOrder("1")))
	e.ok(e.buyCJ(h, cjOrder("2")))
	for _, n := range []string{e.order(h, "cj", "2").Numbers[0], "SD-NEUF-1"} {
		o := *old
		if err := e.adopt(&o, []string{n}, Created, "", "", "", nil); err != changed {
			t.Errorf("%s : %v", n, err)
		}
	}
	o := *old
	if err := e.setState(&o, Refused, "", ""); !errors.Is(err, errMoved) {
		t.Error(err)
	}
	if o := e.state(h, "cj", "1", Created); len(o.Numbers) != 1 {
		t.Error(o.Numbers)
	}
}

// Beaucoup de messages à la fois ne bloquent ni la base, ni un achat en cours.
func TestWebhookBurst(t *testing.T) {
	e := newHooks(t)
	h := e.shop("CC", e.ae("X"), 0)
	var wg sync.WaitGroup
	at := time.Now()
	for i := range 30 {
		body, sign := fake.Hook(openA, orderMsg(fmt.Sprintf("message-%05d", i), fmt.Sprintf("SDX%08d", i), fmt.Sprintf("web-%d", i), "CREATED"))
		wg.Add(2)
		go func() {
			defer wg.Done()
			if c := e.ReceiveCJ(e.tok, sign, body); c != 200 {
				t.Errorf("message %d : %d", i, c)
			}
		}()
		go func() {
			defer wg.Done()
			if err := e.Import(e.a.ID, e.acc, fmt.Sprintf("R%d", i), fmt.Sprintf("SDI%05d", i)); err != nil {
				t.Error(err)
			}
		}()
	}
	e.ok(e.buyAE(h, aeOrder("7001")))
	wg.Wait()
	if d := time.Since(at); d > 10*time.Second {
		t.Errorf("base bloquée : %v", d)
	}
}

// Un message commun à deux boutiques ne montre à chacune que sa commande.
func TestWebhookMixed(t *testing.T) {
	e := newHooks(t)
	e.ok(e.buyCJ(e.a, cjOrder("1001")))
	e.ok(e.buyCJ(e.b, cjOrder("2002")))
	na := e.order(e.a, "cj", "1001").Numbers[0]
	m := orderMsg("mixte-0001", na, "AA-1001", "SHIPPED")
	p := m["params"].(map[string]any)
	p["storeOrderNumbers"], p["trackNumber"], p["remark"] = []any{"AA-1001", "BB-2002"}, "LP123456", "AA-1001 Mme Martin"
	e.send(200, m)
	e.tick()
	got := func(s *fake.Shop) string { l, _, _ := s.Seen(); return strings.Join(l, "") }
	a, b := got(e.sa), got(e.sb)
	if !strings.Contains(a, na) || !strings.Contains(a, `"1001"`) || strings.Contains(a, "2002") {
		t.Errorf("boutique A : %s", a)
	}
	if strings.Contains(b, "1001") || strings.Contains(b, na) || strings.Contains(b, "Martin") || !strings.Contains(b, `"2002"`) || !strings.Contains(b, "LP123456") {
		t.Errorf("boutique B : %s", b)
	}
}

// Changer la clé d'un compte ne permet ni un 4e compte CJ, ni de prendre la place d'un autre.
func TestCJKeyChange(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var ids []int64
	for i, k := range []string{keyA, keyB, "CJ3333@api@cleTrois"} {
		id := e.cj(fmt.Sprintf("C%d", i), k)
		ids = append(ids, id)
		_, err := e.Test(ctx, id)
		must(t, err)
	}
	before := e.cjs.N("POST authentication/getAccessToken")
	must(t, e.UpdateAccount(ids[0], "C0", "CJ4444@api@cleQuatre", 1, false, 0))
	if _, err := e.Test(ctx, ids[0]); err == nil {
		t.Error("4e compte CJ accepté")
	}
	e.n(before, "jeton", e.cjs.N("POST authentication/getAccessToken")) // Bloqué avant tout appel.
	e.advance(25 * time.Hour)                                           // La limite est passée, mais c'est toujours le compte d'un autre.
	if _, err := e.Test(ctx, ids[0]); err == nil || !strings.Contains(err.Error(), "autre compte CJ") {
		t.Error(err)
	}
	must(t, e.UpdateAccount(ids[0], "C0", keyA, 1, false, 0))
	_, err := e.Test(ctx, ids[0])
	must(t, err)
}

// La base est occupée quand AliExpress répond « créée » : le numéro n'est pas perdu.
func TestSaveRetried(t *testing.T) {
	e := newEnv(t, func(tm *Timing) { tm.SaveDelays = []time.Duration{time.Second, time.Second} })
	h := e.shop("AB", e.ae("X"), 0)
	e.ali.Fail("aliexpress.ds.order.create", fake.Hold)
	done := make(chan *Error)
	go func() { _, err := e.buyAE(h, aeOrder("1")); done <- err }()
	e.ali.Arrived()
	tx, err := e.DB.Begin()
	must(t, err)
	e.ali.Release()
	time.Sleep(16 * time.Second) // Plus que l'attente de la base (15 s).
	must(t, tx.Rollback())
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if o := e.state(h, "aliexpress", "1", Created); len(o.Numbers) != 1 {
		t.Error(o.Numbers)
	}
}

// Le débit du solde et le mode réel sont revérifiés juste avant l'envoi.
func TestModesRecheckedBeforeSend(t *testing.T) {
	for code, modes := range map[string][3]bool{"paytype_forbidden": {true, true, false}, "purchases_disabled": {true, false, true}} {
		e := newEnv(t)
		acc := e.cj("Alpha", keyA)
		h := e.shop("AB", 0, acc)
		must(t, e.SetShopModes(h.ID, true, true, true))
		_, err := e.Test(context.Background(), acc)
		must(t, err)
		a, _ := e.Account(acc)
		q := e.queueOf(a)
		q.Block(400 * time.Millisecond)
		done := make(chan *Error)
		go func() { _, err := e.buyCJ(h, cjOrder("1", "payType", 2)); done <- err }()
		for all := 0; all == 0; all, _ = q.Len(0) {
			time.Sleep(time.Millisecond)
		}
		must(t, e.SetShopModes(h.ID, modes[0], modes[1], modes[2]))
		if err := <-done; err == nil || err.Code != code {
			t.Errorf("%s : %v", code, err)
		}
		e.n(0, "création", e.cjs.N(cj.OpCreate))
	}
}

// Une autre écriture de payType ou d'isSandbox ne part jamais chez CJ.
func TestFieldSpelling(t *testing.T) {
	e := newEnv(t)
	h := e.shop("AB", 0, e.cj("Alpha", keyA))
	for i, k := range []string{"PayType", "payType ", "pay_type", "pay-type", "is_sandbox", "order_number"} {
		e.refuse("bad_request")(e.buyCJ(h, cjOrder(fmt.Sprint("r", i), k, 2)))
	}
	e.n(0, "création", e.cjs.N(cj.OpCreate))
}

// Un numéro CJ illisible ne transforme pas une commande incertaine en succès sans numéro.
func TestWebhookBadNumber(t *testing.T) {
	e := newHooks(t)
	e.cjs.Fail(cj.OpCreate, fake.Cut)
	e.cjs.Fail(cj.OpOrder, "1600000")
	e.refuse("order_uncertain")(e.buyCJ(e.a, cjOrder("3")))
	e.send(200, orderMsg("message-1", "SD 26!0001", "AA-3", "CREATED"))
	e.state(e.a, "cj", "3", Uncertain)
	e.send(200, orderMsg("message-2", "SD_26_0001", "AA-3", "CREATED"))
	if o := e.state(e.a, "cj", "3", Created); len(o.Numbers) != 1 {
		t.Error(o.Numbers)
	}
}
