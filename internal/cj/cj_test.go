package cj

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/flocom/supplyharbor/internal/supplier"
)

func TestSignOfficialVector(t *testing.T) {
	body := `{"messageId":"123111","messageType":"INSERT","params":"123","type":"PRODUCT"}`
	if got := Sign([]byte(body), "123"); got != "AHxoGFMoS/4mZfJ5vFes5//Pz2QibFQhh3GlrTtnWpk=" {
		t.Fatal(got)
	}
}

func TestAllowlist(t *testing.T) {
	want := strings.Fields(`GET:product/listV2 GET:product/query GET:product/getCategory GET:product/variant/query
		GET:product/variant/queryByVid GET:product/stock/queryByVid GET:shopping/order/getOrderDetail
		GET:shopping/pay/getBalance GET:setting/get POST:product/addToMyProduct POST:logistic/freightCalculate
		POST:logistic/freightCalculateTip POST:shopping/order/createOrderV2`)
	if len(want) != len(allowed) {
		t.Fatalf("%d opérations autorisées, %d attendues", len(allowed), len(want))
	}
	m := New("http://x")
	for _, w := range want {
		if _, ok := m.Lookup(strings.Replace(w, ":", " ", 1)); !ok {
			t.Error("refusée : " + w)
		}
	}
	for _, op := range []string{"POST webhook/set", "POST authentication/logout", "GET shopping/order/createOrderV2", "POST shopping/order/createOrderV3", "POST shopping/pay/payBalanceV2", "GET product/query/", ""} {
		if _, ok := m.Lookup(op); ok {
			t.Error("autorisée : " + op)
		}
	}
}

func TestClassify(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		body   string
		kind   supplier.Kind
		code   string
	}{
		{"succès", 200, `{"code":200,"result":true,"data":{}}`, supplier.OK, ""},
		{"succès code 0", 200, `{"code":0,"data":1}`, supplier.OK, ""},
		{"succès sans code", 200, `{"data":1}`, supplier.OK, ""},
		{"result faux", 200, `{"code":200,"result":false}`, supplier.Refused, "200"},
		{"success faux", 200, `{"success":false}`, supplier.Refused, "http_200"},
		{"limite", 200, `{"code":1600200,"result":false,"message":"Too much request"}`, supplier.Limited, "1600200"},
		{"limite 429", 429, `{"code":1600200,"result":false,"message":"Too Many Requests"}`, supplier.Limited, "1600200"},
		{"429 sans JSON", 429, `<html>`, supplier.Limited, "http_429"},
		{"limite par le texte", 200, `{"code":1600300,"result":false,"message":"Too many requests"}`, supplier.Limited, "1600300"},
		{"limite malgré points à zéro", 429, `{"code":1600200,"result":false,"message":"x","pointsInfo":{"remaining":0,"total":5}}`, supplier.Limited, "1600200"},
		{"points 429", 429, `{"code":429,"result":false,"message":"Insufficient API points. Used today: 50000","pointsInfo":{"remaining":0,"total":50000}}`, supplier.NoPoints, "429"},
		{"points 16900500", 200, `{"code":16900500,"result":false}`, supplier.NoPoints, "16900500"},
		{"quota", 200, `{"code":1600201,"result":false}`, supplier.NoPoints, "1600201"},
		{"jeton", 200, `{"code":1600001,"result":false}`, supplier.BadToken, "1600001"},
		{"jeton vide", 401, `{"code":1600002,"result":false}`, supplier.BadToken, "1600002"},
		{"suspendu", 200, `{"code":1600014,"result":false}`, supplier.Suspended, "1600014"},
		{"adresse IP", 200, `{"code":1600000,"result":false,"message":"one ip limit 3 users, Your Ip is 1.2.3.4"}`, supplier.IPLimit, "1600000"},
		{"5xx", 502, `<html>`, supplier.Temporary, "http_502"},
		{"5xx avec code", 500, `{"code":1603000,"result":false}`, supplier.Temporary, "1603000"},
		{"occupé", 200, `{"code":1600000,"result":false}`, supplier.Temporary, "1600000"},
		{"délai CJ", 200, `{"code":1600301,"result":false}`, supplier.Temporary, "1600301"},
		{"délai CJ 2", 200, `{"code":1612001,"result":false}`, supplier.Temporary, "1612001"},
		{"délai CJ 3", 200, `{"code":1613002,"result":false}`, supplier.Temporary, "1613002"},
		{"illisible", 200, `pas du json`, supplier.Unreadable, "http_200"},
		{"redirection", 307, `{}`, supplier.Unreadable, "http_307"},
		{"refus", 200, `{"code":1602002,"result":false}`, supplier.Refused, "1602002"},
	} {
		r := classify(supplier.Reply{Status: c.status, Body: []byte(c.body)})
		if r.Kind != c.kind || r.Code != c.code {
			t.Errorf("%s : kind %d code %q, attendu %d %q", c.name, r.Kind, r.Code, c.kind, c.code)
		}
	}
	r := classify(supplier.Reply{Status: 200, Body: []byte(`{"code":200,"pointsInfo":{"usedToday":1250,"remaining":48750,"total":50000}}`)})
	if r.Points == nil || *r.Points != (supplier.Points{Remaining: 48750, Total: 50000}) {
		t.Errorf("points : %+v", r.Points)
	}
	if r := classify(supplier.Reply{Kind: supplier.Cut, Code: "delai"}); r.Kind != supplier.Cut || r.Code != "delai" {
		t.Error("une coupure doit rester une coupure")
	}
}

