package relay

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flocom/supplyharbor/internal/fake"
	"github.com/flocom/supplyharbor/internal/store"
)

type hookEnv struct {
	*env
	acc    int64
	a, b   *Shop
	sa, sb *fake.Shop
	tok    string
}

// newHooks : deux boutiques reliées au même compte CJ, webhook enregistré.
func newHooks(t *testing.T) *hookEnv {
	e := &hookEnv{env: newEnv(t)}
	e.acc = e.cj("Alpha", keyA)
	mk := func(code string) (*Shop, *fake.Shop) {
		s := fake.NewShop()
		t.Cleanup(s.Close)
		h := e.shop(code, 0, e.acc)
		must(t, e.UpdateShop(h.ID, h.Name, s.URL, 0, e.acc))
		s.SetSecret(e.link(h.ID).Secret)
		return e.reload(h.ID), s
	}
	e.a, e.sa = mk("AA")
	e.b, e.sb = mk("BB")
	must(t, e.RegisterWebhook(context.Background(), e.acc))
	a, err := e.Account(e.acc)
	must(t, err)
	e.tok = a.WebhookToken
	e.advance(5 * time.Minute) // Fin du délai où CJ peut vérifier l'adresse sans signer.
	return e
}

func (e *hookEnv) send(want int, msg map[string]any) {
	e.t.Helper()
	msg["openId"] = 918273645
	body, sign := fake.Hook(openA, msg)
	if got := e.ReceiveCJ(e.tok, sign, body); got != want {
		e.t.Fatalf("réponse %d, attendu %d", got, want)
	}
}

func orderMsg(id, number, ref, status string) map[string]any {
	return map[string]any{"messageId": id, "type": "ORDER", "messageType": "UPDATE", "params": map[string]any{"cjOrderId": number, "orderNumber": ref, "orderStatus": status}}
}

func TestWebhookDelivery(t *testing.T) {
	e := newHooks(t)
	e.ok(e.buyCJ(e.a, cjOrder("1")))
	num := e.order(e.a, "cj", "1").Numbers[0]
	msg := orderMsg("m1", num, "AA-1", "UNSHIPPED")
	e.send(200, msg)
	e.send(200, msg) // CJ répète : une seule transmission.
	e.tick()
	got, bad, _ := e.sa.Seen()
	if len(got) != 1 || bad != 0 {
		t.Fatalf("%d message(s), %d signature(s) refusée(s)", len(got), bad)
	}
	if !strings.Contains(got[0], `"orderNumber":"1"`) || strings.Contains(got[0], openA) || strings.Contains(got[0], "AA-1") || !strings.Contains(got[0], num) {
		t.Errorf("message transmis : %s", got[0])
	}
	if l, _, _ := e.sb.Seen(); len(l) != 0 {
		t.Error("l'autre boutique a reçu le message")
	}
	e.state(e.a, "cj", "1", Paid)
	e.send(200, msg) // Même après la livraison.
	e.tick()
	if got, _, _ := e.sa.Seen(); len(got) != 1 {
		t.Error("doublon transmis après livraison")
	}
	var left int
	must(t, e.DB.QueryRow("SELECT count(*) FROM webhooks WHERE payload IS NOT NULL").Scan(&left))
	if left != 0 {
		t.Error("contenu gardé après livraison")
	}
	// Suivi : seulement le numéro CJ et la liste des références.
	e.send(200, map[string]any{"messageId": "m2", "type": "LOGISTIC", "params": map[string]any{"orderId": num, "storeOrderNumbers": []any{"AA-1"}, "trackingNumber": "TRACK99", "trackingStatus": 12}})
	e.tick()
	got, _, _ = e.sa.Seen()
	if len(got) != 2 || !strings.Contains(got[1], `"storeOrderNumbers":["1"]`) {
		t.Fatalf("suivi : %v", got)
	}
	if o := e.order(e.a, "cj", "1"); o.Tracking != "TRACK99" || !o.Final {
		t.Errorf("%+v", o)
	}
	// Produit et stock : ignorés, sans rien garder.
	e.send(200, map[string]any{"messageId": "m3", "type": "STOCK", "params": map[string]any{}})
	e.tick()
	if got, _, _ := e.sa.Seen(); len(got) != 2 {
		t.Error("message de stock transmis")
	}
}

