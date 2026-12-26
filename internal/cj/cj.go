// Package cj parle à l'API CJ Dropshipping 2.0.
package cj

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/flocom/supplyharbor/internal/supplier"
)

// Base est l'adresse de l'API.
const Base = "https://developers.cjdropshipping.com/api2.0/v1"

// Opérations utilisées par le relais lui-même.
const (
	OpCreate   = "POST shopping/order/createOrderV2"
	OpOrder    = "GET shopping/order/getOrderDetail"
	OpBalance  = "GET shopping/pay/getBalance"
	OpSettings = "GET setting/get"
)

// Chemins des jetons.
const (
	PathToken   = "authentication/getAccessToken"
	PathRefresh = "authentication/refreshAccessToken"
)

var allowed = map[string]supplier.Spec{
	"GET product/listV2":                {Class: supplier.Search, TTL: 30 * time.Minute, Stale: 2 * time.Hour},
	"GET product/query":                 {Class: supplier.Product, TTL: 30 * time.Minute, Stale: 2 * time.Hour},
	"GET product/getCategory":           {Class: supplier.Product, TTL: 24 * time.Hour, Stale: 7 * 24 * time.Hour},
	"GET product/variant/query":         {Class: supplier.Product, TTL: 30 * time.Minute, Stale: 2 * time.Hour},
	"GET product/variant/queryByVid":    {Class: supplier.Product, TTL: 30 * time.Minute, Stale: 2 * time.Hour},
	"GET product/stock/queryByVid":      {Class: supplier.Product, TTL: 5 * time.Minute}, // Jamais périmé : une boutique vendrait ce qui n'existe plus.
	OpOrder:                             {Class: supplier.Tracking},
	OpBalance:                           {Class: supplier.Product},
	OpSettings:                          {Class: supplier.Product, TTL: time.Hour},
	"POST product/addToMyProduct":       {Class: supplier.Action},
	"POST logistic/freightCalculate":    {Class: supplier.Freight, TTL: 30 * time.Minute, Stale: 2 * time.Hour},
	"POST logistic/freightCalculateTip": {Class: supplier.Freight, TTL: 30 * time.Minute, Stale: 2 * time.Hour},
	OpCreate:                            {Class: supplier.Purchase},
}

// Module est le fournisseur CJ.
type Module struct{ client *supplier.Client }

var _ supplier.Supplier = (*Module)(nil)

// New crée le module. base vaut Base, sauf dans les tests.
func New(base string) *Module { return &Module{client: supplier.NewClient(base)} }

// ID : voir supplier.Supplier.
func (*Module) ID() string { return supplier.CJ }

// Lookup : voir supplier.Supplier.
func (*Module) Lookup(op string) (supplier.Spec, bool) {
	s, ok := allowed[op]
	return s, ok
}

