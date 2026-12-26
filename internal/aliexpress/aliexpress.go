// Package aliexpress parle à l'AliExpress Open Platform (API Dropshipping).
package aliexpress

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/flocom/supplyharbor/internal/supplier"
)

// Gateway est l'adresse d'AliExpress.
const Gateway = "https://api-sg.aliexpress.com"

// Méthodes utilisées.
const (
	OpCreate   = "aliexpress.ds.order.create"
	OpOrder    = "aliexpress.trade.ds.order.get"
	OpTracking = "aliexpress.ds.order.tracking.get"
	OpProduct  = "aliexpress.ds.product.get"
	OpFreight  = "aliexpress.ds.freight.query"
	OpSearch   = "aliexpress.ds.text.search"
	OpImage    = "aliexpress.ds.image.searchV2"
)

const orderParam = "param_place_order_request4_open_api_d_t_o"

var allowed = map[string]supplier.Spec{
	OpProduct:  {Class: supplier.Product, TTL: 30 * time.Minute, Stale: 2 * time.Hour},
	OpFreight:  {Class: supplier.Freight, TTL: 30 * time.Minute, Stale: 2 * time.Hour},
	OpSearch:   {Class: supplier.Search, TTL: 30 * time.Minute, Stale: 2 * time.Hour},
	OpImage:    {Class: supplier.Search, TTL: 30 * time.Minute, Stale: 2 * time.Hour},
	OpCreate:   {Class: supplier.Purchase},
	OpOrder:    {Class: supplier.Tracking},
	OpTracking: {Class: supplier.Tracking},
}

// reserved : paramètres communs, posés par le relais seulement.
var reserved = map[string]bool{"app_key": true, "timestamp": true, "sign_method": true, "sign": true, "access_token": true, "session": true, "method": true, "simplify": true}

// Module est le fournisseur AliExpress.
type Module struct {
	client *supplier.Client
	now    func() time.Time
}

// New crée le module. base vaut Gateway, sauf dans les tests.
func New(base string, now func() time.Time) *Module {
	return &Module{client: supplier.NewClient(base), now: now}
}

// Base est l'adresse d'AliExpress utilisée par le module.
func (m *Module) Base() string { return m.client.Base }

// ID : voir supplier.Supplier.
func (*Module) ID() string { return supplier.AliExpress }

// Lookup : voir supplier.Supplier.
func (*Module) Lookup(op string) (supplier.Spec, bool) {
	s, ok := allowed[op]
	return s, ok
}

// Reserved dit si un paramètre appartient au relais.
func Reserved(name string) bool { return reserved[strings.ToLower(name)] }

// Sign calcule la signature : paramètres triés, nom+valeur, valeurs vides ignorées,
// chemin en préfixe pour les appels système, HMAC-SHA256 en hexadécimal majuscule.
func Sign(params map[string]string, secret, apiPath string) string {
	keys := make([]string, 0, len(params))
	for k, v := range params {
		if k != "" && k != "sign" && v != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(apiPath))
	for _, k := range keys {
		m.Write([]byte(k))
		m.Write([]byte(params[k]))
	}
	return strings.ToUpper(hex.EncodeToString(m.Sum(nil)))
}

func flatten(params map[string]any) map[string]string {
	out := map[string]string{}
	for k, v := range params {
		switch x := v.(type) {
		case nil:
		case map[string]any, []any:
			out[k] = string(supplier.Encode(x))
		default:
			out[k] = supplier.Str(v)
		}
	}
	return out
}

func (m *Module) common(c supplier.Creds) map[string]string {
	return map[string]string{
		"app_key":     c.AppKey,
		"timestamp":   strconv.FormatInt(m.now().UnixMilli(), 10),
		"sign_method": "sha256",
	}
}

func (m *Module) post(ctx context.Context, address string, params map[string]string) supplier.Reply {
	form := url.Values{}
	for k, v := range params {
		form.Set(k, v)
	}
	return m.client.Do(ctx, "POST", address, map[string]string{
		"Content-Type": "application/x-www-form-urlencoded;charset=utf-8",
		"Accept":       "application/json",
	}, []byte(form.Encode()))
}

