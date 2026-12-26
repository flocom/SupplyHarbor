package web

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/flocom/supplyharbor/internal/aliexpress"
	"github.com/flocom/supplyharbor/internal/cj"
	"github.com/flocom/supplyharbor/internal/cloudflare"
	"github.com/flocom/supplyharbor/internal/fake"
	"github.com/flocom/supplyharbor/internal/relay"
	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/vault"
)

// apiHost est un processus sans tunnel : l'installation est déjà finie.
type apiHost struct{}

func (apiHost) Zones(context.Context, string) ([]cloudflare.Zone, error) { return nil, nil }
func (apiHost) UpdateNow(context.Context) (string, error)                { return "", nil }
func (apiHost) CreateTunnel(context.Context, string, cloudflare.Zone, string) (string, error) {
	return "", nil
}
func (apiHost) Protect(context.Context, string, cloudflare.Zone, string, string) (cloudflare.Access, error) {
	return cloudflare.Access{}, nil
}
func (apiHost) Verify(context.Context, string, cloudflare.Access) error { return nil }
func (apiHost) AddressConfirmed(string, bool)                           {}
func (apiHost) AddressCancelled()                                       {}
func (apiHost) Finished()                                               {}
func (apiHost) NewCode() error                                          { return nil }
func (apiHost) TunnelState() string                                     { return "externe" }
func (apiHost) PublicIP(context.Context) string                         { return "" }
func (apiHost) LocalService() string                                    { return "http://127.0.0.1:8787" }
func (apiHost) Version() string                                         { return "test" }

const apiAddress = "https://supply.exemple.fr"

type apiEnv struct {
	t    *testing.T
	srv  *Server
	http *httptest.Server
	ali  *fake.AliExpress
	cjs  *fake.CJ
	seq  int
}

func newAPI(t *testing.T) *apiEnv {
	t.Helper()
	e := &apiEnv{t: t, ali: fake.NewAliExpress()}
	e.ali.Apps["50001234"] = "secretApplicationAE"
	e.cjs = fake.NewCJ(&fake.CJAccount{Key: "CJ1@api@cleAlpha", OpenID: "91827", Name: "Alpha"})
	dir := t.TempDir()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	v, err := vault.Create(dir)
	check(err)
	db, err := store.Open(filepath.Join(dir, store.File))
	check(err)
	check(store.SetSetting(db, KeyAddress, apiAddress))
	check(store.SetSetting(db, KeyInstalled, "1"))
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	tm := relay.DefaultTiming()
	tm.CJInterval, tm.CJGap = time.Millisecond, 0
	svc, err := relay.New(relay.Options{DB: db, Vault: v, Log: log, AE: aliexpress.New(e.ali.URL, time.Now), CJ: cj.New(e.cjs.URL), Timing: tm, AllowHTTPShops: true,
		Address: func() string { return store.Setting(db, KeyAddress) }})
	check(err)
	e.srv, err = New(&Server{Relay: svc, DB: db, Vault: v, Log: log, Host: apiHost{}})
	check(err)
	e.http = httptest.NewServer(e.srv.Handler())
	t.Cleanup(func() { e.http.Close(); e.ali.Close(); e.cjs.Close(); db.Close() })
	return e
}

func (e *apiEnv) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}

// do envoie une demande au nom de domaine voulu.
func (e *apiEnv) do(verb, host, path string, header map[string]string, body []byte) (int, http.Header, string) {
	e.t.Helper()
	req, err := http.NewRequest(verb, e.http.URL+path, bytes.NewReader(body))
	e.must(err)
	req.Host = host
	for k, v := range header {
		req.Header.Set(k, v)
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Do(req)
	e.must(err)
	defer res.Body.Close()
	out, err := io.ReadAll(res.Body)
	e.must(err)
	return res.StatusCode, res.Header, string(out)
}

type shopLink struct {
	ID     string `json:"i"`
	Secret string `json:"s"`
}

func (e *apiEnv) signed(l shopLink, verb, path, body string) (int, http.Header, string) {
	e.t.Helper()
	e.seq++
	ts, nonce := strconv.FormatInt(time.Now().Unix(), 10), "nonce-de-test-"+strconv.Itoa(100000+e.seq)
	return e.do(verb, "supply.exemple.fr", path, map[string]string{
		relay.HeaderShop: l.ID, relay.HeaderTimestamp: ts, relay.HeaderNonce: nonce,
		relay.HeaderSignature: relay.Signature(l.Secret, ts, nonce, verb, path, []byte(body)),
	}, []byte(body))
}

func (e *apiEnv) shop(code string, ae, cjID int64) (int64, shopLink) {
	e.t.Helper()
	r := e.srv.Relay
	id, err := r.AddShop(code, code, "", ae, cjID)
	e.must(err)
	e.must(r.SetShopModes(id, true, true, false))
	text, err := r.NewLink(id)
	e.must(err)
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(text, "SH1."))
	e.must(err)
	var l shopLink
	e.must(json.Unmarshal(raw, &l))
	return id, l
}