func TestWebhookRefused(t *testing.T) {
	e := newHooks(t)
	body, sign := fake.Hook(openA, orderMsg("m", "SD1", "AA-1", "CREATED"))
	_, wrong := fake.Hook(openB, orderMsg("m", "SD1", "AA-1", "CREATED"))
	for name, c := range map[string]struct {
		token, sign string
		body        []byte
		want        int
	}{
		"signature d'un autre compte": {e.tok, wrong, body, 401},
		"corps modifié":               {e.tok, sign, append([]byte(" "), body...), 401},
		"sans signature":              {e.tok, "", body, 401},
		"jeton inconnu":               {"abcdefghijklmnop", sign, body, 404},
		"jeton vide":                  {"", sign, body, 404},
	} {
		if got := e.ReceiveCJ(c.token, c.sign, c.body); got != c.want {
			t.Errorf("%s : %d, attendu %d", name, got, c.want)
		}
	}
	var n int
	must(t, e.DB.QueryRow("SELECT count(*) FROM webhooks").Scan(&n))
	if n != 0 {
		t.Errorf("%d message(s) refusé(s) enregistré(s)", n)
	}
	// Signé mais illisible : 200, rien à garder.
	raw := []byte("pas du json")
	if got := e.ReceiveCJ(e.tok, signRaw(raw), raw); got != 200 {
		t.Error(got)
	}
}

func signRaw(b []byte) string { return signCJ(b, openA) }

func TestWebhookOffline(t *testing.T) {
	e := newHooks(t)
	e.ok(e.buyCJ(e.a, cjOrder("1")))
	e.ok(e.buyCJ(e.b, cjOrder("1")))
	na, nb := e.order(e.a, "cj", "1").Numbers[0], e.order(e.b, "cj", "1").Numbers[0]
	e.sa.Down(true)
	e.send(200, orderMsg("m1", na, "AA-1", "UNSHIPPED"))
	e.send(200, orderMsg("m2", nb, "BB-1", "UNSHIPPED"))
	e.tick()
	if l, _, _ := e.sb.Seen(); len(l) != 1 {
		t.Fatal("une boutique hors ligne retarde l'autre")
	}
	e.tick()
	if _, _, tries := e.sa.Seen(); tries != 1 {
		t.Fatalf("%d essais sans attendre", tries)
	}
	e.advance(61 * time.Second)
	e.tick()
	e.sa.Down(false)
	e.tick()
	if l, _, tries := e.sa.Seen(); tries != 2 || len(l) != 0 {
		t.Fatalf("%d essais", tries)
	}
	e.advance(5*time.Minute + time.Second)
	e.tick()
	if l, _, _ := e.sa.Seen(); len(l) != 1 {
		t.Fatal("message perdu au retour de la boutique")
	}

	// Relances épuisées : 1 envoi puis 5 relances, alerte, relance à la main.
	e.sa.Down(true)
	e.send(200, orderMsg("m3", na, "AA-1", "SHIPPED"))
	e.tick()
	for _, d := range e.Timing.WebhookDelays {
		e.advance(d + time.Second)
		e.tick()
	}
	if _, _, tries := e.sa.Seen(); tries != 3+6 {
		t.Fatalf("%d essais, attendu 9", tries)
	}
	failed, err := e.Webhooks(HookFailed, 10)
	must(t, err)
	if len(failed) != 1 || failed[0].LastError != "HTTP 503" || e.alerts("webhook") != 1 {
		t.Fatalf("%+v", failed)
	}
	e.sa.Down(false)
	must(t, e.Retry(failed[0].ID))
	e.tick()
	if l, _, _ := e.sa.Seen(); len(l) != 2 {
		t.Error("relance à la main")
	}
	if err := e.Retry(failed[0].ID); err == nil {
		t.Error("message livré relancé")
	}

	// 7 jours : le contenu est effacé.
	e.sa.Down(true)
	e.send(200, orderMsg("m4", na, "AA-1", "SHIPPED"))
	e.tick()
	e.advance(7*24*time.Hour + time.Hour)
	e.purge()
	var left int
	must(t, e.DB.QueryRow("SELECT count(*) FROM webhooks WHERE payload IS NOT NULL").Scan(&left))
	if left != 0 {
		t.Error("contenu gardé plus de 7 jours")
	}
}

