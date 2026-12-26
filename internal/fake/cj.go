package fake

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"
)

// CJAccount est un compte CJ.
type CJAccount struct {
	Key, OpenID, Name string
	Balance           float64
	Suspended         bool
	HookURL           string
	token             string
}

// CJOrder est une commande CJ.
type CJOrder struct {
	ID, Ref, Account, Status string
	Sandbox                  bool
	PayType                  int
}

// CJ imite l'API CJ : jetons, points, commandes par référence, webhooks.
type CJ struct {
	*server
	accounts map[string]*CJAccount
	orders   []*CJOrder
	seq      int
	Points   int  // points restants annoncés
	NoEcho   bool // la réponse d'achat rend une autre référence
	ForceID  string
	CheckURL bool // vérifie l'adresse pendant webhook/set, comme CJ
}

// NewCJ démarre un faux CJ.
func NewCJ(list ...*CJAccount) *CJ {
	c := &CJ{accounts: map[string]*CJAccount{}, seq: 5000, Points: 40000}
	for _, a := range list {
		c.accounts[a.Key] = a
	}
	c.server = newServer(c.serve)
	return c
}

// Orders rend les commandes existantes.
func (c *CJ) Orders() []CJOrder {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []CJOrder
	for _, o := range c.orders {
		out = append(out, *o)
	}
	return out
}

// Set modifie l'état sous verrou.
func (c *CJ) Set(fn func()) { c.mu.Lock(); defer c.mu.Unlock(); fn() }

// Expire invalide les jetons donnés.
func (c *CJ) Expire() {
	c.Set(func() {
		for _, a := range c.accounts {
			a.token = ""
		}
	})
}

func (c *CJ) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	raw, _ := io.ReadAll(r.Body)
	body := map[string]any{}
	if r.Method == "GET" {
		for k := range r.URL.Query() {
			body[k] = r.URL.Query().Get(k)
		}
	} else {
		_ = json.Unmarshal(raw, &body)
	}
	op := r.Method + " " + path
	mode := c.log(Call{Op: op, Token: r.Header.Get("CJ-Access-Token"), Body: body})
	answer := func(status, code int, message string, data any) {
		c.mu.Lock()
		left := c.Points
		c.mu.Unlock()
		reply(w, status, map[string]any{"code": code, "result": code == 200, "message": message, "data": data, "requestId": "q", "pointsInfo": map[string]any{"remaining": left, "total": 50000}})
	}
	if !lost(mode) && incident(w, mode) {
		return
	}
	data := any(nil)
	switch mode {
	case "", Lost, Lost500, "1604000", "1603001":
	case Limit:
		answer(429, 1600200, "Too Many Requests", nil)
		return
	case HTTP429:
		w.WriteHeader(429)
		return
	default:
		code := 0
		fmt.Sscan(string(mode), &code)
		answer(200, code, "erreur", nil)
		return
	}

	c.mu.Lock()
	code, message := 200, "Success"
	var acc *CJAccount
	switch path {
	case "authentication/getAccessToken":
		acc = c.accounts[fmt.Sprint(body["apiKey"])]
	case "authentication/refreshAccessToken":
		for _, a := range c.accounts {
			if "R-"+a.Key == body["refreshToken"] {
				acc = a
			}
		}
	default:
		for _, a := range c.accounts {
			if a.token != "" && a.token == r.Header.Get("CJ-Access-Token") {
				acc = a
			}
		}
	}
	check := ""
	switch {
	case acc == nil && strings.HasPrefix(path, "authentication/"):
		code, message = 1601000, "User not find"
	case acc == nil:
		code, message = 1600001, "Invalid API key or access token"
	case acc.Suspended:
		code, message = 1600014, "suspended"
	case strings.HasPrefix(path, "authentication/"):
		if acc.token == "" {
			c.seq++
			acc.token = fmt.Sprintf("JETON-%s-%d", acc.Key, c.seq)
		}
		at := time.Now().Add(180 * 24 * time.Hour).Format(time.RFC3339)
		d := map[string]any{"accessToken": acc.token, "refreshToken": "R-" + acc.Key, "accessTokenExpiryDate": at, "refreshTokenExpiryDate": at}
		if path == "authentication/getAccessToken" {
			d["openId"] = json.Number(acc.OpenID)
		}
		data = d
	case path == "shopping/order/createOrderV2":
		ref := fmt.Sprint(body["orderNumber"])
		var o *CJOrder
		for _, x := range c.orders {
			if x.Ref == ref && x.Account == acc.Key {
				o = x // Le piège : l'ancienne commande, comme un succès.
			}
		}
		if o == nil {
			c.seq++
			o = &CJOrder{ID: fmt.Sprintf("SD26%08d", c.seq), Ref: ref, Account: acc.Key, Status: "CREATED"}
			o.Sandbox = fmt.Sprint(body["isSandbox"]) == "1"
			fmt.Sscan(fmt.Sprint(body["payType"]), &o.PayType)
			if o.PayType == 2 && mode == "" {
				o.Status = "UNSHIPPED"
			}
			if c.ForceID != "" {
				o.ID = c.ForceID
			}
			c.orders = append(c.orders, o)
		}
		if c.NoEcho {
			ref = "AUTRE-1"
		}
		d := map[string]any{"orderId": o.ID, "orderNumber": ref, "orderStatus": o.Status, "shippingAddress": body["shippingAddress"], "orderAmount": 4.2}
		if mode == "1604000" || mode == "1603001" {
			fmt.Sscan(string(mode), &code)
			message = "Balance is insufficient"
		}
		data = d
	case path == "shopping/order/getOrderDetail":
		code, message = 1600300, "order not found"
		for _, o := range c.orders {
			if o.Account == acc.Key && (o.ID == body["orderId"] || o.Ref == body["orderId"]) {
				code, message = 200, "Success"
				data = map[string]any{"orderId": o.ID, "orderNum": o.Ref, "orderStatus": o.Status, "shippingCustomerName": "Jeanne", "trackNumber": nil}
			}
		}
	case path == "shopping/pay/getBalance":
		data = map[string]any{"amount": acc.Balance}
	case path == "setting/get":
		data = map[string]any{"openId": json.Number(acc.OpenID), "openName": acc.Name, "setting": map[string]any{"qpsLimit": 4}}
	case path == "webhook/set":
		t, _ := body["order"].(map[string]any)
		l, _ := t["callbackUrls"].([]any)
		if len(l) != 1 {
			code, message = 1600300, "URL is empty"
			break
		}
		acc.HookURL = fmt.Sprint(l[0])
		if c.CheckURL {
			check = acc.HookURL
		}
	default:
		data = map[string]any{"chemin": path, "compte": acc.Name, "echo": body["pid"]}
	}
	c.mu.Unlock()
	if check != "" {
		res, err := http.Post(check, "application/json", strings.NewReader("{}"))
		if err != nil || res.StatusCode != 200 {
			code, message = 1607003, "Http Status must be 200"
		}
		if err == nil {
			res.Body.Close()
		}
	}
	if incident(w, mode) {
		return
	}
	answer(200, code, message, data)
}

