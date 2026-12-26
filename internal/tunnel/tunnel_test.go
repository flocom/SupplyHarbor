package tunnel

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type buffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// script écrit un faux cloudflared ; D est son dossier de travail.
func script(t *testing.T, body string) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	bin = filepath.Join(dir, "cloudflared")
	text := "#!/bin/sh\nPATH=/usr/bin:/bin\nD='" + dir + "'\necho \"$@\" >> \"$D/args\"\nenv > \"$D/env\"\n" + body + "\n"
	if err := os.WriteFile(bin, []byte(text), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("jamais arrivé : " + what)
}

func read(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(b)
}

const alive = "trap 'exit 0' TERM\nwhile :; do sleep 0.05; done"

func TestQuickTunnelRestarts(t *testing.T) {
	bin, dir := script(t, `
n=$(wc -l < "$D/args" | tr -d ' ')
echo "INF Requesting new quick Tunnel via https://api.trycloudflare.com" >&2
echo "INF |  https://essai-$n.trycloudflare.com  | secret-de-sortie" >&2
echo "INF Registered tunnel connection connIndex=0" >&2
[ "$n" -lt 3 ] && exit 1
`+alive)
	t.Setenv("PARENT_SECRET", "ne-pas-transmettre")
	var mu sync.Mutex
	var urls []string
	logs := &buffer{}
	tn := Start(Options{Bin: bin, Target: "http://127.0.0.1:8788", MinBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond,
		Log: slog.New(slog.NewTextHandler(logs, nil)), OnURL: func(u string) { mu.Lock(); urls = append(urls, u); mu.Unlock() }})
	until(t, "troisième lancement", func() bool { return tn.URL() == "https://essai-3.trycloudflare.com" && tn.Connected() })
	mu.Lock()
	if got := strings.Join(urls, " "); got != "https://essai-1.trycloudflare.com https://essai-2.trycloudflare.com https://essai-3.trycloudflare.com" {
		t.Error(got)
	}
	mu.Unlock()
	tn.Stop()
	tn.Stop()
	if tn.Connected() || tn.URL() != "" {
		t.Error("encore connecté après l'arrêt")
	}
	if got := strings.SplitN(read(t, dir, "args"), "\n", 2)[0]; got != "tunnel --no-autoupdate --url http://127.0.0.1:8788" {
		t.Error(got)
	}
	if e := read(t, dir, "env"); strings.Contains(e, "PARENT_SECRET") || !strings.Contains(e, "HOME=/tmp") {
		t.Error("environnement :", e)
	}
	if strings.Contains(logs.String(), "secret-de-sortie") {
		t.Error("sortie de cloudflared recopiée")
	}
	if n := strings.Count(read(t, dir, "args"), "\n"); n != 3 {
		t.Error("lancements :", n)
	}
}

func TestNamedTunnelHidesToken(t *testing.T) {
	bin, dir := script(t, `echo "INF Registered tunnel connection connIndex=1 ip=1.2.3.4" >&2
`+alive)
	logs := &buffer{}
	tn := Start(Options{Bin: bin, Token: "jeton-tunnel-secret", Log: slog.New(slog.NewTextHandler(logs, nil))})
	defer tn.Stop()
	until(t, "connexion", tn.Connected)
	if got := read(t, dir, "args"); got != "tunnel --no-autoupdate run\n" {
		t.Error(got)
	}
	if !strings.Contains(read(t, dir, "env"), "TUNNEL_TOKEN=jeton-tunnel-secret") {
		t.Error("jeton non transmis")
	}
	if strings.Contains(logs.String(), "jeton-tunnel-secret") {
		t.Error("jeton journalisé")
	}
}

func TestConnectionCount(t *testing.T) {
	tn := &Tunnel{o: Options{Log: slog.New(slog.DiscardHandler), Token: "x"}, conns: map[string]bool{}}
	for _, s := range []struct {
		line string
		want bool
	}{
		{"INF Registered tunnel connection connIndex=0", true},
		{"INF Registered tunnel connection connIndex=1", true},
		{"INF Unregistered tunnel connection connIndex=0", true},
		{"INF Unregistered tunnel connection connIndex=0", true},
		{`{"level":"info","connIndex":1,"message":"Unregistered tunnel connection"}`, false},
	} {
		tn.line(s.line)
		if tn.Connected() != s.want {
			t.Errorf("%s : %v", s.line, tn.Connected())
		}
	}
}

func TestStopDuringBackoff(t *testing.T) {
	logs := &buffer{}
	tn := Start(Options{Bin: "/n/existe/pas", Token: "x", MinBackoff: time.Hour, Log: slog.New(slog.NewTextHandler(logs, nil))})
	until(t, "échec du lancement", func() bool { return strings.Contains(logs.String(), "pas pu démarrer") })
	start := time.Now()
	tn.Stop()
	if time.Since(start) > 2*time.Second {
		t.Error("arrêt trop long")
	}
}

func TestStopKillsStubborn(t *testing.T) {
	bin, dir := script(t, "trap '' TERM\necho 'Registered tunnel connection connIndex=0'\nwhile :; do sleep 0.05; done")
	tn := Start(Options{Bin: bin, Token: "x"})
	until(t, "connexion", tn.Connected)
	start := time.Now()
	tn.Stop()
	if d := time.Since(start); d < 4*time.Second || d > 9*time.Second {
		t.Error("durée d'arrêt :", d)
	}
	if n := strings.Count(read(t, dir, "args"), "\n"); n != 1 {
		t.Error("relancé après l'arrêt")
	}
}