func TestWebhookUnassigned(t *testing.T) {
	e := newHooks(t)
	e.send(200, orderMsg("m1", "SD-VIEILLE-1", "1234", "UNSHIPPED"))
	e.send(200, orderMsg("m2", "SD-VIEILLE-1", "1234", "SHIPPED"))
	e.tick()
	l, err := e.Webhooks(HookUnassigned, 10)
	must(t, err)
	if len(l) != 2 || l[0].Number != "SD-VIEILLE-1" || l[0].Reference != "1234" || e.alerts("attribuer") != 1 {
		t.Fatalf("%+v", l)
	}
	must(t, e.Assign(l[0].ID, e.b.ID))
	e.tick()
	if got, _, _ := e.sb.Seen(); len(got) != 2 || !strings.Contains(got[0], `"1234"`) {
		t.Fatalf("messages attribués : %v", got)
	}
	e.send(200, orderMsg("m3", "SD-VIEILLE-1", "1234", "DELIVERED")) // Les suivants arrivent tout seuls.
	e.tick()
	if got, _, _ := e.sb.Seen(); len(got) != 3 {
		t.Error("la commande attribuée n'a pas été retenue")
	}
	if err := e.Assign(l[0].ID, e.a.ID); err == nil {
		t.Error("message attribué deux fois")
	}
	// Une référence importée, sans préfixe, ne suffit jamais à deviner la boutique.
	e.send(200, orderMsg("m4", "SD-AUTRE-2", "1234", "UNSHIPPED"))
	if l, _ := e.Webhooks(HookUnassigned, 10); len(l) != 1 {
		t.Error("boutique devinée d'après une référence sans préfixe")
	}
	// Une commande d'un autre compte CJ non plus.
	other := e.shop("CC", 0, e.cj("Bravo", keyB))
	e.ok(e.buyCJ(other, cjOrder("1")))
	e.send(200, orderMsg("m5", e.order(other, "cj", "1").Numbers[0], "CC-1", "SHIPPED"))
	if l, _ := e.Webhooks(HookUnassigned, 10); len(l) != 2 {
		t.Error("message d'un compte attribué à la commande d'un autre")
	}
}

func TestWebhookNumbers(t *testing.T) {
	e := newHooks(t)
	e.ok(e.buyCJ(e.a, cjOrder("1")))
	e.ok(e.buyCJ(e.b, cjOrder("2")))
	first := e.order(e.a, "cj", "1").Numbers[0]
	// CJ change le numéro de la commande : la référence préfixée fait le lien.
	e.send(200, orderMsg("m1", "SD-NOUVEAU", "AA-1", "UNSHIPPED"))
	e.ok(e.call(e.a, "cj", cjGet("SD-NOUVEAU")))
	e.refuse("order_unknown")(e.call(e.b, "cj", cjGet("SD-NOUVEAU")))
	// Découpage en deux colis.
	e.send(200, map[string]any{"messageId": "m2", "type": "ORDERSPLIT", "params": map[string]any{"originalOrderId": first,
		"splitOrderList": []any{map[string]any{"orderCode": first + "-1"}, map[string]any{"orderCode": first + "-2"}}}})
	e.send(200, map[string]any{"messageId": "m3", "type": "LOGISTIC", "params": map[string]any{"orderId": first + "-2", "trackingNumber": "T2"}})
	// Colis partagé entre deux boutiques : chacune ne voit que sa référence.
	e.send(200, map[string]any{"messageId": "m4", "type": "LOGISTIC", "params": map[string]any{"orderId": "SD-GROUPE", "storeOrderNumbers": []any{"AA-1", "BB-2", "ZZ-9"}, "trackingNumber": "T4"}})
	e.tick()
	ga, _, _ := e.sa.Seen()
	gb, _, _ := e.sb.Seen()
	if len(ga) != 4 || len(gb) != 1 {
		t.Fatalf("%d et %d messages", len(ga), len(gb))
	}
	if !strings.Contains(ga[3], `"storeOrderNumbers":["1"]`) || !strings.Contains(gb[0], `"storeOrderNumbers":["2"]`) {
		t.Errorf("fuite entre boutiques : %s / %s", ga[3], gb[0])
	}
	// Une commande incertaine confirmée par CJ n'est plus incertaine.
	e.cjs.Fail("POST shopping/order/createOrderV2", fake.Cut)
	e.refuse("order_uncertain")(e.buyCJ(e.a, cjOrder("3")))
	e.send(200, orderMsg("m5", "SD-CONFIRME", "AA-3", "CREATED"))
	if o := e.state(e.a, "cj", "3", Created); o.Numbers[0] != "SD-CONFIRME" {
		t.Error(o.Numbers)
	}
	if n := e.alerts("incertaine"); n != 0 {
		t.Errorf("%d alerte(s) encore ouverte(s)", n)
	}
	if r := e.ok(e.buyCJ(e.a, cjOrder("3"))); !strings.Contains(string(r.Body), "SD-CONFIRME") {
		t.Errorf("%s", r.Body)
	}
	// Déclarée « non créée » à tort : CJ la signale, le relais prévient.
	e.cjs.Fail("POST shopping/order/createOrderV2", fake.Cut)
	e.refuse("order_uncertain")(e.buyCJ(e.a, cjOrder("4")))
	must(t, e.Resolve(e.order(e.a, "cj", "4").ID, nil))
	e.send(200, orderMsg("m6", "SD-REVENANTE", "AA-4", "CREATED"))
	e.state(e.a, "cj", "4", Created)
	if e.alerts("retrouvee") != 1 {
		t.Error("pas d'alerte")
	}
}

