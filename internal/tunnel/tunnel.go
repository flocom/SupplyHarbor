// Package tunnel lance cloudflared et le relance s'il s'arrête.
package tunnel

import (
	"bytes"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	stableAfter = 60 * time.Second // au-delà, le délai de relance repart du minimum
	killAfter   = 5 * time.Second
	maxLine     = 64 << 10
)

// Options règle un tunnel : rapide avec Target, définitif avec Token.
type Options struct {
	Bin    string           // "cloudflared"
	Target string           // tunnel rapide : adresse locale à exposer
	Token  string           // tunnel définitif : transmis par TUNNEL_TOKEN, jamais en argument
	OnURL  func(url string) // tunnel rapide : à chaque nouvelle adresse
	Log    *slog.Logger     // messages courts, jamais la sortie de cloudflared

	MinBackoff, MaxBackoff time.Duration // 1 s et 30 s par défaut
}

// Tunnel est un cloudflared surveillé.
type Tunnel struct {
	o    Options
	stop chan struct{}
	done chan struct{}
	once sync.Once

	mu    sync.Mutex
	url   string
	conns map[string]bool
}

// Start lance cloudflared et rend la main aussitôt.
func Start(o Options) *Tunnel {
	if o.Bin == "" {
		o.Bin = "cloudflared"
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.MinBackoff <= 0 {
		o.MinBackoff = time.Second
	}
	if o.MaxBackoff <= 0 {
		o.MaxBackoff = 30 * time.Second
	}
	o.MaxBackoff = max(o.MaxBackoff, o.MinBackoff)
	t := &Tunnel{o: o, stop: make(chan struct{}), done: make(chan struct{}), conns: map[string]bool{}}
	go t.loop()
	return t
}

// Connected dit si au moins une connexion vers Cloudflare est ouverte.
func (t *Tunnel) Connected() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.conns) > 0
}

// URL est l'adresse du tunnel rapide ("" tant qu'elle n'est pas connue).
func (t *Tunnel) URL() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.url
}

// Stop arrête cloudflared et attend sa fin. Ne pas l'appeler depuis OnURL.
func (t *Tunnel) Stop() {
	t.once.Do(func() { close(t.stop) })
	<-t.done
}

func (t *Tunnel) kind() string {
	if t.o.Token != "" {
		return "définitif"
	}
	return "temporaire"
}

func (t *Tunnel) loop() {
	defer close(t.done)
	wait := t.o.MinBackoff
	for {
		select {
		case <-t.stop:
			return
		default:
		}
		start := time.Now()
		started := t.run()
		t.reset()
		select {
		case <-t.stop:
			return
		default:
		}
		if time.Since(start) >= stableAfter {
			wait = t.o.MinBackoff
		}
		msg := "cloudflared s'est arrêté, relance prévue"
		if !started {
			msg = "cloudflared n'a pas pu démarrer, nouvel essai prévu"
		}
		t.o.Log.Warn(msg, "tunnel", t.kind(), "dans", wait.String())
		timer := time.NewTimer(wait)
		select {
		case <-t.stop:
			timer.Stop()
			return
		case <-timer.C:
		}
		wait = min(wait*2, t.o.MaxBackoff)
	}
}

func (t *Tunnel) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.url = ""
	clear(t.conns)
}

// run fait vivre un processus jusqu'à sa fin.
func (t *Tunnel) run() (started bool) {
	args := []string{"tunnel", "--no-autoupdate"}
	env := []string{"HOME=/tmp"}
	if t.o.Token != "" {
		args = append(args, "run")
		env = append(env, "TUNNEL_TOKEN="+t.o.Token)
	} else {
		args = append(args, "--url", t.o.Target)
	}
	if f := os.Getenv("SSL_CERT_FILE"); f != "" {
		env = append(env, "SSL_CERT_FILE="+f)
	}
	cmd := exec.Command(t.o.Bin, args...)
	cmd.Env = env
	cmd.Dir = "/tmp"
	cmd.WaitDelay = 2 * time.Second
	out := &lines{fn: t.line}
	cmd.Stdout, cmd.Stderr = out, out // même écrivain : une seule goroutine de lecture
	if err := cmd.Start(); err != nil {
		return false
	}
	ended := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(ended)
	}()
	select {
	case <-ended:
		return true
	case <-t.stop:
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	timer := time.NewTimer(killAfter)
	defer timer.Stop()
	select {
	case <-ended:
	case <-timer.C:
		_ = cmd.Process.Kill()
		<-ended
	}
	return true
}

var (
	quickURL  = regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)
	connIndex = regexp.MustCompile(`connIndex"?[=:]\s*"?(\d+)`)
)

// line lit une ligne de cloudflared. Son texte n'est jamais recopié dans nos journaux.
func (t *Tunnel) line(s string) {
	index := "?"
	if m := connIndex.FindStringSubmatch(s); m != nil {
		index = m[1]
	}
	switch {
	case strings.Contains(s, "Unregistered tunnel connection"),
		strings.Contains(s, "Connection terminated"),
		strings.Contains(s, "Lost connection with the edge"):
		t.mu.Lock()
		was := len(t.conns)
		delete(t.conns, index)
		lost := was > 0 && len(t.conns) == 0
		t.mu.Unlock()
		if lost {
			t.o.Log.Warn("tunnel déconnecté de Cloudflare", "tunnel", t.kind())
		}
	case strings.Contains(s, "Registered tunnel connection"):
		t.mu.Lock()
		first := len(t.conns) == 0
		t.conns[index] = true
		t.mu.Unlock()
		if first {
			t.o.Log.Info("tunnel connecté à Cloudflare", "tunnel", t.kind())
		}
	}
	if t.o.Token != "" {
		return
	}
	for _, u := range quickURL.FindAllString(s, -1) {
		if u == "https://api.trycloudflare.com" {
			continue
		}
		t.mu.Lock()
		fresh := t.url != u
		t.url = u
		t.mu.Unlock()
		if fresh && t.o.OnURL != nil {
			t.o.OnURL(u)
		}
		return
	}
}

// lines découpe une sortie en lignes ; une ligne démesurée est coupée.
type lines struct {
	buf []byte
	fn  func(string)
}

var _ io.Writer = (*lines)(nil)

func (l *lines) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			break
		}
		l.fn(string(l.buf[:i]))
		l.buf = l.buf[i+1:]
	}
	if len(l.buf) > maxLine {
		l.fn(string(l.buf))
		l.buf = nil
	}
	return len(p), nil
}
