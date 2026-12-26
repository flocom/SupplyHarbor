package aliexpress

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/flocom/supplyharbor/internal/supplier"
)

var _ supplier.Supplier = (*Module)(nil)

var fixed = time.UnixMilli(1517820392000)

func module(base string) *Module { return New(base, func() time.Time { return fixed }) }

func TestSignVectors(t *testing.T) {
	business := map[string]string{
		"access_token": "test", "aliexpress_category_id": "200135143", "app_key": "123456",
		"method":      "aliexpress.logistics.redefining.getonlinelogisticsinfo",
		"sign_method": "sha256", "timestamp": "1517820392000", "vide": "", "sign": "ignorée",
	}
	if got := Sign(business, "helloworld", ""); got != "F7F7926B67316C9D1E8E15F7E66940ED3059B1638C497D77973F30046EFB5BBB" {
		t.Error("métier : " + got)
	}
	system := map[string]string{"app_key": "12345678", "code": "3_500102_JxZ05Ux3cnnSSUm6dCxYg6Q26", "sign_method": "sha256", "timestamp": "1517820392000"}
	if got := Sign(system, "helloworld", "/auth/token/create"); got != "35607762342831B6A417A0DED84B79C05FEFBF116969C48AD6DC00279A9F4D81" {
		t.Error("système : " + got)
	}
}

func TestAllowlistAndReserved(t *testing.T) {
	m := module("http://x")
	if len(allowed) != 7 {
		t.Error("sept méthodes attendues")
	}
	for _, op := range []string{"aliexpress.ds.image.search", "aliexpress.trade.buy.placeorder", ""} {
		if _, ok := m.Lookup(op); ok {
			t.Error("autorisée : " + op)
		}
	}
	for _, k := range []string{"app_key", "Access_Token", "sign", "session", "timestamp", "method", "sign_method"} {
		if !Reserved(k) {
			t.Error("non réservé : " + k)
		}
	}
	if Reserved("product_id") {
		t.Error("product_id n'est pas réservé")
	}
}

func TestCall(t *testing.T) {
	var form url.Values
	var uri string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		form, _ = url.ParseQuery(string(b))
		uri = r.URL.String()
		io.WriteString(w, `{"aliexpress_ds_freight_query_response":{"result":{"success":true}}}`)
	}))
	defer srv.Close()
	params, _ := supplier.Decode([]byte(`{"queryDeliveryReq":{"productId":1005000000000000001,"ville":"Évry/<b>"},"oui":true,"rien":null}`))
	r := module(srv.URL).Call(context.Background(), supplier.Creds{AppKey: "k", AppSecret: "s", AccessToken: "t"}, supplier.Request{Op: OpFreight, Params: params})
	if r.Kind != supplier.OK || uri != "/sync?method="+OpFreight {
		t.Fatalf("%+v %s", r, uri)
	}
	if got := form.Get("queryDeliveryReq"); got != `{"productId":1005000000000000001,"ville":"Évry/<b>"}` {
		t.Error(got)
	}
	if form.Get("oui") != "true" || form.Has("rien") || form.Get("timestamp") != "1517820392000" || form.Get("access_token") != "t" {
		t.Error(form)
	}
	signed := map[string]string{}
	for k := range form {
		signed[k] = form.Get(k)
	}
	if form.Get("sign") != Sign(signed, "s", "") {
		t.Error("signature")
	}
}