func TestWebhookRegistration(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := make([]byte, 2)
		_, _ = r.Body.Read(body)
		w.WriteHeader(e.ReceiveCJ(filepath.Base(r.URL.Path), r.Header.Get("sign"), body))
	}))
	defer front.Close()
	e.address = front.URL
	e.cjs.Set(func() { e.cjs.CheckURL = true }) // CJ appelle l'adresse avant de l'accepter.
	acc := e.cj("Alpha", keyA)
	e.Upkeep(ctx)
	e.n(0, "aucune boutique reliée", e.cjs.N("POST webhook/set"))
	e.shop("AA", 0, acc)
	e.Upkeep(ctx)
	e.Upkeep(ctx)
	e.n(1, "enregistrement", e.cjs.N("POST webhook/set"))
	a, _ := e.Account(acc)
	if a.WebhookURL != front.URL+"/webhooks/cj/"+a.WebhookToken || a.WebhookError != "" {
		t.Fatalf("%+v", a)
	}
	body := e.cjs.Calls("POST webhook/set")[0].Body
	for topic, want := range map[string]string{"order": "ENABLE", "logistics": "ENABLE", "product": "CANCEL", "stock": "CANCEL"} {
		if body[topic].(map[string]any)["type"] != want {
			t.Errorf("%s : %v", topic, body[topic])
		}
	}
	// Changement d'adresse : réenregistré tout seul.
	e.cjs.Set(func() { e.cjs.CheckURL = false })
	e.address = "https://nouvelle.exemple.fr"
	e.Upkeep(ctx)
	if a, _ = e.Account(acc); !strings.HasPrefix(a.WebhookURL, "https://nouvelle.exemple.fr/webhooks/cj/") {
		t.Fatal(a.WebhookURL)
	}
	// Refus de CJ : noté, réessayé plus tard, pas en boucle.
	e.address = "https://autre.exemple.fr"
	e.cjs.Fail("POST webhook/set", "1607003")
	e.Upkeep(ctx)
	e.Upkeep(ctx)
	e.n(3, "enregistrement refusé", e.cjs.N("POST webhook/set"))
	if a, _ = e.Account(acc); a.WebhookError == "" {
		t.Error("erreur non affichée")
	}
	e.advance(11 * time.Minute)
	e.Upkeep(ctx)
	e.n(4, "nouvel essai", e.cjs.N("POST webhook/set"))
	e.advance(25 * time.Hour)
	e.Upkeep(ctx)
	e.n(5, "rappel quotidien", e.cjs.N("POST webhook/set"))
}