func TestHostGuard(t *testing.T) {
	e := newAPI(t)
	local := strings.TrimPrefix(e.http.URL, "http://")
	for _, c := range []struct {
		host, path string
		want       int
	}{
		{"supply.exemple.fr", "/", 303},
		{"SUPPLY.exemple.fr:443", "/", 303},
		{"autre.exemple.fr", "/", 421},
		{"supply.exemple.fr.pirate.com", "/admin", 421},
		{"abc.trycloudflare.com", "/admin", 421},
		{local, "/", 421},
		{local, "/admin", 421},
		{local, "/v1/status", 421},
		{local, "/healthz", 200},
		{"autre.exemple.fr", "/healthz", 421},
	} {
		if got, _, _ := e.do("GET", c.host, c.path, nil, nil); got != c.want {
			t.Errorf("%s%s : %d, attendu %d", c.host, c.path, got, c.want)
		}
	}
}

func TestSignedAPI(t *testing.T) {
	e := newAPI(t)
	r := e.srv.Relay
	acc, err := r.AddCJ("Alpha", "CJ1@api@cleAlpha", 1, false)
	e.must(err)
	_, a := e.shop("AA", 0, acc)
	_, b := e.shop("BB", 0, acc)

	order := `{"verb":"post","path":"/shopping/order/createOrderV2","query":[],"body":{"orderNumber":"77","payType":3,"n":12345678901234567890},"meta":{"expected_total":"12.5","currency":"usd"}}`
	code, h, body := e.signed(a, "POST", "/v1/cj/call", order)
	if code != 200 || h.Get("X-SH-Order-State") != "creee" || !strings.Contains(body, `"orderNumber":"77"`) {
		t.Fatalf("%d %v %s", code, h, body)
	}
	var doc struct{ Data struct{ OrderID string } }
	e.must(json.Unmarshal([]byte(body), &doc))
	get := `{"verb":"GET","path":"shopping/order/getOrderDetail","query":{"orderId":"` + doc.Data.OrderID + `"},"body":[],"meta":[]}`
	if code, _, body := e.signed(a, "POST", "/v1/cj/call", get); code != 200 || !strings.Contains(body, `"orderNum":"77"`) {
		t.Errorf("%d %s", code, body)
	}
	relayErr := func(name, want string, code int, body string) {
		t.Helper()
		var v struct {
			E struct {
				Code, Message string
				After         *int `json:"retry_after"`
			} `json:"relay_error"`
		}
		if json.Unmarshal([]byte(body), &v) != nil || v.E.Code != want || v.E.Message == "" || code < 400 {
			t.Errorf("%s : %d %s, attendu %s", name, code, body, want)
		}
	}
	try := func(name, want string, l shopLink, verb, path, body string) {
		t.Helper()
		c, _, out := e.signed(l, verb, path, body)
		relayErr(name, want, c, out)
	}
	try("commande d'une autre boutique", "order_unknown", b, "POST", "/v1/cj/call", get)
	try("méthode interdite", "forbidden_operation", a, "POST", "/v1/cj/call", `{"verb":"POST","path":"webhook/set","body":{}}`)
	try("webhook/set en minuscules", "forbidden_operation", a, "POST", "/v1/cj/call", `{"verb":"post","path":"webhook/set/","body":{}}`)
	try("jeton imposé", "bad_request", a, "POST", "/v1/aliexpress/call", `{"method":"aliexpress.ds.product.get","params":{"Access_Token":"x"}}`)
	try("corps illisible", "bad_request", a, "POST", "/v1/cj/call", `[1]`)
	try("query imbriquée", "bad_request", a, "POST", "/v1/cj/call", `{"verb":"GET","path":"product/query","query":{"a":{"b":1}}}`)
	try("montant absent", "missing_total", a, "POST", "/v1/cj/call", `{"verb":"POST","path":"shopping/order/createOrderV2","body":{"orderNumber":"78"}}`)
	try("mauvais secret", "bad_signature", shopLink{a.ID, b.Secret}, "GET", "/v1/status", "")
	c, _, out := e.do("GET", "supply.exemple.fr", "/v1/status", nil, nil)
	relayErr("sans en-têtes", "bad_signature", c, out)
	c, _, out = e.do("GET", "supply.exemple.fr", "/v1/autre", nil, nil)
	relayErr("adresse inconnue", "not_found", c, out)
	if c, _, _ := e.signed(a, "POST", "/v1/cj/call", `{"x":"`+strings.Repeat("a", 1<<20)+`"}`); c != 413 {
		t.Errorf("demande démesurée : %d", c)
	}

	code, _, body = e.signed(a, "GET", "/v1/status", "")
	if code != 200 || !strings.Contains(body, `"remaining":40000`) || !strings.Contains(body, `"aliexpress":null`) || strings.Contains(body, "cleAlpha") {
		t.Errorf("%d %s", code, body)
	}
	if n := len(e.cjs.Orders()); n != 1 {
		t.Errorf("%d commandes", n)
	}
}

