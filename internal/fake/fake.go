// Package fake imite AliExpress, CJ, Telegram et une boutique pour les tests. Aucun test
// n'appelle les vrais services.
package fake

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"
)

// Mode est un incident à jouer sur le prochain appel d'une opération.
type Mode string

// Incidents. « Lost » : la demande est traitée, mais la réponse se perd.
const (
	Limit   Mode = "limit"
	Cut     Mode = "cut"
	Lost    Mode = "lost"
	Err500  Mode = "500"
	Lost500 Mode = "lost500"
	Garbage Mode = "garbage"
	Hold    Mode = "hold" // attend Release, puis répond normalement
	HTTP429 Mode = "429"
	// Tout autre texte est un code d'erreur rendu tel quel.
)

// Call est un appel reçu.
type Call struct {
	Op    string
	At    time.Time
	Token string
	Body  map[string]any
}

// server est la base commune.
type server struct {
	*httptest.Server
	mu      sync.Mutex
	calls   []Call
	next    map[string][]Mode
	gate    chan struct{}
	arrived chan string
}

func newServer(h func(w http.ResponseWriter, r *http.Request)) *server {
	s := &server{next: map[string][]Mode{}, gate: make(chan struct{}), arrived: make(chan string, 100)}
	s.Server = httptest.NewServer(http.HandlerFunc(h))
	return s
}

// Fail prépare des incidents pour les prochains appels d'une opération.
func (s *server) Fail(op string, modes ...Mode) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next[op] = append(s.next[op], modes...)
}

// Arrived attend qu'un appel retenu (Hold) soit arrivé.
func (s *server) Arrived() { <-s.arrived }

// Release libère les appels retenus.
func (s *server) Release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	close(s.gate)
	s.gate = make(chan struct{})
}

func (s *server) log(c Call) Mode {
	s.mu.Lock()
	c.At = time.Now()
	s.calls = append(s.calls, c)
	var m Mode
	if q := s.next[c.Op]; len(q) > 0 {
		m, s.next[c.Op] = q[0], q[1:]
	}
	gate := s.gate
	s.mu.Unlock()
	if m == Hold {
		s.arrived <- c.Op
		<-gate
		return ""
	}
	return m
}

// Calls rend les appels d'une opération (” : tous).
func (s *server) Calls(op string) []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Call
	for _, c := range s.calls {
		if op == "" || c.Op == op {
			out = append(out, c)
		}
	}
	return out
}

// N compte les appels d'une opération (” : tous).
func (s *server) N(op string) int { return len(s.Calls(op)) }

// incident joue une panne de transport ; true : la réponse est faite.
func incident(w http.ResponseWriter, m Mode) bool {
	switch m {
	case Cut, Lost:
		panic(http.ErrAbortHandler)
	case Err500, Lost500:
		w.WriteHeader(500)
		_, _ = io.WriteString(w, "<html>erreur</html>")
	case Garbage:
		_, _ = io.WriteString(w, "<html>pas du JSON")
	default:
		return false
	}
	return true
}

// lost : la demande doit être traitée avant l'incident.
func lost(m Mode) bool { return m == Lost || m == Lost500 }

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Telegram enregistre les messages reçus.
type Telegram struct {
	*httptest.Server
	mu     sync.Mutex
	paths  []string
	texts  []string
	Status int
}

// NewTelegram démarre un faux Telegram.
func NewTelegram() *Telegram {
	t := &Telegram{Status: 200}
	t.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct{ Text string }
		_ = json.NewDecoder(r.Body).Decode(&b)
		t.mu.Lock()
		t.paths = append(t.paths, r.URL.Path)
		if t.Status == 200 {
			t.texts = append(t.texts, b.Text)
		}
		st := t.Status
		t.mu.Unlock()
		w.WriteHeader(st)
	}))
	return t
}

// SetStatus change la réponse.
func (t *Telegram) SetStatus(n int) { t.mu.Lock(); t.Status = n; t.mu.Unlock() }

// Seen rend les chemins appelés et les textes acceptés.
func (t *Telegram) Seen() (paths, texts []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string(nil), t.paths...), append([]string(nil), t.texts...)
}