func TestToken(t *testing.T) {
	answer := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rest/auth/token/create" {
			t.Error(r.URL.Path)
		}
		io.WriteString(w, answer)
	}))
	defer srv.Close()
	get := func(a string) (Tokens, supplier.Reply) {
		answer = a
		return module(srv.URL).Token(context.Background(), supplier.Creds{AppKey: "k", AppSecret: "s"}, "/auth/token/create", "code", "c")
	}
	tok, r := get(`{"code":"0","access_token":"a","refresh_token":"r","expires_in":3600,"refresh_expires_in":7200,"user_id":"200042362","account":"x@y.fr"}`)
	if r.Kind != supplier.OK || !tok.Refreshable || !tok.Expires.Equal(fixed.Add(time.Hour)) || tok.ID != "user_id:200042362" || tok.Label != "x@y.fr" {
		t.Errorf("%+v %+v", tok, r)
	}
	if tok, _ := get(`{"access_token":"a","refresh_token":"r","expires_in":3600,"refresh_expires_in":0}`); tok.Refreshable {
		t.Error("refresh_expires_in = 0 : pas de renouvellement")
	}
	if tok, _ := get(`{"access_token":"a","expire_time":4804563378176,"expires_in":3153599922}`); tok.Expires.UnixMilli() != 4804563378176 {
		t.Error(tok.Expires)
	}
	if _, r := get(`{"code":"0"}`); r.Kind != supplier.Unreadable {
		t.Error("une réponse sans jeton n'est pas un succès")
	}
	if _, r := get(`{"code":"InvalidCode","message":"x","type":"ISV"}`); r.Kind != supplier.Refused {
		t.Error(r.Kind)
	}
}

func TestClassify(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
		kind   supplier.Kind
	}{
		{"succès", 200, `{"a_response":{}}`, supplier.OK},
		{"code zéro", 200, `{"code":"0","access_token":"x","message":""}`, supplier.OK},
		{"limite du 23 décembre", 200, `{"type":"ISV","code":"ApiCallLimit","message":"Api access frequency exceeds the limit. this ban will last 1 seconds"}`, supplier.Limited},
		{"429", 429, `x`, supplier.Limited},
		{"jeton", 200, `{"code":"IllegalAccessToken","message":"x","type":"ISV"}`, supplier.BadToken},
		{"session", 200, `{"error_response":{"code":27,"msg":"Invalid session","sub_code":"invalid-session"}}`, supplier.BadToken},
		{"indisponible", 200, `{"code":"ServiceUnavailable","message":"x","type":"ISP"}`, supplier.Temporary},
		{"sous-code isp", 200, `{"error_response":{"code":15,"msg":"x","sub_code":"isp.top-remote-error"}}`, supplier.Temporary},
		{"5xx", 502, `{}`, supplier.Temporary},
		{"illisible", 200, `<html>`, supplier.Unreadable},
		{"redirection", 307, `{}`, supplier.Unreadable},
		{"signature", 200, `{"code":"IncompleteSignature","message":"x","type":"ISV"}`, supplier.Refused},
		{"permission", 200, `{"error_response":{"code":11,"msg":"x","sub_code":"isv.permission-api-package-limit"}}`, supplier.Refused},
	} {
		if r := classify(supplier.Reply{Status: c.status, Body: []byte(c.body)}); r.Kind != c.kind {
			t.Errorf("%s : %d (%s), attendu %d", c.name, r.Kind, r.Code, c.kind)
		}
	}
}