func TestTelegram(t *testing.T) {
	e := newEnv(t)
	token := "123456789:AAFauxJetonTelegram_tres-secret-0"
	e.Alert("avant", "ancienne alerte")
	if e.SetTelegram("mauvais", "42") == nil || e.SetTelegram(token, "x y") == nil || e.SetTelegram("", "424242") == nil {
		t.Error("réglage invalide accepté")
	}
	must(t, e.SetTelegram(token, "424242"))
	e.Alert("k1", "première")
	e.Alert("k1", "première encore")
	e.tick()
	e.tg.SetStatus(500)
	e.Alert("k2", "deuxième")
	e.tick()
	e.tick() // Pas d'insistance avant la minute.
	e.tg.SetStatus(200)
	e.advance(2 * time.Minute)
	e.tick()
	paths, texts := e.tg.Seen()
	if len(texts) != 2 || !strings.Contains(texts[0], "première") || !strings.Contains(texts[1], "deuxième") || len(paths) != 3 {
		t.Fatalf("%q %d", texts, len(paths))
	}
	for _, p := range paths {
		if p != "/bot"+token+"/sendMessage" {
			t.Errorf("méthode Telegram interdite : %s", strings.ReplaceAll(p, token, "…"))
		}
	}
	e.tg.Close()
	err := e.SendTelegram(context.Background(), "x")
	if err == nil || strings.Contains(err.Error()+e.logs.String(), "AAFaux") {
		t.Error("jeton Telegram dans une erreur ou un journal")
	}
	must(t, e.SetTelegram("", ""))
	if _, on := e.Telegram(); on {
		t.Error("toujours réglé")
	}
}

func TestAccountAlerts(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	acc := e.cj("Alpha", keyA)
	h := e.shop("AA", 0, acc)
	e.advance(19 * 24 * time.Hour)
	e.watchAccounts(ctx)
	if e.alerts("inactif") != 0 {
		t.Fatal("alerte trop tôt")
	}
	e.advance(24*time.Hour + time.Hour)
	e.watchAccounts(ctx)
	e.watchAccounts(ctx)
	if e.alerts("inactif") != 1 {
		t.Fatal("20 jours sans commande : pas d'alerte")
	}
	e.ok(e.buyCJ(h, cjOrder("1")))
	e.advance(10 * 24 * time.Hour)
	e.watchAccounts(ctx)
	if e.alerts("inactif") != 1 {
		t.Error("alerte malgré un achat récent")
	}
	must(t, e.UpdateAccount(acc, "Alpha", "", 1, false, 5000))
	e.cjs.Set(func() {})
	e.watchAccounts(ctx)
	if e.alerts("solde") != 0 {
		t.Error("solde suffisant")
	}
	must(t, e.UpdateAccount(acc, "Alpha", "", 1, false, 20000))
	e.advance(7 * time.Hour)
	e.watchAccounts(ctx)
	if e.alerts("solde") != 1 {
		t.Error("solde bas : pas d'alerte")
	}
	text, err := e.Test(ctx, acc)
	if err != nil || !strings.Contains(text, "4") {
		t.Error(text, err)
	}
	if a, _ := e.Account(acc); a.Level != 4 || a.ExtLabel != "Alpha" {
		t.Error("vitesse annoncée par CJ non retenue")
	}
}