// Call : appel métier, POST /sync?method=…
func (m *Module) Call(ctx context.Context, c supplier.Creds, r supplier.Request) supplier.Reply {
	p := flatten(r.Params)
	for k, v := range m.common(c) {
		p[k] = v
	}
	p["method"] = r.Op
	p["access_token"] = c.AccessToken
	p["sign"] = Sign(p, c.AppSecret, "")
	return classify(m.post(ctx, m.client.Base+"/sync?method="+url.QueryEscape(r.Op), p))
}

// Tokens est la réponse d'un échange de jeton.
type Tokens struct {
	Access, Refresh        string
	Expires, RefreshExpire time.Time
	Refreshable            bool
	ID, Label              string
}

// Token appelle /auth/token/create (code) ou /auth/token/refresh (refresh_token).
func (m *Module) Token(ctx context.Context, c supplier.Creds, path, field, value string) (Tokens, supplier.Reply) {
	p := m.common(c)
	p[field] = value
	p["sign"] = Sign(p, c.AppSecret, path)
	r := classify(m.post(ctx, m.client.Base+"/rest"+path, p))
	if r.Kind != supplier.OK {
		return Tokens{}, r
	}
	v, _ := supplier.Decode(r.Body)
	now := m.now()
	at := func(abs, rel string) time.Time {
		if ms, err := strconv.ParseFloat(supplier.Str(v[abs]), 64); err == nil && int64(ms) > now.UnixMilli() {
			return time.UnixMilli(int64(ms))
		}
		if s, err := strconv.ParseFloat(supplier.Str(v[rel]), 64); err == nil && s > 0 {
			if s > 3e9 { // Un siècle : au-delà, la durée ne tient plus dans un time.Duration.
				s = 3e9
			}
			return now.Add(time.Duration(s) * time.Second)
		}
		return time.Time{}
	}
	t := Tokens{
		Access:        supplier.Str(v["access_token"]),
		Refresh:       supplier.Str(v["refresh_token"]),
		Expires:       at("expire_time", "expires_in"),
		RefreshExpire: at("refresh_token_valid_time", "refresh_expires_in"),
	}
	rel, _ := strconv.ParseFloat(supplier.Str(v["refresh_expires_in"]), 64)
	t.Refreshable = t.Refresh != "" && rel > 0
	for _, k := range []string{"user_id", "seller_id", "havana_id", "account_id", "account"} {
		if s := supplier.Str(v[k]); s != "" && s != "0" {
			t.ID = k + ":" + s
			break
		}
	}
	for _, k := range []string{"account", "user_nick"} {
		if s := supplier.Str(v[k]); s != "" {
			t.Label = s
			break
		}
	}
	if t.Access == "" {
		r.Kind, r.Code = supplier.Unreadable, "sans_jeton"
	}
	return t, r
}

var (
	limitCodes = regexp.MustCompile(`(?i)^(apicalllimit|appcalllimit|.*call-limited.*|.*frequen.*)$`)
	tokenCodes = regexp.MustCompile(`(?i)illegalaccesstoken|invalid-?session|session-?expired|accesstoken.*(expired|invalid)`)
	tempCodes  = regexp.MustCompile(`(?i)service-?unavailable|isp\.|internalerror|timeout|system[ _-]?error`)
	// clearCodes : la passerelle a refusé la demande elle-même, aucune commande n'a pu être créée.
	clearCodes = regexp.MustCompile(`(?i)^(invalid|illegal|missing|incomplete|unsupported|insufficient|appkey|isv\.|auth)`)
)

func classify(r supplier.Reply) supplier.Reply {
	if r.Kind != supplier.OK {
		return r
	}
	v, ok := supplier.Decode(r.Body)
	if r.Status == 429 {
		r.Kind, r.Code = supplier.Limited, "http_429"
		return r
	}
	if r.Status >= 500 {
		r.Kind, r.Code = supplier.Temporary, "http_"+strconv.Itoa(r.Status)
		return r
	}
	if !ok {
		r.Kind, r.Code = supplier.Unreadable, "http_"+strconv.Itoa(r.Status)
		return r
	}
	code, sub, failed := errorOf(v)
	if !failed {
		if r.Status >= 300 {
			r.Kind, r.Code = supplier.Unreadable, "http_"+strconv.Itoa(r.Status)
		}
		return r
	}
	r.Code = supplier.SafeCode(code)
	if sub != "" {
		r.Code = supplier.SafeCode(code + "." + sub)
	}
	switch {
	case limitCodes.MatchString(code) || limitCodes.MatchString(sub):
		r.Kind = supplier.Limited
	case tokenCodes.MatchString(code) || tokenCodes.MatchString(sub):
		r.Kind = supplier.BadToken
	case tempCodes.MatchString(code) || tempCodes.MatchString(sub):
		r.Kind = supplier.Temporary
	case clearCodes.MatchString(code) || clearCodes.MatchString(sub):
		r.Kind = supplier.Refused
	default:
		r.Kind = supplier.Refused
		r.Code = "?" + r.Code // Code inconnu : un achat reste incertain.
	}
	return r
}