func TestVerdict(t *testing.T) {
	created := func(s string) string { return `{"aliexpress_ds_order_create_response":{"result":` + s + `}}` }
	for _, c := range []struct {
		name   string
		status int
		body   string
		out    supplier.Outcome
		number string
	}{
		{"créée", 200, created(`{"is_success":true,"order_list":{"number":[8182983217120001]}}`), supplier.Created, "8182983217120001"},
		{"deux commandes", 200, created(`{"is_success":"true","order_list":["8182983217120001","8182983217120002"]}`), supplier.Created, "8182983217120001,8182983217120002"},
		{"sans numéro", 200, created(`{"is_success":true}`), supplier.Uncertain, ""},
		{"contradictoire", 200, created(`{"is_success":false,"order_list":{"number":[8182983217120001]}}`), supplier.Uncertain, ""},
		{"refus", 200, created(`{"is_success":false,"error_code":"INVENTORY_HOLD_ERROR"}`), supplier.Rejected, ""},
		{"adresse", 200, created(`{"is_success":false,"error_code":"B_DROPSHIPPER_DELIVERY_ADDRESS_VALIDATE_FAIL"}`), supplier.Rejected, ""},
		{"code métier inconnu", 200, created(`{"is_success":false,"error_code":"CREATE_ORDER_EXCEPTION"}`), supplier.Uncertain, ""},
		{"paiement raté", 200, created(`{"is_success":false,"error_code":"ORDER_PAY_FAILED"}`), supplier.Uncertain, ""},
		{"doublon", 200, created(`{"is_success":false,"error_code":"REPEATED_ORDER_ERROR"}`), supplier.Uncertain, ""},
		{"erreur système", 200, created(`{"is_success":false,"error_code":"SYSTEM_ERROR"}`), supplier.Uncertain, ""},
		{"refus sans code", 200, created(`{"is_success":false}`), supplier.Uncertain, ""},
		{"vide", 200, `{}`, supplier.Uncertain, ""},
		{"limite", 200, `{"code":"ApiCallLimit","message":"x"}`, supplier.Rejected, ""},
		{"jeton", 200, `{"code":"IllegalAccessToken","message":"x"}`, supplier.Rejected, ""},
		{"paramètre", 200, `{"code":"MissingParameter","message":"x"}`, supplier.Rejected, ""},
		{"code inconnu", 200, `{"code":"Etrange","message":"x"}`, supplier.Uncertain, ""},
		{"ServiceUnavailable", 200, `{"code":"ServiceUnavailable","message":"x"}`, supplier.Uncertain, ""},
		{"InternalError", 200, `{"code":"InternalError","message":"x"}`, supplier.Uncertain, ""},
		{"isp.timeout", 200, `{"code":"isp.timeout","message":"x"}`, supplier.Uncertain, ""},
		{"502", 502, `{}`, supplier.Uncertain, ""},
	} {
		m := module("http://x")
		v := m.Verdict(supplier.Request{Op: OpCreate}, classify(supplier.Reply{Status: c.status, Body: []byte(c.body)}))
		if v.Outcome != c.out || strings.Join(v.Numbers, ",") != c.number {
			t.Errorf("%s : %+v", c.name, v)
		}
		if v.Outcome == supplier.Uncertain && !v.NoLookup {
			t.Errorf("%s : AliExpress n'a pas de recherche par référence", c.name)
		}
		if c.out == supplier.Created {
			if again := m.Verdict(supplier.Request{}, supplier.Reply{Body: m.Reduce([]byte(c.body))}); strings.Join(again.Numbers, ",") != c.number {
				t.Errorf("%s : le résultat gardé ne se relit pas : %+v", c.name, again)
			}
		}
	}
	m := module("http://x")
	if v := m.Verdict(supplier.Request{}, supplier.Reply{Kind: supplier.Cut}); v.Outcome != supplier.Uncertain {
		t.Error("coupure")
	}
	if v := m.Verdict(supplier.Request{}, supplier.Reply{Kind: supplier.NotSent}); v.Outcome != supplier.Rejected {
		t.Error("rien n'est parti")
	}
}

func TestOrder(t *testing.T) {
	m := module("http://x")
	for body, want := range map[string]supplier.OrderInfo{
		`{"order_status":"PLACE_ORDER_SUCCESS"}`:                                                            {Status: "PLACE_ORDER_SUCCESS"},
		`{"order_status":"WAIT_BUYER_ACCEPT_GOODS","logistics_info_list":{"dto":[{"logistics_no":"LP1"}]}}`: {Status: "WAIT_BUYER_ACCEPT_GOODS", Paid: true, Tracking: "LP1"},
		`{"order_status":"FINISH","order_paidtime_string":"2026-06-03"}`:                                    {Status: "FINISH", Paid: true, Final: true},
	} {
		got, ok := m.ReadOrder([]byte(`{"aliexpress_trade_ds_order_get_response":{"result":` + body + `}}`))
		if !ok || got.Status != want.Status || got.Paid != want.Paid || got.Final != want.Final || got.Tracking != want.Tracking {
			t.Errorf("%s : %+v", body, got)
		}
	}
	if _, ok := m.ReadOrder([]byte(`{"error_response":{"code":1}}`)); ok {
		t.Error("une erreur n'est pas une commande")
	}
	r := supplier.Request{Op: OpCreate, Params: map[string]any{orderParam: `{"out_order_id":"mpp-1","x":1}`}}
	q := m.WithReference(r, "AB-mpp-1")
	if m.Reference(r) != "mpp-1" || m.Reference(q) != "AB-mpp-1" {
		t.Error("référence")
	}
	if m.OrderNumber(supplier.Request{Op: OpOrder, Params: map[string]any{"single_order_query": map[string]any{"order_id": "12"}}}) != "12" ||
		m.OrderNumber(supplier.Request{Op: OpTracking, Params: map[string]any{"ae_order_id": "13"}}) != "13" {
		t.Error("numéro de commande")
	}
}