func TestVerdict(t *testing.T) {
	m := New("http://x")
	for _, c := range []struct {
		name     string
		pay      any
		status   int
		body     string
		out      supplier.Outcome
		number   string
		noLookup bool
		absent   bool
	}{
		{"créée", 3, 200, `{"code":200,"result":true,"data":{"orderId":"2108","orderStatus":""}}`, supplier.Created, "2108", false, false},
		{"numéro sans perte", 3, 200, `{"code":200,"result":true,"data":{"orderId":210823100016290555}}`, supplier.Created, "210823100016290555", false, false},
		{"payée", "2", 200, `{"code":200,"result":true,"data":{"orderId":"1"}}`, supplier.Paid, "1", false, false},
		{"sans transporteur", 2, 200, `{"code":200,"result":true,"data":{"orderId":"1","logisticsMiss":true}}`, supplier.Created, "1", false, false},
		{"sans numéro", 3, 200, `{"code":200,"result":true,"data":{}}`, supplier.Uncertain, "", false, false},
		{"1603001 avec numéro", 2, 200, `{"code":1603001,"result":false,"data":{"orderId":"9"}}`, supplier.Created, "9", false, false},
		{"1603001 sans numéro", 2, 200, `{"code":1603001,"result":false,"data":null}`, supplier.Uncertain, "", false, false},
		{"1604000", 2, 200, `{"code":1604000,"result":false,"data":{"orderId":"9","payId":"p"}}`, supplier.Created, "9", false, false},
		{"1604001 sans numéro", 2, 200, `{"code":1604001,"result":false}`, supplier.Uncertain, "", false, false},
		{"1603000 créée seule", 3, 200, `{"code":1603000,"result":false}`, supplier.Rejected, "", false, false},
		{"1603000 avec solde", 2, 200, `{"code":1603000,"result":false}`, supplier.Uncertain, "", false, true},
		{"1603000 avec numéro", 3, 200, `{"code":1603000,"result":false,"data":{"orderId":"7"}}`, supplier.Created, "7", false, false},
		{"1603003", 3, 200, `{"code":1603003,"result":false}`, supplier.Uncertain, "", true, false},
		{"paramètre", 3, 200, `{"code":1600300,"result":false}`, supplier.Rejected, "", false, false},
		{"variante", 3, 200, `{"code":1602002,"result":false}`, supplier.Rejected, "", false, false},
		{"transporteur", 3, 200, `{"code":1605001,"result":false}`, supplier.Rejected, "", false, false},
		{"referer", 3, 200, `{"code":1603005,"result":false}`, supplier.Rejected, "", false, false},
		{"format", 3, 400, `{"code":16900205,"result":false}`, supplier.Rejected, "", false, false},
		{"jeton", 3, 200, `{"code":1600001,"result":false}`, supplier.Rejected, "", false, false},
		{"suspendu", 3, 200, `{"code":1600014,"result":false}`, supplier.Rejected, "", false, false},
		{"limite", 3, 429, `{"code":1600200,"result":false}`, supplier.Rejected, "", false, false},
		{"inconnu", 3, 200, `{"code":1699999,"result":false}`, supplier.Uncertain, "", false, false},
		{"5xx", 3, 503, `{"code":1600300}`, supplier.Uncertain, "", false, false},
		{"occupé", 3, 200, `{"code":1600000,"result":false}`, supplier.Uncertain, "", false, false},
		{"illisible", 3, 200, `x`, supplier.Uncertain, "", false, false},
	} {
		req := supplier.Request{Op: OpCreate, Params: map[string]any{"payType": c.pay}}
		v := m.Verdict(req, classify(supplier.Reply{Status: c.status, Body: []byte(c.body)}))
		if v.Outcome != c.out || strings.Join(v.Numbers, ",") != c.number || v.NoLookup != c.noLookup || v.RejectIfAbsent != c.absent {
			t.Errorf("%s : %+v", c.name, v)
		}
	}
	for kind, out := range map[supplier.Kind]supplier.Outcome{supplier.Cut: supplier.Uncertain, supplier.NotSent: supplier.Rejected, supplier.NoPoints: supplier.Rejected, supplier.IPLimit: supplier.Rejected} {
		if v := m.Verdict(supplier.Request{}, supplier.Reply{Kind: kind}); v.Outcome != out {
			t.Errorf("nature %d : %d", kind, v.Outcome)
		}
	}
}