func TestOAuthCallback(t *testing.T) {
	e := newAPI(t)
	r := e.srv.Relay
	app, err := r.SaveApp(0, "Appli", "50001234", "secretApplicationAE", 100)
	e.must(err)
	acc, err := r.AddAliExpress("Acheteur principal", app)
	e.must(err)
	// Une session d'administrateur, puis une demande lancée depuis elle.
	rec := httptest.NewRecorder()
	_, err = e.srv.open(rec, httptest.NewRequest("GET", "/", nil), scopeCloud+"moi")
	e.must(err)
	cookie := rec.Result().Cookies()[0]
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
		t.Error("témoin de session mal protégé")
	}
	link, err := r.StartAuth(acc, cookie.Value)
	e.must(err)
	u, err := url.Parse(link)
	e.must(err)
	back := "/oauth/callback?code=" + e.ali.Code(fake.Buyer{ID: "B1", Label: "acheteur1"}) + "&state=" + u.Query().Get("state")
	if code, _, _ := e.do("GET", "supply.exemple.fr", back, nil, nil); code != 403 {
		t.Errorf("sans session : %d", code)
	}
	if code, _, _ := e.do("GET", "supply.exemple.fr", back, map[string]string{"Cookie": cookieName + "=faux"}, nil); code != 403 {
		t.Errorf("fausse session : %d", code)
	}
	header := map[string]string{"Cookie": cookieName + "=" + cookie.Value}
	if code, _, body := e.do("GET", "supply.exemple.fr", back, header, nil); code != 200 || !strings.Contains(body, "acheteur1") {
		t.Fatalf("%d %s", code, body)
	}
	if code, _, _ := e.do("GET", "supply.exemple.fr", back, header, nil); code != 400 {
		t.Errorf("retour rejoué : %d", code)
	}
}

func TestWebhookEndpoint(t *testing.T) {
	e := newAPI(t)
	r := e.srv.Relay
	acc, err := r.AddCJ("Alpha", "CJ1@api@cleAlpha", 1, false)
	e.must(err)
	e.must(r.RegisterWebhook(context.Background(), acc))
	a, err := r.Account(acc)
	e.must(err)
	path := strings.TrimPrefix(a.WebhookURL, apiAddress)
	if path != "/webhooks/cj/"+a.WebhookToken {
		t.Fatal(a.WebhookURL)
	}
	body, sign := fake.Hook("91827", map[string]any{"messageId": "m1", "type": "ORDER", "params": map[string]any{"cjOrderId": "SD-1", "orderNumber": "12"}})
	at := time.Now()
	code, _, out := e.do("POST", "supply.exemple.fr", path, map[string]string{"sign": sign}, body)
	if code != 200 || time.Since(at) > 3*time.Second {
		t.Errorf("%d %s", code, out)
	}
	if code, _, _ := e.do("POST", "supply.exemple.fr", path, map[string]string{"sign": "ZmF1eA=="}, body); code != 401 {
		t.Errorf("fausse signature : %d", code)
	}
	if code, _, _ := e.do("POST", "supply.exemple.fr", "/webhooks/cj/jeton-qui-n-existe-pas", map[string]string{"sign": sign}, body); code != 404 {
		t.Errorf("jeton inconnu : %d", code)
	}
	if code, _, _ := e.do("POST", "autre.exemple.fr", path, map[string]string{"sign": sign}, body); code != 421 {
		t.Errorf("autre domaine : %d", code)
	}
	l, err := r.Webhooks(relay.HookUnassigned, 10)
	e.must(err)
	if len(l) != 1 || l[0].Number != "SD-1" {
		t.Errorf("%+v", l)
	}
}