func TestCacheable(t *testing.T) {
	m := module("http://x")
	for body, want := range map[string]bool{
		`{"aliexpress_ds_freight_query_response":{"result":{"success":true,"delivery_options":[]}}}`: true,
		`{"aliexpress_ds_freight_query_response":{"result":{"success":false,"code":508}}}`:           false,
		`{"aliexpress_ds_freight_query_response":{"rsp_code":604}}`:                                  false,
	} {
		if m.Cacheable(supplier.Request{Op: OpFreight}, supplier.Reply{Body: []byte(body)}) != want {
			t.Error(body)
		}
	}
	for body, want := range map[string]bool{
		`{"aliexpress_ds_text_search_response":{"code":"00","data":{"products":[{"itemId":1}]}}}`: true,
		`{"aliexpress_ds_text_search_response":{"code":"15","msg":"x"}}`:                          false,
	} {
		if m.Cacheable(supplier.Request{Op: OpSearch}, supplier.Reply{Body: []byte(body)}) != want {
			t.Error(body)
		}
	}
}

// La recherche par image sert à trouver un remplaçant : elle passe après tout le reste.
func TestImageSearchAllowed(t *testing.T) {
	if s, ok := module("http://x").Lookup("aliexpress.ds.image.searchV2"); !ok || s.Class != supplier.Search || s.TTL == 0 {
		t.Errorf("%+v %v", s, ok)
	}
}

// Le client HTTP ne doit jamais renvoyer une demande de lui-même : ce serait un second achat.
func TestClientNeverResends(t *testing.T) {
	var hits atomic.Int32
	var redirect atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		io.Copy(io.Discard, r.Body)
		if redirect.Load() {
			w.Header().Set("Location", "/ailleurs")
			w.WriteHeader(307)
			return
		}
		c, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		c.Close()
	}))
	m := module(srv.URL)
	call := func(ctx context.Context) supplier.Reply {
		return m.Call(ctx, supplier.Creds{}, supplier.Request{Op: OpCreate, Params: map[string]any{"a": "b"}})
	}
	if r := call(context.Background()); r.Kind != supplier.Cut || hits.Load() != 1 {
		t.Errorf("coupure : %+v, %d demandes", r, hits.Load())
	}
	redirect.Store(true)
	hits.Store(0)
	if r := call(context.Background()); r.Kind != supplier.Unreadable || hits.Load() != 1 {
		t.Errorf("redirection : %+v, %d demandes", r, hits.Load())
	}
	srv.Close()
	if r := call(context.Background()); r.Kind != supplier.NotSent {
		t.Errorf("port fermé : %+v", r)
	}

	stop := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-stop
	}))
	defer slow.Close()
	defer close(stop)
	m = module(slow.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if r := call(ctx); r.Kind != supplier.Cut || r.Code != "delai" {
		t.Errorf("délai : %+v", r)
	}
}

func TestDecodeKeepsBigNumbers(t *testing.T) {
	v, ok := supplier.Decode([]byte(`{"n":8182983217120001999,"p":1.10}`))
	if !ok || string(supplier.Encode(v)) != `{"n":8182983217120001999,"p":1.10}` {
		t.Errorf("%s", supplier.Encode(v))
	}
	for _, bad := range []string{`{} {}`, `[]`, `null`, ``, `{"a":`} {
		if _, ok := supplier.Decode([]byte(bad)); ok {
			t.Errorf("accepté : %q", bad)
		}
	}
	if got := supplier.SafeCode("Jeanne Martin, 1 rue"); strings.ContainsAny(got, " ,") {
		t.Error(got)
	}
}