func TestOrder(t *testing.T) {
	m := New("http://x")
	o, ok := m.ReadOrder([]byte(`{"code":200,"data":{"orderId":"55","orderNum":"AB-1","platformOrderId":null,"orderStatus":"SHIPPED","trackNumber":"LP1","shippingCustomerName":"Jeanne","productList":[{"orderNumber":"AB-1"},{"orderNumber":"AB-2"}]}}`))
	if !ok || !reflect.DeepEqual(o, supplier.OrderInfo{Number: "55", Status: "SHIPPED", Tracking: "LP1", Paid: true, Echo: []string{"AB-1", "AB-2"}}) {
		t.Fatalf("%v %+v", ok, o)
	}
	if o, _ := m.ReadOrder([]byte(`{"data":{"orderId":"5","orderStatus":"CANCELLED"}}`)); o.Paid || !o.Final {
		t.Errorf("%+v", o)
	}
	if o, _ := m.ReadOrder([]byte(`{"data":{"orderId":"5","orderStatus":"CREATED","trackNumber":null}}`)); o.Paid || o.Final || o.Tracking != "" {
		t.Errorf("%+v", o)
	}
	if _, ok := m.ReadOrder([]byte(`{"code":200,"data":null}`)); ok {
		t.Error("commande absente lue comme présente")
	}

	r := supplier.Request{Op: OpOrder, Query: map[string]string{"orderId": "1", "features": "x"}}
	n := m.WithOrderNumber(r, "2")
	if m.OrderNumber(r) != "1" || m.OrderNumber(n) != "2" || n.Query["features"] != "x" {
		t.Error("WithOrderNumber doit travailler sur une copie")
	}
	p := supplier.Request{Params: map[string]any{"orderNumber": "1", "payType": 3}}
	q := m.WithReference(p, "AB-1")
	if m.Reference(p) != "1" || m.Reference(q) != "AB-1" || q.Params["payType"] != 3 {
		t.Error("WithReference doit travailler sur une copie")
	}
}