// Hook signe un message comme CJ.
func Hook(openID string, msg map[string]any) (body []byte, sign string) {
	body, _ = json.Marshal(msg)
	m := hmac.New(sha256.New, []byte(openID))
	m.Write(body)
	return body, base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// Shop est une boutique qui reçoit les webhooks du relais et vérifie leur signature.
type Shop struct {
	*httptest.Server
	mu     sync.Mutex
	Secret string
	down   bool
	bodies []string
	bad    int
	tries  int
}

// NewShop démarre une boutique.
func NewShop() *Shop {
	s := &Shop{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.tries++
		if s.down {
			w.WriteHeader(503)
			return
		}
		h := sha256.Sum256(raw)
		m := hmac.New(sha256.New, []byte(s.Secret))
		m.Write([]byte(r.Header.Get("X-SH-Timestamp") + "\n" + r.Header.Get("X-SH-Nonce") + "\nPOST\n" + r.URL.RequestURI() + "\n" + hex.EncodeToString(h[:])))
		if r.Header.Get("X-SH-Signature") != hex.EncodeToString(m.Sum(nil)) {
			s.bad++
			w.WriteHeader(401)
			return
		}
		s.bodies = append(s.bodies, string(raw))
	}))
	return s
}

// Down coupe ou rétablit la boutique.
func (s *Shop) Down(on bool) { s.mu.Lock(); s.down = on; s.mu.Unlock() }

// SetSecret règle le secret de liaison.
func (s *Shop) SetSecret(x string) { s.mu.Lock(); s.Secret = x; s.mu.Unlock() }

// Seen rend les messages acceptés, le nombre de signatures fausses et d'essais.
func (s *Shop) Seen() (bodies []string, bad, tries int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.bodies...), s.bad, s.tries
}