// Un scénario complet, puis la recherche de chaque donnée client et de chaque secret, en clair.
func TestNothingLeaks(t *testing.T) {
	e := newHooks(t)
	ctx := context.Background()
	client := []string{"Jeanne-Reconnaissable", "17 rue Introuvable", "0699887766", "jeanne@exemple-client.fr", "Villeperdue"}
	ae := e.ae("Un")
	must(t, e.UpdateShop(e.a.ID, "Boutique AA", e.sa.URL, ae, e.acc))
	bot := "123456789:AAFauxJetonTelegram_tres-secret-0"
	must(t, e.SetTelegram(bot, "424242"))

	person := map[string]any{"contact_person": client[0], "address": client[1], "mobile_no": client[2], "email": client[3], "city": client[4]}
	fill := func(in Input) Input {
		if p, ok := in.Request.Params[orderParam].(map[string]any); ok {
			p["logistics_address"] = person
		} else {
			in.Request.Params["shippingCustomerName"], in.Request.Params["shippingAddress"] = client[0], strings.Join(client, " ")
		}
		return in
	}
	const aeCreate, cjCreate = "aliexpress.ds.order.create", "POST shopping/order/createOrderV2"
	for i, m := range []fake.Mode{"", fake.Limit, fake.Lost, fake.Err500, fake.Garbage, "isv.address-invalid", "code inconnu 17 rue Introuvable"} {
		ref := string(rune('a' + i))
		if m != "" {
			e.ali.Fail(aeCreate, m)
			e.cjs.Fail(cjCreate, m)
		}
		_, _ = e.buyAE(e.a, fill(aeOrder(ref)))
		_, _ = e.buyCJ(e.a, fill(cjOrder(ref)))
		_, _ = e.buyCJ(e.b, fill(cjOrder(ref)))
	}
	_, _ = e.buyCJ(e.a, fill(cjOrder("a"))) // Contenu identique, puis différent.
	_, _ = e.buyCJ(e.a, fill(cjOrder("a", "remark", client[0])))
	_, _ = e.buyCJ(e.a, fill(cjOrder(client[1]))) // Une adresse n'est pas une référence.
	num := e.order(e.a, "cj", "a").Numbers[0]
	e.ok(e.call(e.a, "cj", cjGet(num)))
	e.ok(e.call(e.a, "aliexpress", aeGet(e.order(e.a, "aliexpress", "a").Numbers[0])))
	freight := cjRead("product/query", map[string]string{"pid": client[1]})
	_, _ = e.call(e.a, "cj", freight)
	_, _ = e.call(e.a, "cj", cjRead(client[1], nil))

	e.sa.Down(true)
	m := orderMsg("m1", num, "AA-a", "UNSHIPPED")
	m["params"].(map[string]any)["shippingAddress"] = strings.Join(client, " ")
	e.send(200, m) // Reste en attente, chiffré.
	u := orderMsg("m2", "SD-INCONNUE", client[0]+" "+client[1], "UNSHIPPED")
	u["params"].(map[string]any)["phone"] = client[2]
	e.send(200, u)
	e.tick()
	e.Upkeep(ctx)
	e.tick()
	must(t, e.Backup(ctx))

	secrets := []string{keyA, appSecret, openA, bot, "ACCES-", "RENOUV-", "JETON-", "R-CJ1111", e.tok[:0] + e.sa.Secret, e.sb.Secret, e.Vault.Text()}
	logs := e.logs.String()
	if len(logs) < 1000 {
		t.Fatal("journaux vides : le test ne prouve rien")
	}
	hay := map[string]string{"journaux": logs}
	must(t, filepath.Walk(e.dir, func(p string, i os.FileInfo, err error) error {
		if err != nil || i.IsDir() || filepath.Base(p) == "cle-secrete.txt" {
			return err
		}
		raw, err := os.ReadFile(p)
		hay[strings.TrimPrefix(p, e.dir)] = string(raw)
		return err
	}))
	if len(hay) < 4 || !strings.Contains(hay["/"+store.File]+hay["/"+store.File+"-wal"], num) {
		t.Fatalf("base mal lue : %d fichiers", len(hay))
	}
	for where, text := range hay {
		for _, x := range append(append([]string{}, client...), secrets...) {
			if x == e.Vault.Text() && strings.HasPrefix(where, "/sauvegardes/") {
				continue // Une sauvegarde contient sa clé, et elle seule.
			}
			if strings.Contains(text, x) {
				t.Errorf("« %s » en clair dans %s", x, where)
			}
		}
	}
	// SafeCode remplace les espaces : l'adresse ne doit pas survivre sous cette forme non plus.
	for where, text := range hay {
		if strings.Contains(text, "rue_Introuvable") || strings.Contains(text, "Jeanne") {
			t.Errorf("donnée client déguisée dans %s", where)
		}
	}
	if strings.Contains(logs, e.tok) {
		t.Error("jeton de webhook journalisé")
	}
}