// Sign calcule la signature des webhooks CJ : Base64(HMAC-SHA256(corps brut, openId)).
func Sign(body []byte, openID string) string {
	m := hmac.New(sha256.New, []byte(openID))
	m.Write(body)
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

func (m *Module) send(ctx context.Context, token, verb, path string, query map[string]string, params map[string]any) supplier.Reply {
	address := m.client.Base + "/" + path
	header := map[string]string{"Accept": "application/json", "Content-Type": "application/json"}
	if token != "" {
		header["CJ-Access-Token"] = token
	}
	if verb == "GET" {
		if len(query) > 0 {
			q := url.Values{}
			for k, v := range query {
				q.Set(k, v)
			}
			address += "?" + q.Encode()
		}
		return classify(m.client.Do(ctx, "GET", address, header, nil))
	}
	if params == nil {
		params = map[string]any{}
	}
	return classify(m.client.Do(ctx, verb, address, header, supplier.Encode(params)))
}

// Call : voir supplier.Supplier.
func (m *Module) Call(ctx context.Context, c supplier.Creds, r supplier.Request) supplier.Reply {
	verb, path, _ := strings.Cut(r.Op, " ")
	return m.send(ctx, c.AccessToken, verb, path, r.Query, r.Params)
}

// Tokens est la réponse d'une demande de jeton.
type Tokens struct {
	Access, Refresh, OpenID string // OpenID : vide lors d'un renouvellement
	Expires, RefreshExpires time.Time
}

// Token appelle PathToken (champ apiKey) ou PathRefresh (champ refreshToken).
func (m *Module) Token(ctx context.Context, path, field, value string) (Tokens, supplier.Reply) {
	r := m.send(ctx, "", "POST", path, nil, map[string]any{field: value})
	if r.Kind != supplier.OK {
		return Tokens{}, r
	}
	d := data(r.Body)
	now := time.Now()
	at := func(k string, fallback time.Duration) time.Time {
		if t, err := time.Parse(time.RFC3339, supplier.Str(d[k])); err == nil {
			return t
		}
		return now.Add(fallback)
	}
	t := Tokens{
		Access:         supplier.Str(d["accessToken"]),
		Refresh:        supplier.Str(d["refreshToken"]),
		OpenID:         supplier.Str(d["openId"]),
		Expires:        at("accessTokenExpiryDate", 24*time.Hour),
		RefreshExpires: at("refreshTokenExpiryDate", 7*24*time.Hour),
	}
	if t.Access == "" {
		r.Kind, r.Code = supplier.Unreadable, "sans_jeton"
	}
	return t, r
}

// SetWebhook enregistre l'adresse du relais : commandes et logistique activées, produit et stock
// annulés. CJ refuse une liste d'adresses vide, même pour un sujet annulé.
func (m *Module) SetWebhook(ctx context.Context, token, address string) supplier.Reply {
	topic := func(kind string) map[string]any {
		return map[string]any{"type": kind, "callbackUrls": []any{address}}
	}
	return m.send(ctx, token, "POST", "webhook/set", nil, map[string]any{
		"product":   topic("CANCEL"),
		"stock":     topic("CANCEL"),
		"order":     topic("ENABLE"),
		"logistics": topic("ENABLE"),
	})
}

var idFormat = regexp.MustCompile(`^[A-Za-z0-9_\-]{1,200}$`)

// orderID lit un numéro de commande CJ (” s'il n'en a pas la forme : jamais tronqué ni corrigé).
func orderID(v any) string {
	if s := supplier.Str(v); idFormat.MatchString(s) {
		return s
	}
	return ""
}

func data(body []byte) map[string]any {
	v, _ := supplier.Decode(body)
	d, _ := v["data"].(map[string]any)
	return d
}

func number(v any) (int, bool) {
	f, err := strconv.ParseFloat(supplier.Str(v), 64)
	if err != nil || math.IsNaN(f) || math.Abs(f) > 1e12 {
		return 0, false
	}
	return int(f), true
}

func classify(r supplier.Reply) supplier.Reply {
	if r.Kind != supplier.OK {
		return r
	}
	http := "http_" + strconv.Itoa(r.Status)
	v, readable := supplier.Decode(r.Body)
	if info, ok := v["pointsInfo"].(map[string]any); ok {
		if left, ok := number(info["remaining"]); ok {
			total, _ := number(info["total"])
			r.Points = &supplier.Points{Remaining: left, Total: total}
		}
	}
	code := supplier.Str(v["code"])
	r.Code = supplier.SafeCode(code)
	if r.Code == "" {
		r.Code = http
	}
	message := strings.ToLower(supplier.Str(v["message"]))
	isFalse := func(k string) bool { b, ok := v[k].(bool); return ok && !b }
	switch {
	case r.Status >= 500:
		r.Kind = supplier.Temporary
	case r.Status == 429 && !readable:
		r.Kind = supplier.Limited
	case !readable:
		r.Kind = supplier.Unreadable
	case r.Status >= 200 && r.Status < 300 && (code == "" || code == "0" || code == "200") && !isFalse("result") && !isFalse("success"):
		r.Code = ""
	case r.Status >= 300 && r.Status < 400:
		r.Kind = supplier.Unreadable
	case strings.Contains(message, "ip limit"):
		r.Kind = supplier.IPLimit
	case code == "1600200":
		r.Kind = supplier.Limited
	case code == "16900500" || code == "1600201" || (r.Status == 429 || code == "429") && (strings.Contains(message, "points") || r.Points != nil && r.Points.Remaining <= 0):
		r.Kind = supplier.NoPoints
	case r.Status == 429 || code == "429" || strings.Contains(message, "too many requests"):
		r.Kind = supplier.Limited
	case code == "1600001" || code == "1600002":
		r.Kind = supplier.BadToken
	case code == "1600014":
		r.Kind = supplier.Suspended
	case code == "1600000" || code == "1600301" || code == "1612001" || code == "1613002":
		r.Kind = supplier.Temporary
	default:
		r.Kind = supplier.Refused
	}
	return r
}

// Reference : voir supplier.Supplier.
func (*Module) Reference(r supplier.Request) string { return supplier.Str(r.Params["orderNumber"]) }

// WithReference : voir supplier.Supplier.
func (*Module) WithReference(r supplier.Request, ref string) supplier.Request {
	r.Params = supplier.Copy(r.Params)
	r.Params["orderNumber"] = ref
	return r
}

// MaxReference : longueur de orderNumber en V2.
func (*Module) MaxReference() int { return 100 }

// clear dit si un code est un refus certain : aucune commande n'a été créée.
func clear(code string) bool {
	n, err := strconv.Atoi(code)
	if err != nil {
		return false
	}
	switch {
	case n >= 1600001 && n <= 1600014, n >= 1600100 && n <= 1600199, n == 1600201, n == 1600300,
		n == 1601000, n >= 1602000 && n <= 1602999, n == 1603005, n >= 1605000 && n <= 1605999,
		n >= 16900000 && n <= 16909999:
		return true
	}
	return false
}

// Verdict : voir supplier.Supplier.
func (*Module) Verdict(r supplier.Request, p supplier.Reply) supplier.Verdict {
	v := supplier.Verdict{Code: p.Code}
	switch p.Kind {
	case supplier.Limited, supplier.NoPoints, supplier.NotSent, supplier.BadToken, supplier.Suspended, supplier.IPLimit:
		v.Outcome = supplier.Rejected
		return v
	case supplier.OK, supplier.Refused:
	default:
		v.Note = "Coupure ou erreur CJ pendant l'achat."
		return v
	}
	d := data(p.Body)
	id := orderID(d["orderId"])
	if id != "" {
		v.Numbers = []string{id}
	}
	v.Status = supplier.SafeCode(supplier.Str(d["orderStatus"]))
	balance := supplier.Str(r.Params["payType"]) == "2"

	if p.Kind == supplier.OK {
		switch {
		case id == "":
			v.Note = "CJ a répondu sans numéro de commande."
		case !balance:
			v.Outcome = supplier.Created
		case truth(d["logisticsMiss"]):
			v.Outcome = supplier.Created
			v.Note = "Commande créée mais non payée : CJ n'a pas ce transporteur. Choisissez-en un dans CJ, puis payez."
		default:
			v.Outcome = supplier.Paid
		}
		return v
	}

	switch p.Code {
	case "1603001", "1604000", "1604001":
		v.Note = "Commande créée mais non payée : finissez le paiement dans CJ."
		switch p.Code {
		case "1604000":
			v.Note = "Commande créée mais non payée : solde CJ insuffisant. Rechargez le solde, puis payez dans CJ."
		case "1604001":
			v.Note = "Commande créée mais non payée : CJ limite le paiement par solde de ce compte. Payez dans CJ."
		}
		if id != "" {
			v.Outcome = supplier.Created
			if v.Status == "" {
				v.Status = "UNPAID"
			}
		}
	case "1603000":
		switch {
		case id != "":
			v.Outcome = supplier.Created
			v.Note = "Commande créée mais bloquée par CJ : ouvrez-la dans CJ."
		case balance:
			v.RejectIfAbsent = true
			v.Note = "CJ a bloqué la commande : le relais vérifie si elle existe."
		default:
			v.Outcome = supplier.Rejected
		}
	case "1603003":
		v.NoLookup = true
		v.Note = "Cette référence appartient chez CJ à une commande annulée, supprimée ou déjà expédiée. Vérifiez-la dans CJ ; pour recommander, il faut une nouvelle référence."
	default:
		if clear(p.Code) {
			v.Outcome = supplier.Rejected
			return v
		}
		v.Note = "CJ a répondu par une erreur inconnue du relais."
	}
	return v
}

func truth(v any) bool { s := supplier.Str(v); return strings.EqualFold(s, "true") || s == "1" }

// OrderNumber : voir supplier.Supplier.
func (*Module) OrderNumber(r supplier.Request) string { return r.Query["orderId"] }

// WithOrderNumber : voir supplier.Supplier.
func (*Module) WithOrderNumber(r supplier.Request, n string) supplier.Request {
	// Seuls les champs connus passent : aucun autre ne doit pouvoir désigner une commande.
	q := map[string]string{"orderId": n}
	if f, ok := r.Query["features"]; ok {
		q["features"] = f
	}
	r.Query = q
	return r
}

// ReadOrder : voir supplier.Supplier.
func (*Module) ReadOrder(body []byte) (supplier.OrderInfo, bool) {
	d := data(body)
	o := supplier.OrderInfo{
		Number:   orderID(d["orderId"]),
		Status:   strings.ToUpper(supplier.SafeCode(supplier.Str(d["orderStatus"]))),
		Tracking: supplier.SafeCode(strings.ReplaceAll(supplier.Str(d["trackNumber"]), " ", "")),
	}
	if o.Number == "" {
		return supplier.OrderInfo{}, false
	}
	o.Paid, o.Final = Status(o.Status)
	seen := map[string]bool{}
	echo := func(v any) {
		if s := supplier.Str(v); s != "" && !seen[s] {
			seen[s] = true
			o.Echo = append(o.Echo, s)
		}
	}
	for _, k := range []string{"orderNum", "orderNumber", "platformOrderId"} {
		echo(d[k])
	}
	lines, _ := d["productList"].([]any)
	for _, l := range lines {
		if line, ok := l.(map[string]any); ok {
			echo(line["orderNumber"])
		}
	}
	return o, true
}

// Status dit si un état CJ veut dire « payée » et si la commande est terminée.
func Status(s string) (paid, final bool) {
	switch strings.ToUpper(s) {
	case "UNSHIPPED", "PENDING", "PROCESSING", "SHIPPED":
		return true, false
	case "DELIVERED", "COMPLETED":
		return true, true
	case "CANCELLED", "CLOSED", "TRASH":
		return false, true
	}
	return false, false
}

func envelope(d map[string]any) []byte {
	return supplier.Encode(map[string]any{"code": 200, "result": true, "message": "Success", "data": d, "requestId": "", "success": true})
}

// Result : voir supplier.Supplier.
func (*Module) Result(numbers []string, reference, status string) []byte {
	id := ""
	if len(numbers) > 0 {
		id = numbers[0]
	}
	return envelope(map[string]any{"orderId": id, "orderNumber": reference, "orderStatus": status})
}

var kept = []string{
	"orderId", "orderNumber", "orderStatus", "shipmentOrderId", "payId", "logisticsMiss",
	"iossAmount", "iossTaxHandlingFee", "postageAmount", "productAmount", "productOriginalAmount",
	"productDiscountAmount", "postageDiscountAmount", "postageOriginalAmount", "totalDiscountAmount",
	"actualPayment", "orderOriginalAmount", "orderAmount",
}

func pick(from map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for _, k := range keys {
		switch v := from[k].(type) {
		case nil, map[string]any, []any:
		default:
			out[k] = v
		}
	}
	return out
}

// Reduce : voir supplier.Supplier.
func (*Module) Reduce(body []byte) []byte {
	d := data(body)
	if orderID(d["orderId"]) == "" {
		return nil
	}
	out := pick(d, kept...)
	reduce := func(name string, keys ...string) {
		in, _ := d[name].([]any)
		var l []any
		for _, x := range in {
			if m, ok := x.(map[string]any); ok {
				l = append(l, pick(m, keys...))
			}
		}
		if l != nil {
			out[name] = l
		}
	}
	reduce("interceptOrderReasons", "code")
	reduce("productInfoList", "lineItemId", "variantId", "quantity", "storeLineItemId")
	return envelope(out)
}

// Cacheable : une réponse vide n'est pas gardée.
func (*Module) Cacheable(_ supplier.Request, p supplier.Reply) bool {
	v, _ := supplier.Decode(p.Body)
	switch d := v["data"].(type) {
	case map[string]any:
		return len(d) > 0
	case []any:
		return len(d) > 0
	}
	return false
}
