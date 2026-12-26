package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flocom/supplyharbor/internal/aliexpress"
	"github.com/flocom/supplyharbor/internal/cj"
	"github.com/flocom/supplyharbor/internal/fake"
	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/supplier"
	"github.com/flocom/supplyharbor/internal/vault"
)

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.b.String() }

type env struct {
	*Service
	t       *testing.T
	ali     *fake.AliExpress
	cjs     *fake.CJ
	tg      *fake.Telegram
	logs    *syncBuffer
	dir     string
	address string
	app     int64

	mu     sync.Mutex
	offset time.Duration
}

func (e *env) advance(d time.Duration) { e.mu.Lock(); e.offset += d; e.mu.Unlock() }

func (e *env) clock() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return time.Now().Add(e.offset)
}

func fastTiming() Timing {
	t := DefaultTiming()
	t.CJInterval, t.CJGap = time.Millisecond, 0
	t.LimitDelays = []time.Duration{10 * time.Millisecond, 20 * time.Millisecond}
	t.RetryDelays = []time.Duration{time.Millisecond, time.Millisecond}
	t.SaveDelays = []time.Duration{time.Millisecond, 10 * time.Millisecond}
	t.Jitter = time.Millisecond
	t.TokenBackoff = 100 * time.Millisecond
	return t
}

const (
	keyA, keyB = "CJ1111@api@cleSecreteAlpha", "CJ2222@api@cleSecreteBravo"
	openA      = "918273645"
	openB      = "564738291"
	appKey     = "50001234"
	appSecret  = "secretApplicationAE"
)

func newEnv(t *testing.T, tune ...func(*Timing)) *env {
	t.Helper()
	e := &env{t: t, logs: &syncBuffer{}, dir: t.TempDir(), address: "https://supply.exemple.fr"}
	e.ali = fake.NewAliExpress()
	e.ali.Apps[appKey], e.ali.Now = appSecret, e.clock
	e.cjs = fake.NewCJ(
		&fake.CJAccount{Key: keyA, OpenID: openA, Name: "Alpha", Balance: 100},
		&fake.CJAccount{Key: keyB, OpenID: openB, Name: "Bravo", Balance: 100},
		&fake.CJAccount{Key: "CJ3333@api@cleTrois", OpenID: "3", Name: "Trois"},
		&fake.CJAccount{Key: "CJ4444@api@cleQuatre", OpenID: "4", Name: "Quatre"},
	)
	e.tg = fake.NewTelegram()
	t.Cleanup(func() {
		e.ali.Release() // Un test raté ne doit pas laisser un appel retenu.
		e.cjs.Release()
		e.ali.Close()
		e.cjs.Close()
		e.tg.Close()
	})
	tm := fastTiming()
	for _, f := range tune {
		f(&tm)
	}
	v, err := vault.Create(e.dir)
	must(t, err)
	e.start(v, tm)
	t.Cleanup(func() { e.DB.Close() })
	return e
}

func (e *env) start(v *vault.Vault, tm Timing) {
	db, err := store.Open(filepath.Join(e.dir, store.File))
	must(e.t, err)
	s, err := New(Options{
		DB: db, Vault: v, Log: slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug})), Now: e.clock,
		AE: aliexpress.New(e.ali.URL, e.clock), CJ: cj.New(e.cjs.URL), Timing: tm, TelegramBase: e.tg.URL, AllowHTTPShops: true,
		Address: func() string { return e.address }, BackupDir: filepath.Join(e.dir, "sauvegardes"),
	})
	must(e.t, err)
	e.Service = s
}

// restart imite un arrêt brutal : une base rouverte par un processus neuf.
func (e *env) restart() {
	v, err := vault.Load(e.dir)
	must(e.t, err)
	old := e.DB
	e.start(v, e.Timing)
	e.t.Cleanup(func() { old.Close() })
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (e *env) application() int64 {
	if e.app == 0 {
		id, err := e.SaveApp(0, "Appli", appKey, appSecret, 1000)
		must(e.t, err)
		e.app = id
		_, err = e.DB.Exec("UPDATE ae_apps SET rate_ms = 1")
		must(e.t, err)
	}
	return e.app
}

func (e *env) authorize(id int64, b fake.Buyer) error {
	link, err := e.StartAuth(id, "session")
	must(e.t, err)
	u, err := url.Parse(link)
	must(e.t, err)
	_, err = e.FinishAuth(context.Background(), u.Query().Get("state"), e.ali.Code(b), "session")
	return err
}

func (e *env) ae(name string) int64 {
	e.t.Helper()
	id, err := e.AddAliExpress(name, e.application())
	must(e.t, err)
	must(e.t, e.authorize(id, fake.Buyer{ID: "acheteur-" + name, Label: name}))
	return id
}

func (e *env) cj(name, key string) int64 {
	e.t.Helper()
	id, err := e.AddCJ(name, key, 1, false)
	must(e.t, err)
	return id
}

// shop crée une boutique prête à acheter pour de vrai (chez le faux fournisseur).
func (e *env) shop(code string, ae, cjID int64) *Shop {
	e.t.Helper()
	id, err := e.AddShop(code, "Boutique "+code, "", ae, cjID)
	must(e.t, err)
	must(e.t, e.SetShopModes(id, true, true, false))
	return e.reload(id)
}

func (e *env) reload(id int64) *Shop {
	h, err := e.Shop(id)
	must(e.t, err)
	return h
}

type link struct {
	URL    string `json:"u"`
	ID     string `json:"i"`
	Secret string `json:"s"`
}

func (e *env) link(shop int64) link {
	e.t.Helper()
	code, err := e.NewLink(shop)
	must(e.t, err)
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(code, "SH1."))
	must(e.t, err)
	var l link
	must(e.t, json.Unmarshal(raw, &l))
	return l
}

