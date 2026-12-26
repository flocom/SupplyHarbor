package fake

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"
)

// Team est l'équipe du faux Cloudflare Access.
const Team = "equipe-essai.cloudflareaccess.com"

// Access imite Cloudflare Access : il publie ses clés et signe les demandes qu'il laisse passer.
type Access struct {
	*httptest.Server

	mu    sync.Mutex
	key   *rsa.PrivateKey
	kid   string
	n     int
	down  bool
	reads int
}

// NewAccess démarre le service.
func NewAccess() *Access {
	a := &Access{}
	a.Rotate()
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.reads++
		if a.down || r.URL.Path != "/cdn-cgi/access/certs" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		b := base64.RawURLEncoding
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []any{map[string]any{
			"kid": a.kid, "kty": "RSA", "alg": "RS256", "use": "sig",
			"n": b.EncodeToString(a.key.N.Bytes()), "e": b.EncodeToString(big.NewInt(int64(a.key.E)).Bytes()),
		}}})
	}))
	return a
}

// Rotate change la clé de signature.
func (a *Access) Rotate() {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.n++
	a.key, a.kid = key, fmt.Sprint("cle", a.n)
}

// Down coupe ou rétablit la lecture des clés.
func (a *Access) Down(down bool) { a.mu.Lock(); a.down = down; a.mu.Unlock() }

// Reads compte les lectures des clés.
func (a *Access) Reads() int { a.mu.Lock(); defer a.mu.Unlock(); return a.reads }

// Sign rend la preuve posée sur une demande. change modifie son contenu (nil : aucun changement).
func (a *Access) Sign(aud, email string, change func(head, body map[string]any)) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now().Unix()
	head := map[string]any{"alg": "RS256", "kid": a.kid, "typ": "JWT"}
	body := map[string]any{"aud": []string{aud}, "iss": "https://" + Team, "email": email, "type": "app", "iat": now, "nbf": now, "exp": now + 3600}
	if change != nil {
		change(head, body)
	}
	part := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	text := part(head) + "." + part(body)
	sum := sha256.Sum256([]byte(text))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.key, crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	return text + "." + base64.RawURLEncoding.EncodeToString(sig)
}
