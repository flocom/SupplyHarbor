package fake

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Buyer est un acheteur AliExpress.
type Buyer struct {
	ID, Label string
	NoRefresh bool
	until     time.Time // fin du droit de renouvellement : jamais prolongée
}

// AEOrder est une commande créée.
type AEOrder struct {
	Number, Ref, Buyer string
	Paid               bool
}

// AliExpress imite la passerelle : signature, jetons, commandes.
type AliExpress struct {
	*server
	Apps      map[string]string // App Key → App Secret
	codes     map[string]Buyer
	access    map[string]Buyer
	refresh   map[string]Buyer
	orders    []*AEOrder
	seq       int
	ExpiresIn int // durée des jetons, en secondes
	Now       func() time.Time
}

// NewAliExpress démarre une fausse passerelle.
func NewAliExpress() *AliExpress {
	a := &AliExpress{Apps: map[string]string{}, codes: map[string]Buyer{}, access: map[string]Buyer{}, refresh: map[string]Buyer{}, ExpiresIn: 86400, seq: 1000, Now: time.Now}
	a.server = newServer(a.serve)
	return a
}

// Code prépare un code d'autorisation pour un acheteur.
func (a *AliExpress) Code(b Buyer) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seq++
	c := fmt.Sprintf("3_%d_code", a.seq)
	a.codes[c] = b
	return c
}

// Orders rend les commandes créées.
func (a *AliExpress) Orders() []AEOrder {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []AEOrder
	for _, o := range a.orders {
		out = append(out, *o)
	}
	return out
}

// Pay marque toutes les commandes payées.
func (a *AliExpress) Pay() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, o := range a.orders {
		o.Paid = true
	}
}

// Expire invalide tous les jetons d'accès.
func (a *AliExpress) Expire() { a.mu.Lock(); clear(a.access); a.mu.Unlock() }

func (a *AliExpress) sign(form map[string]string, secret, prefix string) string {
	var keys []string
	for k, v := range form {
		if k != "sign" && v != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(prefix)
	for _, k := range keys {
		b.WriteString(k + form[k])
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(b.String()))
	return strings.ToUpper(hex.EncodeToString(m.Sum(nil)))
}

func (a *AliExpress) serve(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	form := map[string]string{}
	for k := range r.PostForm {
		form[k] = r.PostForm.Get(k)
	}
	system := strings.HasPrefix(r.URL.Path, "/rest")
	op, prefix := r.URL.Query().Get("method"), ""
	if system {
		op = strings.TrimPrefix(r.URL.Path, "/rest")
		prefix = op
	} else {
		form["method"] = op
	}
	body := map[string]any{}
	for k, v := range form {
		var x any
		if json.Unmarshal([]byte(v), &x) == nil {
			if m, ok := x.(map[string]any); ok {
				body[k] = m
				continue
			}
		}
		body[k] = v
	}
	mode := a.log(Call{Op: op, Token: form["access_token"], Body: body})
	fail := func(code string) {
		reply(w, 200, map[string]any{"error_response": map[string]any{"code": code, "msg": "erreur"}})
	}
	if !lost(mode) && incident(w, mode) {
		return
	}
	switch {
	case mode == Limit:
		fail("ApiCallLimit")
		return
	case mode == HTTP429:
		reply(w, 429, map[string]any{})
		return
	case mode != "" && !lost(mode):
		fail(string(mode))
		return
	}
	a.mu.Lock()
	secret, known := a.Apps[form["app_key"]]
	a.mu.Unlock()
	ts, _ := strconv.ParseInt(form["timestamp"], 10, 64)
	if !known || ts == 0 || form["sign_method"] != "sha256" || form["sign"] != a.sign(form, secret, prefix) {
		fail("IncompleteSignature")
		return
	}
	a.mu.Lock()
	out := a.handle(op, form, body)
	a.mu.Unlock()
	if incident(w, mode) {
		return
	}
	reply(w, 200, out)
}

func (a *AliExpress) handle(op string, form map[string]string, body map[string]any) any {
	fail := func(code string) any {
		return map[string]any{"error_response": map[string]any{"code": code, "msg": "erreur"}}
	}
	wrap := func(v any) any {
		return map[string]any{strings.ReplaceAll(op, ".", "_") + "_response": map[string]any{"result": v, "request_id": "r"}}
	}
	issue := func(b Buyer) any {
		a.seq++
		at, rt := fmt.Sprintf("ACCES-%s-%d", b.ID, a.seq), fmt.Sprintf("RENOUV-%s-%d", b.ID, a.seq)
		if b.until.IsZero() {
			b.until = a.Now().Add(30 * 24 * time.Hour)
		}
		a.access[at], a.refresh[rt] = b, b
		left := int(b.until.Sub(a.Now()) / time.Second)
		if b.NoRefresh {
			left = 0
		}
		return map[string]any{"access_token": at, "refresh_token": rt, "expires_in": a.ExpiresIn, "refresh_expires_in": left, "user_id": b.ID, "account": b.Label, "code": "0"}
	}
	switch op {
	case "/auth/token/create":
		b, ok := a.codes[form["code"]]
		delete(a.codes, form["code"])
		if !ok {
			return map[string]any{"code": "InvalidCode", "message": "code", "type": "ISV"}
		}
		return issue(b)
	case "/auth/token/refresh":
		b, ok := a.refresh[form["refresh_token"]]
		if !ok || !a.Now().Before(b.until) {
			return map[string]any{"code": "InvalidRefreshToken", "message": "x", "type": "ISV"}
		}
		return issue(b)
	}
	b, ok := a.access[form["access_token"]]
	if !ok {
		return fail("IllegalAccessToken")
	}
	switch op {
	case "aliexpress.ds.order.create":
		p, _ := body["param_place_order_request4_open_api_d_t_o"].(map[string]any)
		ref, _ := p["out_order_id"].(string)
		a.seq++
		o := &AEOrder{Number: fmt.Sprintf("81%010d", a.seq), Ref: ref, Buyer: b.ID}
		a.orders = append(a.orders, o)
		return wrap(map[string]any{"is_success": true, "order_list": map[string]any{"number": []any{json.Number(o.Number)}}})
	case "aliexpress.trade.ds.order.get":
		q, _ := body["single_order_query"].(map[string]any)
		for _, o := range a.orders {
			if fmt.Sprint(q["order_id"]) == o.Number && o.Buyer == b.ID {
				v := map[string]any{"order_status": "PLACE_ORDER_SUCCESS", "gmt_create": "x", "out_order_id": o.Ref}
				if o.Paid {
					v["order_status"], v["order_paidtime_string"] = "WAIT_SELLER_SEND_GOODS", time.Now().String()
				}
				return wrap(v)
			}
		}
		return fail("isv.order-not-found")
	case "aliexpress.ds.order.tracking.get":
		return wrap(map[string]any{"ret": true, "data": map[string]any{"order": body["ae_order_id"]}})
	}
	return wrap(map[string]any{"success": true, "echo": body["product_id"], "acheteur": b.ID})
}