func TestReduceAndResult(t *testing.T) {
	m := New("http://x")
	body := `{"code":200,"result":true,"data":{"orderId":"5","orderAmount":4.25,"shippingAddress":"1 rue X","cjPayUrl":"u","email":"a@b.fr",
		"interceptOrderReasons":[{"code":1001,"message":"adresse 1 rue X"}],"productInfoList":[{"lineItemId":"l","quantity":2,"name":"Jeanne"}]}}`
	got := string(m.Reduce([]byte(body)))
	for _, bad := range []string{"rue X", "Jeanne", "a@b.fr", "cjPayUrl"} {
		if strings.Contains(got, bad) {
			t.Errorf("%q conservé : %s", bad, got)
		}
	}
	for _, good := range []string{`"orderId":"5"`, `"orderAmount":4.25`, `"code":1001`, `"quantity":2`} {
		if !strings.Contains(got, good) {
			t.Errorf("%q perdu : %s", good, got)
		}
	}
	if m.Reduce([]byte(`{"code":200,"data":{}}`)) != nil || m.Reduce([]byte(`x`)) != nil {
		t.Error("sans numéro, rien à garder")
	}
	if c := classify(supplier.Reply{Status: 200, Body: m.Result([]string{"5"}, "1", "CREATED")}); m.Verdict(supplier.Request{}, c).Numbers[0] != "5" {
		t.Error("Result doit se relire comme un succès")
	}
}

func TestCacheable(t *testing.T) {
	m := New("http://x")
	for body, want := range map[string]bool{`{"data":[1]}`: true, `{"data":{"a":1}}`: true, `{"data":[]}`: false, `{"data":{}}`: false, `{"data":null}`: false, `x`: false} {
		if m.Cacheable(supplier.Request{}, supplier.Reply{Body: []byte(body)}) != want {
			t.Error(body)
		}
	}
}

func TestHTTP(t *testing.T) {
	var got struct{ method, uri, token, body string }
	answer := `{"code":200,"result":true,"data":{"openId":12345678901234567890,"accessToken":"a","refreshToken":"r","accessTokenExpiryDate":"2027-04-22T22:33:41+08:00"}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.method, got.uri, got.token, got.body = r.Method, r.URL.String(), r.Header.Get("CJ-Access-Token"), string(b)
		io.WriteString(w, answer)
	}))
	defer srv.Close()
	m, ctx := New(srv.URL), context.Background()

	m.Call(ctx, supplier.Creds{AccessToken: "tok"}, supplier.Request{Op: "GET product/query", Query: map[string]string{"pid": "a b&c"}})
	if got.method != "GET" || got.uri != "/product/query?pid=a+b%26c" || got.token != "tok" || got.body != "" {
		t.Errorf("%+v", got)
	}
	m.Call(ctx, supplier.Creds{AccessToken: "tok"}, supplier.Request{Op: "POST logistic/freightCalculate", Params: map[string]any{"a": "é/<"}})
	if got.method != "POST" || got.body != `{"a":"é/<"}` {
		t.Errorf("%+v", got)
	}

	tok, r := m.Token(ctx, PathToken, "apiKey", "k")
	if r.Kind != supplier.OK || tok.OpenID != "12345678901234567890" || tok.Access != "a" || tok.Refresh != "r" {
		t.Errorf("%+v %+v", tok, r)
	}
	if tok.Expires.UTC().Format(time.RFC3339) != "2027-04-22T14:33:41Z" {
		t.Error(tok.Expires)
	}
	if d := time.Until(tok.RefreshExpires); d < 167*time.Hour || d > 169*time.Hour {
		t.Error("repli de 7 jours attendu")
	}
	if got.token != "" || got.body != `{"apiKey":"k"}` || got.uri != "/"+PathToken {
		t.Errorf("%+v", got)
	}

	answer = `{"code":200,"result":true,"data":true}`
	if r := m.SetWebhook(ctx, "tok", "https://s.fr/w"); r.Kind != supplier.OK {
		t.Error(r.Kind)
	}
	for _, want := range []string{`"order":{"callbackUrls":["https://s.fr/w"],"type":"ENABLE"}`, `"logistics":{"callbackUrls":["https://s.fr/w"],"type":"ENABLE"}`, `"stock":{"callbackUrls":["https://s.fr/w"],"type":"CANCEL"}`, `"product":{"callbackUrls":["https://s.fr/w"],"type":"CANCEL"}`} {
		if !strings.Contains(got.body, want) {
			t.Error(got.body)
		}
	}
	if _, r := m.Token(ctx, PathRefresh, "refreshToken", "x"); r.Kind != supplier.Unreadable {
		t.Error("une réponse sans jeton n'est pas un succès")
	}
}