func errorOf(v map[string]any) (code, sub string, failed bool) {
	if e, ok := v["error_response"].(map[string]any); ok {
		return supplier.Str(e["code"]), supplier.Str(e["sub_code"]), true
	}
	c := supplier.Str(v["code"])
	if c == "" || c == "0" {
		return "", "", false
	}
	for _, k := range []string{"message", "type", "msg"} {
		if _, ok := v[k]; ok {
			return c, "", true
		}
	}
	return "", "", false
}

// inner renvoie le contenu de « …_response ».
func inner(body []byte, op string) map[string]any {
	v, ok := supplier.Decode(body)
	if !ok {
		return nil
	}
	if in, ok := v[strings.ReplaceAll(op, ".", "_")+"_response"].(map[string]any); ok {
		v = in
	}
	return v
}

func result(body []byte, op string) map[string]any {
	in := inner(body, op)
	if in == nil {
		return nil
	}
	if r := supplier.Map(in["result"]); r != nil {
		return r
	}
	return in
}

// list accepte les deux formes d'AliExpress : [ … ] ou { "nom": [ … ] }.
func list(v any) []any {
	switch x := v.(type) {
	case []any:
		return x
	case map[string]any:
		if len(x) == 1 {
			for _, y := range x {
				if l, ok := y.([]any); ok {
					return l
				}
				return []any{y}
			}
		}
	}
	return nil
}

func truth(v any) bool { return strings.EqualFold(supplier.Str(v), "true") || supplier.Str(v) == "1" }

// Reference : voir supplier.Supplier.
func (*Module) Reference(r supplier.Request) string {
	return supplier.Str(supplier.Map(r.Params[orderParam])["out_order_id"])
}

// WithReference : voir supplier.Supplier.
func (*Module) WithReference(r supplier.Request, ref string) supplier.Request {
	o := supplier.Copy(supplier.Map(r.Params[orderParam]))
	o["out_order_id"] = ref
	r.Params = supplier.Copy(r.Params)
	r.Params[orderParam] = o
	return r
}

// MaxReference : la longueur de out_order_id n'est pas documentée ; 64 est une limite prudente.
func (*Module) MaxReference() int { return 64 }

var digits = regexp.MustCompile(`^[0-9]{6,30}$`)

// Verdict : voir supplier.Supplier.
func (*Module) Verdict(_ supplier.Request, p supplier.Reply) supplier.Verdict {
	v := supplier.Verdict{Code: strings.TrimPrefix(p.Code, "?"), NoLookup: true}
	switch p.Kind {
	case supplier.OK:
	case supplier.Refused, supplier.BadToken:
		if strings.HasPrefix(p.Code, "?") {
			v.Note = "AliExpress a répondu par une erreur inconnue du relais."
			return v
		}
		v.Outcome = supplier.Rejected
		return v
	case supplier.Limited, supplier.NotSent:
		v.Outcome = supplier.Rejected
		return v
	default:
		v.Note = "Coupure ou erreur AliExpress pendant l'achat."
		return v
	}
	res := result(p.Body, OpCreate)
	var numbers []string
	for _, n := range list(res["order_list"]) {
		if s := supplier.Str(n); digits.MatchString(s) {
			numbers = append(numbers, s)
		}
	}
	raw := supplier.Str(res["error_code"])
	code := supplier.SafeCode(raw)
	switch {
	case truth(res["is_success"]) && len(numbers) > 0:
		return supplier.Verdict{Outcome: supplier.Created, Numbers: numbers, Status: "PLACE_ORDER_SUCCESS"}
	case truth(res["is_success"]) || len(numbers) > 0:
		return supplier.Verdict{Code: code, NoLookup: true, Note: "AliExpress a donné une réponse contradictoire."}
	case code == "":
		return supplier.Verdict{NoLookup: true, Note: "AliExpress n'a donné ni numéro ni code d'erreur."}
	case strings.Contains(strings.ToUpper(raw), "REPEATED_ORDER"):
		return supplier.Verdict{Code: code, NoLookup: true, Note: "AliExpress dit que cette commande existe déjà : cherchez-la dans « Mes commandes »."}
	case tempCodes.MatchString(raw):
		return supplier.Verdict{Code: code, NoLookup: true, Note: "Erreur AliExpress pendant l'achat."}
	}
	if refusals.MatchString(raw) {
		return supplier.Verdict{Outcome: supplier.Rejected, Code: code}
	}
	return supplier.Verdict{Code: code, NoLookup: true, Note: "AliExpress a répondu par un code d'erreur que le relais ne connaît pas : vérifiez dans « Mes commandes »."}
}