const orderParam = "param_place_order_request4_open_api_d_t_o"

func aeOrder(ref string, extra ...string) Input {
	p := map[string]any{"out_order_id": ref, "product_items": []any{map[string]any{"product_id": "1005", "product_count": 1}}}
	for _, x := range extra {
		p["logistics_address"] = map[string]any{"address": x}
	}
	return Input{Request: supplier.Request{Op: aliexpress.OpCreate, Params: map[string]any{orderParam: p}}, Meta: Meta{Total: "12.50", Currency: "EUR"}}
}

func cjOrder(ref string, extra ...any) Input {
	p := map[string]any{"orderNumber": ref, "payType": 3, "shippingAddress": "1 rue X"}
	for i := 0; i+1 < len(extra); i += 2 {
		p[extra[i].(string)] = extra[i+1]
	}
	return Input{Request: supplier.Request{Op: cj.OpCreate, Verb: "POST", Path: "shopping/order/createOrderV2", Params: p}, Meta: Meta{Total: "10", Currency: "USD"}}
}

func aeRead(op string, params map[string]any) Input {
	return Input{Request: supplier.Request{Op: op, Params: params}}
}

func aeGet(number string) Input {
	return aeRead(aliexpress.OpOrder, map[string]any{"single_order_query": map[string]any{"order_id": number}})
}

func cjRead(path string, query map[string]string) Input {
	return Input{Request: supplier.Request{Op: "GET " + path, Verb: "GET", Path: path, Query: query}}
}

func cjGet(id string) Input {
	return cjRead("shopping/order/getOrderDetail", map[string]string{"orderId": id})
}

func (e *env) call(h *Shop, sup string, in Input) (Answer, *Error) {
	return e.Call(context.Background(), e.reload(h.ID), sup, in)
}

func (e *env) buyAE(h *Shop, in Input) (Answer, *Error) { return e.call(h, supplier.AliExpress, in) }
func (e *env) buyCJ(h *Shop, in Input) (Answer, *Error) { return e.call(h, supplier.CJ, in) }

// ok exige une réponse du fournisseur, pas une erreur du relais.
func (e *env) ok(a Answer, err *Error) Answer {
	e.t.Helper()
	if err != nil {
		e.t.Fatalf("erreur du relais : %v", err)
	}
	return a
}

func (e *env) refuse(code string) func(Answer, *Error) {
	return func(a Answer, err *Error) {
		e.t.Helper()
		if err == nil || err.Code != code {
			e.t.Fatalf("attendu %s, reçu %v %s", code, err, a.Body)
		}
	}
}

func (e *env) order(h *Shop, sup, ref string) *Order {
	e.t.Helper()
	o, err := loadOrder(e.DB, "shop_id=? AND supplier=? AND reference=?", h.ID, sup, ref)
	must(e.t, err)
	if o == nil {
		e.t.Fatalf("commande %s absente", ref)
	}
	return o
}

func (e *env) state(h *Shop, sup, ref, want string) *Order {
	e.t.Helper()
	o := e.order(h, sup, ref)
	if o.State != want {
		e.t.Fatalf("%s : état %s (%s, %s), attendu %s", ref, o.State, o.Code, o.Note, want)
	}
	return o
}

func (e *env) alerts(part string) int {
	e.t.Helper()
	var n int
	must(e.t, e.DB.QueryRow("SELECT count(*) FROM alerts WHERE key LIKE ? AND closed_at = 0", part+"%").Scan(&n))
	return n
}

func (e *env) n(want int, op string, got int) {
	e.t.Helper()
	if want != got {
		e.t.Fatalf("%s : %d appel(s), attendu %d", op, got, want)
	}
}

// tick fait un passage de transmission et attend sa fin.
func (e *env) tick() {
	e.job(func() { e.deliver(context.Background()); e.sendAlerts(context.Background()) })
	e.work.Wait()
}

func signCJ(body []byte, openID string) string { return cj.Sign(body, openID) }
