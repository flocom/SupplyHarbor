package web

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"

	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/vault"
)

const (
	cookieName = "sh_session"
	scopeCode  = "code"  // code d'installation accepté
	scopeAdmin = "admin" // administrateur connecté

	adminIdle = 12 * time.Hour
	adminMax  = 7 * 24 * time.Hour
	codeMax   = time.Hour
)

type session struct {
	token, hash, csrf, scope string
}

func secure(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

// session reconnaît la session d'une demande (nil : aucune).
func (s *Server) session(r *http.Request) *session {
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
func (s *Server) open(w http.ResponseWriter, r *http.Request, scope string) error {
	if old := s.session(r); old != nil {
		_, _ = s.DB.Exec("DELETE FROM sessions WHERE hash = ?", old.hash)
	}
	token, now := vault.Token(32), s.Now().Unix()
	if _, err := s.DB.Exec("INSERT INTO sessions(hash, csrf, scope, created_at, seen_at) VALUES(?,?,?,?,?)", vault.Hash(token), vault.Token(24), scope, now, now); err != nil {
		return err
	}
	// SameSite=Lax : le retour d'AliExpress est une simple navigation, le témoin y est envoyé.
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: token, Path: "/", HttpOnly: true, Secure: secure(r), SameSite: http.SameSiteLaxMode, MaxAge: int(adminMax / time.Second)})
	return nil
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
		x := s.session(r)
		if x == nil || x.scope != scope {
			denied(w, r)
			return
		}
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

// --- Mot de passe ---

const (
	argonMemory = 19 * 1024 // Kio
	argonTime   = 2
	minPassword = 12
)

// SetPassword enregistre le mot de passe administrateur et ferme toutes les sessions.
func (s *Server) SetPassword(pw string) error {
	if utf8.RuneCountInString(pw) < minPassword {
		return fmt.Errorf("choisissez un mot de passe d'au moins %d caractères", minPassword)
	}
	if len(pw) > 200 {
		return errors.New("mot de passe trop long : 200 caractères au plus")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	s.hashing <- struct{}{}
	key := argon2.IDKey([]byte(pw), salt, argonTime, argonMemory, 1, 32)
	<-s.hashing
	b := base64.RawStdEncoding
	if err := store.SetSetting(s.DB, KeyPassword, fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=1$%s$%s", argonMemory, argonTime, b.EncodeToString(salt), b.EncodeToString(key))); err != nil {
		return err
	}
	_, err := s.DB.Exec("DELETE FROM sessions")
	return err
}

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