// refusals : les codes connus (documentation AliExpress et Encaisse) qui veulent dire que rien n'a
// été créé. Tout autre code, dont un échec de paiement, laisse la commande incertaine.
var refusals = regexp.MustCompile(`(?i)^(b_dropshipper_)?delivery_|^(inventory_hold|price_pay_currency)_error$|^(blacklist_buyer_in_list|user_account_disabled|error_when_build_for_place_order|parm_illegl|product_not_exist|item_not_found)$|^a00[1-6]_`)

// OrderNumber : voir supplier.Supplier.
func (*Module) OrderNumber(r supplier.Request) string {
	if r.Op == OpOrder {
		return supplier.Str(supplier.Map(r.Params["single_order_query"])["order_id"])
	}
	return supplier.Str(r.Params["ae_order_id"])
}

// WithOrderNumber : voir supplier.Supplier. La demande est refaite avec les seuls champs connus :
// un numéro glissé ailleurs ne doit pas mener à la commande d'une autre boutique.
func (*Module) WithOrderNumber(r supplier.Request, number string) supplier.Request {
	if r.Op == OpOrder {
		r.Params = map[string]any{"single_order_query": map[string]any{"order_id": number}}
		return r
	}
	params := map[string]any{"ae_order_id": number}
	if l, ok := r.Params["language"]; ok {
		params["language"] = l
	}
	r.Params = params
	return r
}

// ReadOrder : voir supplier.Supplier.
func (*Module) ReadOrder(body []byte) (supplier.OrderInfo, bool) {
	res := result(body, OpOrder)
	st := supplier.SafeCode(supplier.Str(res["order_status"]))
	if st == "" {
		return supplier.OrderInfo{}, false
	}
	o := supplier.OrderInfo{Status: st}
	paidAt := supplier.Str(res["order_paidtime_string"])
	switch st {
	case "PLACE_ORDER_SUCCESS", "IN_CANCEL", "WAIT_BUYER_PAY":
		o.Paid = paidAt != ""
	default:
		o.Paid = paidAt != "" || st != "FINISH" // Une commande terminée sans date de paiement a pu être annulée.
	}
	o.Final = st == "FINISH"
	for _, l := range list(res["logistics_info_list"]) {
		if m := supplier.Map(l); m != nil {
			if n := supplier.SafeCode(strings.ReplaceAll(supplier.Str(m["logistics_no"]), " ", "")); n != "" {
				o.Tracking = n
			}
		}
	}
	return o, true
}

// Result : voir supplier.Supplier.
func (*Module) Result(numbers []string, _, _ string) []byte {
	l := make([]any, len(numbers))
	for i, n := range numbers {
		l[i] = n
	}
	return supplier.Encode(map[string]any{"aliexpress_ds_order_create_response": map[string]any{
		"result": map[string]any{"is_success": true, "order_list": map[string]any{"number": l}},
	}})
}

// Reduce : voir supplier.Supplier.
func (m *Module) Reduce(body []byte) []byte {
	v := m.Verdict(supplier.Request{}, supplier.Reply{Kind: supplier.OK, Body: body})
	if v.Outcome != supplier.Created {
		return nil
	}
	return m.Result(v.Numbers, "", "")
}

// Cacheable : une fiche vide ou un refus de livraison ne sont pas gardés.
func (*Module) Cacheable(r supplier.Request, p supplier.Reply) bool {
	in := inner(p.Body, r.Op)
	res := supplier.Map(in["result"])
	if len(res) == 0 { // La recherche par texte rend « data » à la place.
		res = supplier.Map(in["data"])
	}
	if len(res) == 0 {
		return false
	}
	if s, ok := res["success"]; ok && !truth(s) {
		return false
	}
	return true
}
