package web

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/flocom/supplyharbor/internal/cloudflare"
	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/vault"
)

const (
	cookieName = "sh_session"
	scopeCode  = "code"  // code d'installation accepté
	scopeAdmin = "admin" // administrateur connecté par l'ancien mot de passe
	scopeCloud = "cf:"   // suivi d'une empreinte : administrateur reconnu par Cloudflare

	adminIdle = 12 * time.Hour
	adminMax  = 7 * 24 * time.Hour
	codeMax   = time.Hour
)

type session struct {
	token, hash, csrf, scope string
	email                    string // donné par Cloudflare, pour cette demande seulement
}

func (x *session) admin() bool {
	return x != nil && (x.scope == scopeAdmin || strings.HasPrefix(x.scope, scopeCloud))
}

type sessionKey struct{}

func secure(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// session reconnaît la session d'une demande (nil : aucune).
func (s *Server) session(r *http.Request) *session {
	if x, ok := r.Context().Value(sessionKey{}).(*session); ok {
		return x
	}
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return nil
	}
	x := &session{token: c.Value, hash: vault.Hash(c.Value)}
	var created, seen int64
	if err := s.DB.QueryRow("SELECT csrf, scope, created_at, seen_at FROM sessions WHERE hash = ?", x.hash).Scan(&x.csrf, &x.scope, &created, &seen); err != nil {
		return nil
	}
	now := s.Now().Unix()
	life, idle := int64(adminMax/time.Second), int64(adminIdle/time.Second)
	if x.scope == scopeCode {
		life, idle = int64(codeMax/time.Second), int64(codeMax/time.Second)
	}
	if now-created > life || now-seen > idle {
		_, _ = s.DB.Exec("DELETE FROM sessions WHERE hash = ?", x.hash)
		return nil
	}
	if now-seen > 300 {
		_, _ = s.DB.Exec("UPDATE sessions SET seen_at = ? WHERE hash = ?", now, x.hash)
	}
	return x
}

// open crée une session neuve et remplace celle du navigateur.
func (s *Server) open(w http.ResponseWriter, r *http.Request, scope string) (*session, error) {
	if old := s.session(r); old != nil {
		_, _ = s.DB.Exec("DELETE FROM sessions WHERE hash = ?", old.hash)
	}
	now := s.Now().Unix()
	x := &session{token: vault.Token(32), csrf: vault.Token(24), scope: scope}
	x.hash = vault.Hash(x.token)
	if _, err := s.DB.Exec("INSERT INTO sessions(hash, csrf, scope, created_at, seen_at) VALUES(?,?,?,?,?)", x.hash, x.csrf, scope, now, now); err != nil {
		return nil, err
	}
	// SameSite=Lax : le retour d'AliExpress est une simple navigation, le témoin y est envoyé.
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: x.token, Path: "/", HttpOnly: true, Secure: secure(r), SameSite: http.SameSiteLaxMode, MaxAge: int(adminMax / time.Second)})
	return x, nil
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if x := s.session(r); x != nil {
		_, _ = s.DB.Exec("DELETE FROM sessions WHERE hash = ?", x.hash)
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/", HttpOnly: true, Secure: secure(r), SameSite: http.SameSiteLaxMode, MaxAge: -1})
}

const maxForm = 256 << 10

// sameSite refuse un formulaire envoyé par un autre site.
func sameSite(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "", "same-origin", "none":
		return true
	}
	return false
}

// protect exige une session du niveau demandé et, pour toute écriture, le jeton anti-CSRF.
func (s *Server) protect(scope string, denied, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var x *session
		if scope == scopeAdmin {
			x = s.identify(w, r)
		} else if y := s.session(r); y != nil && y.scope == scope {
			x = y
		}
		if x == nil {
			denied(w, r)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), sessionKey{}, x))
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			r.Body = http.MaxBytesReader(w, r.Body, maxForm)
			if !sameSite(r) || !equal(x.csrf, r.PostFormValue("csrf")) {
				s.message(w, r, http.StatusForbidden, "Page expirée", "Cette page a expiré. Revenez en arrière, rechargez-la et recommencez.")
				return
			}
		}
		next(w, r)
	}
}

// Access est l'application Cloudflare qui garde l'administration (faux : pas encore reliée).
func (s *Server) Access() (a cloudflare.Access, ok bool) { return readAccess(s.DB, keyAccess) }

func readAccess(q store.Q, key string) (a cloudflare.Access, ok bool) {
	raw := store.Setting(q, key)
	return a, raw != "" && json.Unmarshal([]byte(raw), &a) == nil && a.Team != "" && a.AUD != ""
}

// identify reconnaît l'administrateur. Une fois Cloudflare relié, chaque demande doit porter sa
// signature : le témoin du navigateur ne suffit plus, il ne sert qu'aux formulaires et à AliExpress.
func (s *Server) identify(w http.ResponseWriter, r *http.Request) *session {
	x := s.session(r)
	a, ok := s.Access()
	if !ok {
		if store.Setting(s.DB, keyAccess) == "" && x != nil && x.scope == scopeAdmin {
			return x
		}
		return nil
	}
	email, err := s.Gate.Check(r.Context(), a, r.Header.Get("Cf-Access-Jwt-Assertion"))
	if err != nil {
		s.Log.Warn("administration refusée", "raison", err.Error())
		return nil
	}
	scope := scopeCloud + vault.Hash(a.AUD+"|"+email)
	if x == nil || x.scope != scope {
		if x, err = s.open(w, r, scope); err != nil {
			s.Log.Error("session", "erreur", err.Error())
			return nil
		}
	}
	x.email = email
	return x
}

// --- Ancien mot de passe (relais installés avant la 1.3.0), jusqu'au passage à Cloudflare ---

// CheckPassword compare en temps constant.
func (s *Server) CheckPassword(pw string) bool {
	var m, t uint32
	parts := strings.Split(store.Setting(s.DB, KeyPassword), "$")
	if len(parts) != 6 || parts[1] != "argon2id" || len(pw) > 200 {
		return false
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=1", &m, &t); err != nil {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[4])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[5])
	if err1 != nil || err2 != nil || len(want) != 32 {
		return false
	}
	s.hashing <- struct{}{}
	got := argon2.IDKey([]byte(pw), salt, t, m, 1, 32)
	<-s.hashing
	return subtle.ConstantTimeCompare(got, want) == 1
}

// --- Tentatives ---

type limiter struct {
	mu   sync.Mutex
	seen map[string][]time.Time
}

// allow compte une tentative : au plus n par fenêtre.
func (l *limiter) allow(key string, n int, window time.Duration, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.seen) > 5000 {
		clear(l.seen)
	}
	list := l.seen[key][:0]
	for _, t := range l.seen[key] {
		if now.Sub(t) < window {
			list = append(list, t)
		}
	}
	if len(list) >= n {
		l.seen[key] = list
		return false
	}
	l.seen[key] = append(list, now)
	return true
}

func (l *limiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.seen, key)
}

// client distingue les visiteurs. Le port n'est ouvert qu'en local : cet en-tête vient du tunnel.
// Une connexion IPv6 dispose d'un bloc /64 entier : il compte pour un seul visiteur.
func client(r *http.Request) string {
	if ip := r.Header.Get("CF-Connecting-IP"); ip != "" && len(ip) < 64 {
		if a, err := netip.ParseAddr(ip); err == nil && a.Unmap().Is6() {
			if p, err := a.WithZone("").Prefix(64); err == nil {
				return p.String()
			}
		}
		return ip
	}
	return "local"
}
