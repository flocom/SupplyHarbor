package app

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/flocom/supplyharbor/internal/cloudflare"
	"github.com/flocom/supplyharbor/internal/fake"
	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/web"
)

const (
	apiToken = "jeton-api-cloudflare-tres-secret-42"
	email    = "moi@exemple.fr"
	quick    = "https://petit-test-rapide.trycloudflare.com"
)

type logs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// world remplace tout ce qui est à l'extérieur : Cloudflare, son réseau, le DNS et cloudflared.
type world struct {
	t       *testing.T
	o       Options
	log     *logs
	spawned string // un nom de lancement de cloudflared par ligne

	mu     sync.Mutex
	dns    map[string]string // nom → cible CNAME
	writes []string          // écritures reçues par l'API
	routes map[string]bool   // noms servis par le faux réseau Cloudflare
	target string            // adresse du relais
	acc    *fake.Access
	apps   map[string]string // nom protégé par Access → AUD
	n      int
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, log: &logs{}, dns: map[string]string{}, routes: map[string]bool{}, acc: fake.NewAccess(), apps: map[string]string{}}
	api := httptest.NewServer(http.HandlerFunc(w.api))
	doh := httptest.NewServer(http.HandlerFunc(w.resolver))
	cert, pool := certificate(t)
	edge := httptest.NewUnstartedServer(http.HandlerFunc(w.edge))
	edge.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	edge.StartTLS()
	dir := t.TempDir()
	w.spawned = filepath.Join(dir, "lancements")
	script := filepath.Join(dir, "cloudflared")
	text := "#!/bin/sh\nif [ -n \"$TUNNEL_TOKEN\" ]; then echo \"tunnel $TUNNEL_TOKEN $*\" >> " + w.spawned +
		"\necho 'INF Registered tunnel connection connIndex=0'\nelse echo \"rapide $*\" >> " + w.spawned +
		"\n[ -f " + dir + "/muet ] || echo 'INF |  " + quick + "  |'\nfi\nexec /bin/sleep 600\n"
	if err := os.WriteFile(script, []byte(text), 0o755); err != nil {
		t.Fatal(err)
	}
	refused := "http://127.0.0.1:1" // Aucun vrai fournisseur n'est joignable.
	o := Defaults()
	o.Dir, o.Listen, o.SetupListen, o.Cloudflared, o.Out = filepath.Join(dir, "data"), "127.0.0.1:0", "127.0.0.1:0", script, w.log
	o.Cloudflare, o.DoH, o.RootCAs = api.URL, []string{doh.URL}, pool
	o.AccessKeys, o.Trace = w.acc.URL, ""
	o.AliExpress, o.CJ, o.Telegram = refused, refused, refused
	o.CloseDelay, o.VerifyFor, o.VerifyEvery, o.URLWait = 30*time.Millisecond, 400*time.Millisecond, 20*time.Millisecond, 300*time.Millisecond
	o.DrainFor = 2 * time.Second
	o.UpdateBase = "" // Aucun test ne lit GitHub.
	_, o.EdgePort, _ = net.SplitHostPort(edge.Listener.Addr().String())
	if err := os.Mkdir(o.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	w.o = o
	t.Cleanup(func() { api.Close(); doh.Close(); edge.Close(); w.acc.Close() })
	return w
}

func certificate(t *testing.T) (tls.Certificate, *x509.CertPool) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		DNSNames: []string{"*.exemple.fr", "*.autre.fr"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, pool
}

func (w *world) api(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	reply := func(v any) {
		_ = json.NewEncoder(rw).Encode(map[string]any{"success": true, "errors": []any{}, "result": v, "result_info": map[string]any{"total_pages": 1}})
	}
	if r.Header.Get("Authorization") != "Bearer "+apiToken {
		rw.WriteHeader(403)
		_, _ = io.WriteString(rw, `{"success":false,"errors":[{"code":10000}]}`)
		return
	}
	var in struct {
		Name, Content string
		Config        struct{ Ingress []struct{ Hostname string } }
		Destinations  []struct{ URI string }
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if r.Method != "GET" {
		w.writes = append(w.writes, r.Method+" "+r.URL.Path)
	}
	switch p := r.URL.Path; {
	case p == "/zones":
		reply([]any{map[string]any{"id": "z1", "name": "exemple.fr", "status": "active", "account": map[string]any{"id": "c1", "name": "Moi"}},
			map[string]any{"id": "z2", "name": "autre.fr", "status": "active", "account": map[string]any{"id": "c2", "name": "Autre"}}})
	case strings.HasSuffix(p, "/dns_records") && r.Method == "GET":
		name := r.URL.Query().Get("name.exact")
		out := []any{}
		if c := w.dns[name]; c != "" {
			out = append(out, map[string]any{"id": "d1", "name": name, "type": "CNAME", "content": c})
		}
		reply(out)
	case strings.HasSuffix(p, "/dns_records") && r.Method == "POST":
		w.dns[in.Name] = in.Content
		reply(map[string]any{"id": "d2"})
	case strings.HasSuffix(p, "/cfd_tunnel") && r.Method == "POST":
		w.n++
		reply(map[string]any{"id": fmt.Sprint("t", w.n), "token": fmt.Sprintf("jeton-tunnel-secret-%d", w.n)})
	case strings.HasSuffix(p, "/configurations"):
		for _, i := range in.Config.Ingress {
			if i.Hostname != "" {
				w.routes[i.Hostname] = true
			}
		}
		reply(map[string]any{})
	case strings.HasSuffix(p, "/access/organizations"):
		reply(map[string]any{"auth_domain": fake.Team})
	case strings.HasSuffix(p, "/access/identity_providers"):
		reply([]any{map[string]any{"id": "i1"}})
	case strings.HasSuffix(p, "/access/apps") && r.Method == "GET":
		reply([]any{})
	case strings.HasSuffix(p, "/access/apps") && r.Method == "POST":
		host := strings.TrimSuffix(in.Destinations[0].URI, "/admin")
		w.apps[host] = fmt.Sprintf("%064x", len(w.apps)+1)
		reply(map[string]any{"aud": w.apps[host]})
	default:
		w.t.Errorf("appel inattendu : %s %s", r.Method, p)
		rw.WriteHeader(404)
	}
}

func (w *world) resolver(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.routes[r.URL.Query().Get("name")] || r.URL.Query().Get("type") != "A" {
		_, _ = io.WriteString(rw, `{"Status":3}`)
		return
	}
	_, _ = io.WriteString(rw, `{"Status":0,"Answer":[{"type":5,"data":"x."},{"type":1,"data":"127.0.0.1"}]}`)
}

// edge est le réseau Cloudflare : il transmet au relais les noms qui ont une route.
func (w *world) edge(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	target, ok := w.target, w.routes[r.Host]
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		ok = w.routes[h]
		r.Host = h
	}
	aud := w.apps[r.Host]
	w.mu.Unlock()
	if !ok {
		rw.WriteHeader(530)
		return
	}
	if aud != "" && strings.HasPrefix(r.URL.Path, "/admin") {
		http.Redirect(rw, r, "https://"+fake.Team+"/cdn-cgi/access/login/"+r.Host+"?kid="+aud, http.StatusFound)
		return
	}
	req, _ := http.NewRequest(r.Method, "http://"+target+r.URL.RequestURI(), r.Body)
	req.Host, req.Header = r.Host, r.Header.Clone()
	req.Header.Set("X-Forwarded-Proto", "https")
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		rw.WriteHeader(502)
		return
	}
	defer res.Body.Close()
	rw.WriteHeader(res.StatusCode)
	_, _ = io.Copy(rw, res.Body)
}

func (w *world) launches() string {
	b, _ := os.ReadFile(w.spawned)
	return string(b)
}

type running struct {
	*App
	w    *world
	stop func()
}

func (w *world) start() *running {
	w.t.Helper()
	a, err := Start(w.o)
	if err != nil {
		w.t.Fatal(err)
	}
	w.mu.Lock()
	w.target = a.main.Addr().String()
	w.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx) }()
	var once sync.Once
	r := &running{App: a, w: w}
	r.stop = func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				w.t.Error(err)
			}
		})
	}
	w.t.Cleanup(r.stop)
	return r
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatal("jamais arrivé : " + what)
}

var codeRe = regexp.MustCompile(`[A-Z2-9]{4}-[A-Z2-9]{4}-[A-Z2-9]{4}`)

// code attend le n-ième encadré et rend le dernier code affiché.
func (w *world) code(n int) string {
	w.t.Helper()
	var all []string
	eventually(w.t, fmt.Sprintf("encadré n° %d", n), func() bool {
		all = codeRe.FindAllString(w.log.String(), -1)
		return len(all) >= n
	})
	return all[len(all)-1]
}

// browser est un navigateur : témoins gardés, redirections suivies, nom de domaine choisi.
type browser struct {
	t    *testing.T
	c    *http.Client
	addr string
	host string
	csrf string
	mail string // reconnu par Cloudflare sur /admin
	w    *world
}

// admin ouvre un navigateur dont Cloudflare a reconnu le propriétaire.
func (r *running) admin(host string) *browser {
	b := open(r.w.t, r.main.Addr().String(), host)
	b.mail, b.w = email, r.w
	return b
}

func open(t *testing.T, addr, host string) *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{t: t, addr: addr, host: host, c: &http.Client{Jar: jar, Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func (b *browser) do(method, path string, form url.Values) (int, string) {
	b.t.Helper()
	for range 5 {
		var body io.Reader
		if form != nil {
			form.Set("csrf", b.csrf)
			body = strings.NewReader(form.Encode())
		}
		req, _ := http.NewRequest(method, "http://"+b.addr+path, body)
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		req.Host = b.host
		if b.mail != "" && strings.HasPrefix(path, "/admin") {
			b.w.mu.Lock()
			aud := b.w.apps[b.host]
			b.w.mu.Unlock()
			req.Header.Set("Cf-Access-Jwt-Assertion", b.w.acc.Sign(aud, b.mail, nil))
		}
		res, err := b.c.Do(req)
		if err != nil {
			b.t.Fatal(err)
		}
		text, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if m := csrfRe.FindSubmatch(text); m != nil {
			b.csrf = string(m[1])
		}
		if res.StatusCode != http.StatusSeeOther {
			return res.StatusCode, string(text)
		}
		method, path, form = "GET", res.Header.Get("Location"), nil
	}
	b.t.Fatal("trop de redirections")
	return 0, ""
}

func (b *browser) get(path string) (int, string) { b.t.Helper(); return b.do("GET", path, nil) }
func (b *browser) post(path string, kv ...string) (int, string) {
	b.t.Helper()
	f := url.Values{}
	for i := 0; i < len(kv); i += 2 {
		f.Set(kv[i], kv[i+1])
	}
	return b.do("POST", path, f)
}

func want(t *testing.T, status int, text string, code int, parts ...string) {
	t.Helper()
	if status != code {
		t.Fatalf("HTTP %d au lieu de %d :\n%s", status, code, text)
	}
	for _, p := range parts {
		if !strings.Contains(text, p) {
			t.Fatalf("« %s » absent de :\n%s", p, text)
		}
	}
}

func (r *running) wizard() *browser {
	return open(r.w.t, r.temp.addr, strings.TrimPrefix(quick, "https://"))
}

// address va jusqu'au choix de l'adresse.
func (r *running) address(n int) *browser {
	t := r.w.t
	t.Helper()
	b := r.wizard()
	st, tx := b.post("/installation/code", "code", r.w.code(n))
	want(t, st, tx, 200, "Automatique")
	return b
}

func (r *running) installAuto(b *browser) {
	t := r.w.t
	t.Helper()
	st, tx := b.post("/installation/domaines", "jeton", apiToken)
	want(t, st, tx, 200, "exemple.fr", `value="supply"`, "Votre e-mail")
	st, tx = b.post("/installation/creer", "domaine", "z1", "sous_domaine", "supply", "email", email)
	want(t, st, tx, 200, "https://supply.exemple.fr", "Vérifier et enregistrer")
	st, tx = b.post("/installation/verifier")
	want(t, st, tx, 200, "https://supply.exemple.fr/admin", "Cloudflare")
}

// scan cherche des textes dans tous les fichiers de /data et dans les journaux.
func (w *world) scan(secrets ...string) {
	w.t.Helper()
	hay := map[string][]byte{"journaux": []byte(w.log.String())}
	_ = filepath.WalkDir(w.o.Dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			hay[p], _ = os.ReadFile(p)
		}
		return nil
	})
	for name, data := range hay {
		for _, s := range secrets {
			if bytes.Contains(data, []byte(s)) {
				w.t.Errorf("« %s » trouvé dans %s", s, name)
			}
		}
	}
}

func TestPremierDemarrage(t *testing.T) {
	w := newWorld(t)
	r := w.start()
	code := w.code(1)
	if !strings.Contains(w.log.String(), quick) {
		t.Fatal("adresse temporaire absente de l'encadré")
	}
	for _, f := range []string{store.File, "cle-secrete.txt"} {
		if st, err := os.Stat(filepath.Join(w.o.Dir, f)); err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("%s : droits %v, erreur %v", f, st, err)
		}
	}
	b := r.wizard()
	st, tx := b.get("/")
	want(t, st, tx, 200, "Code d'installation")
	if strings.Contains(tx, "csrf") || strings.Contains(tx, "/admin/comptes") {
		t.Fatal("la page du code montre autre chose que le code")
	}
	for _, p := range []string{"/admin", "/admin/connexion", "/acces", "/v1/status", "/oauth/callback", "/webhooks/cj/abcdefghij", "/healthz", web.ProofPath} {
		if st, _ := b.get(p); st != 404 {
			t.Errorf("%s répond %d sur l'accès temporaire", p, st)
		}
	}
	for _, p := range []string{"domaines", "creer", "existant", "confirmer", "proteger", "manuel", "verifier", "annuler"} {
		st, tx := b.post("/installation/"+p, "jeton", apiToken)
		want(t, st, tx, 200, "Code d'installation")
	}
	// Par SSH, l'assistant répond aussi sur l'écouteur principal ; un autre nom n'obtient rien.
	st, tx = open(t, r.main.Addr().String(), "localhost:8787").get("/")
	want(t, st, tx, 200, "Code d'installation")
	if st, _ = open(t, r.main.Addr().String(), "ailleurs.fr").get("/installation"); st != 421 {
		t.Fatalf("nom inconnu : %d", st)
	}
	st, tx = b.post("/installation/code", "code", " "+strings.ToLower(strings.ReplaceAll(code, "-", " ")))
	want(t, st, tx, 200, "Automatique")
}

func TestCodeFauxEpuiseReutilise(t *testing.T) {
	w := newWorld(t)
	r := w.start()
	first := w.code(1)
	b := r.wizard()
	for range 4 {
		st, tx := b.post("/installation/code", "code", "AAAA-AAAA-AAAA")
		want(t, st, tx, 403, "Code incorrect")
	}
	st, tx := b.post("/installation/code", "code", "AAAA-AAAA-AAAA")
	want(t, st, tx, 403, "5 essais ratés")
	second := w.code(2)
	if first == second {
		t.Fatal("le code n'a pas changé")
	}
	if st, _ := b.post("/installation/code", "code", first); st != 403 {
		t.Fatal("l'ancien code marche encore")
	}
	st, tx = b.post("/installation/code", "code", second)
	want(t, st, tx, 200, "Automatique")
	st, tx = r.wizard().post("/installation/code", "code", second)
	want(t, st, tx, 403, "déjà servi")
}

func TestInstallationAutomatique(t *testing.T) {
	w := newWorld(t)
	r := w.start()
	b := r.address(1)
	st, tx := b.post("/installation/domaines", "jeton", "un-autre-jeton-invalide")
	want(t, st, tx, 400, "Cloudflare Tunnel")
	r.installAuto(b)
	eventually(t, "fermeture de l'accès temporaire", func() bool {
		_, err := net.DialTimeout("tcp", r.temp.addr, time.Second)
		return err != nil && strings.Contains(w.log.String(), "accès temporaire fermé")
	})
	w.mu.Lock()
	cname := w.dns["supply.exemple.fr"]
	w.mu.Unlock()
	if cname != "t1.cfargotunnel.com" {
		t.Fatalf("DNS : %q", cname)
	}
	main := r.main.Addr().String()
	if st, _ := open(t, main, "supply.exemple.fr").get("/admin"); st != 403 {
		t.Fatalf("administration ouverte sans Cloudflare : %d", st)
	}
	for _, h := range []string{"ailleurs.fr", "localhost:8787", strings.TrimPrefix(quick, "https://")} {
		if st, _ := open(t, main, h).get("/admin/connexion"); st != 421 {
			t.Errorf("%s accepté : %d", h, st)
		}
	}
	if st, _ := open(t, main, "127.0.0.1:8787").get("/healthz"); st != 200 {
		t.Fatal("le contrôle de santé local est refusé")
	}
	st, tx = r.admin("supply.exemple.fr").get("/admin")
	want(t, st, tx, 200, "Accueil")

	r.stop()
	w.scan(apiToken, "jeton-tunnel-secret-1", email)
	encadres := strings.Count(w.log.String(), "INSTALLATION DE SUPPLYHARBOR")
	r = w.start() // Après l'installation : plus jamais d'accès temporaire, et le tunnel repart seul.
	eventually(t, "retour du tunnel définitif", func() bool { return r.TunnelState() == "connecté" })
	if r.temp != nil || strings.Count(w.log.String(), "INSTALLATION DE SUPPLYHARBOR") != encadres {
		t.Fatal("l'accès temporaire s'est rouvert")
	}
	if r.web.Address() != "https://supply.exemple.fr" || strings.Count(w.launches(), "tunnel jeton-tunnel-secret-1 tunnel") != 2 {
		t.Fatalf("adresse %q, lancements :\n%s", r.web.Address(), w.launches())
	}
	for _, l := range strings.Split(w.launches(), "\n") { // Le jeton n'est jamais un argument.
		if _, args, ok := strings.Cut(l, "secret-1 "); ok && strings.Contains(args, "jeton") {
			t.Fatal("jeton du tunnel dans les arguments")
		}
	}
}

func TestDNSDejaPris(t *testing.T) {
	w := newWorld(t)
	w.dns["supply.exemple.fr"] = "mon-site.exemple.net"
	r := w.start()
	b := r.address(1)
	b.post("/installation/domaines", "jeton", apiToken)
	st, tx := b.post("/installation/creer", "domaine", "z1", "sous_domaine", "supply", "email", email)
	want(t, st, tx, 409, "déjà utilisé", "exemple.fr")
	if len(w.writes) > 0 || w.dns["supply.exemple.fr"] != "mon-site.exemple.net" {
		t.Fatalf("écritures chez Cloudflare : %v", w.writes)
	}
	st, tx = b.post("/installation/creer", "domaine", "z1", "sous_domaine", "relais", "email", email) // Le jeton sert encore.
	want(t, st, tx, 200, "https://relais.exemple.fr")
	w.scan(apiToken)
}

func TestTunnelExistant(t *testing.T) {
	w := newWorld(t)
	r := w.start()
	b := r.address(1)
	main := r.main.Addr().String()
	if st, _ := open(t, main, "supply.exemple.fr").get("/"); st != 421 {
		t.Fatal("domaine détecté sans l'avoir demandé")
	}
	st, tx := b.post("/installation/existant")
	want(t, st, tx, 200, "http://127.0.0.1:8787", "http://supplyharbor:8787", "En attente")
	if _, tx := b.get("/installation/etat"); !strings.Contains(tx, "false") {
		t.Fatal(tx)
	}
	st, tx = open(t, main, "supply.exemple.fr").get("/")
	want(t, st, tx, 200, "Adresse détectée")
	if _, tx := b.get("/installation/etat"); !strings.Contains(tx, "true") {
		t.Fatal(tx)
	}
	st, tx = b.get("/installation")
	want(t, st, tx, 200, "supply.exemple.fr", "Oui, utiliser")
	if st, _ := b.post("/installation/confirmer", "domaine", "autre.exemple.fr"); st != 409 {
		t.Fatal("domaine non détecté accepté")
	}
	st, tx = b.post("/installation/confirmer", "domaine", "supply.exemple.fr")
	want(t, st, tx, 200, "À la main", "supply.exemple.fr")
	aud := strings.Repeat("ab", 32)
	st, tx = b.post("/installation/manuel", "equipe", "equipe-essai", "aud", aud)
	want(t, st, tx, 200, "Vérifier et enregistrer")
	st, tx = b.post("/installation/verifier") // Le nom n'est pas encore connu d'Internet.
	want(t, st, tx, 502, "pas encore connu")
	if r.web.Installed() {
		t.Fatal("installé sans vérification")
	}
	w.mu.Lock()
	w.routes["supply.exemple.fr"] = true
	w.mu.Unlock()
	st, tx = b.post("/installation/verifier") // /admin est ouvert à tous : refusé.
	want(t, st, tx, 502, "ne protège pas encore")
	protect := func(id string) {
		w.mu.Lock()
		w.apps["supply.exemple.fr"] = id
		w.mu.Unlock()
	}
	protect(strings.Repeat("cd", 32))
	st, tx = b.post("/installation/verifier")
	want(t, st, tx, 502, "autre application Access")
	if r.web.Installed() {
		t.Fatal("installé sans protection")
	}
	protect(aud)
	st, tx = b.post("/installation/verifier")
	want(t, st, tx, 200, "C&#39;est prêt")
	if r.TunnelState() != "externe" || strings.Contains(w.launches(), "tunnel jeton") {
		t.Fatal("un tunnel géré a été lancé")
	}
}

func TestVerificationRefuseUnAutreService(t *testing.T) {
	w := newWorld(t)
	r := w.start()
	other := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(rw, "bonjour") }))
	defer other.Close()
	w.mu.Lock()
	w.routes["supply.exemple.fr"], w.target = true, strings.TrimPrefix(other.URL, "http://")
	w.mu.Unlock()
	if err := r.Verify(context.Background(), "https://supply.exemple.fr", cloudflare.Access{Team: fake.Team, AUD: "x"}); err == nil || !strings.Contains(err.Error(), "autre service") {
		t.Fatal(err)
	}
}

func TestRedemarragePendantAssistant(t *testing.T) {
	w := newWorld(t)
	r := w.start()
	b := r.address(1)
	first := w.code(1)
	r.stop()

	r = w.start()
	code := w.code(2)
	if code == first {
		t.Fatal("même code après un redémarrage")
	}
	b = r.wizard()
	st, tx := b.post("/installation/code", "code", code)
	want(t, st, tx, 200, "Automatique")
	b.post("/installation/domaines", "jeton", apiToken)
	st, tx = b.post("/installation/creer", "domaine", "z1", "sous_domaine", "supply", "email", email)
	want(t, st, tx, 200, "Vérifier et enregistrer")
	r.stop()

	r = w.start()
	b = r.wizard()
	st, tx = b.post("/installation/code", "code", w.code(3))
	want(t, st, tx, 200, "Vérifier et enregistrer", "https://supply.exemple.fr")
	st, tx = b.post("/installation/verifier")
	want(t, st, tx, 200, "supply.exemple.fr/admin")
	if w.n != 1 {
		t.Fatalf("%d tunnels créés", w.n)
	}
	w.scan(apiToken)
}

func TestAccesTemporaireExpireEtSeRouvre(t *testing.T) {
	w := newWorld(t)
	w.o.TempLife = 700 * time.Millisecond
	r := w.start()
	w.code(1)
	addr := r.temp.addr
	eventually(t, "fermeture", func() bool {
		_, err := net.DialTimeout("tcp", addr, time.Second)
		return err != nil
	})
	if !strings.Contains(w.log.String(), "docker compose restart") {
		t.Fatal("les journaux ne disent pas comment rouvrir")
	}
	r.stop()
	w.o.TempLife = time.Hour
	r = w.start()
	w.code(2)
	st, tx := r.wizard().get("/installation")
	want(t, st, tx, 200, "Code d'installation")
}

func TestSansAdresseTemporaire(t *testing.T) {
	w := newWorld(t)
	if err := os.WriteFile(filepath.Join(filepath.Dir(w.spawned), "muet"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := w.start()
	code := w.code(1)
	if !strings.Contains(w.log.String(), sshCommand) {
		t.Fatal("commande SSH absente")
	}
	b := open(t, r.main.Addr().String(), "localhost:8787")
	st, tx := b.post("/installation/code", "code", code)
	want(t, st, tx, 200, "Automatique")
}

func TestChangementAdresse(t *testing.T) {
	w := newWorld(t)
	r := w.start()
	r.installAuto(r.address(1))
	main := r.main.Addr().String()
	b := r.admin("supply.exemple.fr")
	st, tx := b.get("/admin/reglages/adresse")
	want(t, st, tx, 200, "AliExpress", "code de liaison", "réenregistrés tout seuls")
	b.post("/admin/reglages/adresse/domaines", "jeton", apiToken)
	st, tx = b.post("/admin/reglages/adresse/creer", "domaine", "z2", "sous_domaine", "relais", "email", email) // Autre compte Cloudflare : second tunnel.
	want(t, st, tx, 200, "https://relais.autre.fr")
	if r.web.Address() != "https://supply.exemple.fr" {
		t.Fatal("adresse changée avant la vérification")
	}
	if st, _ := open(t, main, "relais.autre.fr").get("/admin/connexion"); st != 421 {
		t.Fatalf("nouvelle adresse déjà active : %d", st)
	}
	st, tx = b.post("/admin/reglages/adresse/verifier")
	want(t, st, tx, 200, "https://relais.autre.fr/admin", "code de liaison")
	if st, _ := r.admin("relais.autre.fr").get("/admin"); st != 200 {
		t.Fatalf("nouvelle adresse inactive : %d", st)
	}
	if st, _ := b.get("/admin"); st != 421 {
		t.Fatalf("ancienne adresse encore acceptée : %d", st)
	}
	r.stop()
	r = w.start()
	eventually(t, "nouveau tunnel après redémarrage", func() bool { return strings.Contains(w.launches(), "secret-2 ") && r.TunnelState() == "connecté" })
	if n := strings.Count(w.launches(), "secret-1 "); n != 1 {
		t.Fatalf("ancien tunnel relancé (%d)", n)
	}
	w.scan(apiToken, "jeton-tunnel-secret-2")
}

func (w *world) run(in string, args ...string) (int, string) {
	var out bytes.Buffer
	return Main(w.o, args, strings.NewReader(in), &out), out.String()
}

// L'application Access a disparu : la commande donne un code, qui permet d'en créer une autre.
func TestAccesDeSecours(t *testing.T) {
	w := newWorld(t)
	r := w.start()
	r.installAuto(r.address(1))
	lost := r.admin("supply.exemple.fr")
	w.mu.Lock()
	delete(w.apps, "supply.exemple.fr")
	w.apps["autre"], w.apps["encore"] = "x", "y"
	w.mu.Unlock()
	if st, _ := lost.get("/admin"); st != 403 {
		t.Fatalf("administration ouverte : %d", st)
	}
	n, out := w.run("", "nouveau-code")
	if n != 0 || !strings.Contains(out, "https://supply.exemple.fr/acces ") {
		t.Fatal(out)
	}
	code := codeRe.FindString(out)
	b := open(t, r.main.Addr().String(), "supply.exemple.fr")
	st, tx := b.post("/acces/code", "code", code)
	want(t, st, tx, 200, "Automatique")
	st, tx = b.post("/acces/proteger", "jeton", apiToken, "email", email)
	want(t, st, tx, 200, "uniquement par Cloudflare")
	st, tx = lost.get("/admin")
	want(t, st, tx, 200, "Accueil")
	w.scan(apiToken, email, code)
	if r.TunnelState() != "connecté" || strings.Count(w.launches(), "secret-1 ") != 1 {
		t.Fatal("le tunnel n'aurait pas dû bouger")
	}
}

func TestCle(t *testing.T) {
	w := newWorld(t)
	r := w.start()
	r.installAuto(r.address(1))
	r.stop()
	path := filepath.Join(w.o.Dir, "cle-secrete.txt")
	key, _ := os.ReadFile(path)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := Start(w.o); err == nil || !strings.Contains(err.Error(), "restaurer-cle") {
		t.Fatalf("démarrage sans clé : %v", err)
	}
	if exists(path) {
		t.Fatal("une clé neuve a été créée à côté d'une base existante")
	}
	wrong := strings.Repeat("ab", 32)
	if n, out := w.run(wrong, "restaurer-cle"); n != 1 || !strings.Contains(out, "Rien n'a été modifié") {
		t.Fatal(out)
	}
	_ = os.WriteFile(path, []byte(wrong), 0o600)
	if _, err := Start(w.o); err == nil || !strings.Contains(err.Error(), "n'est pas celle de cette base") {
		t.Fatalf("démarrage avec une autre clé : %v", err)
	}
	if n, out := w.run(string(key), "restaurer-cle"); n != 0 {
		t.Fatal(out)
	}
	w.start()
}

func TestRestauration(t *testing.T) {
	w := newWorld(t)
	r := w.start()
	r.installAuto(r.address(1))
	if err := r.relay.Backup(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, _ := store.Backups(filepath.Join(w.o.Dir, backupDir))
	if len(list) != 1 {
		t.Fatal(list)
	}
	if n, out := w.run("", "restaurer", list[0]); n != 1 || !strings.Contains(out, "docker compose run --rm supplyharbor restaurer "+list[0]) {
		t.Fatal(out)
	}
	key, _ := os.ReadFile(filepath.Join(w.o.Dir, "cle-secrete.txt"))
	saved, _ := os.ReadFile(filepath.Join(w.o.Dir, backupDir, list[0]))
	if !bytes.Contains(saved, bytes.TrimSpace(key)) {
		t.Fatal("la clé n'est pas dans la sauvegarde")
	}
	if store.Setting(r.db, store.BackupKey) != "" {
		t.Fatal("la clé est dans la base en service")
	}
	_ = store.SetSetting(r.db, "temoin", "après la sauvegarde")
	r.stop()
	if n, out := w.run("", "restaurer"); n != 0 || !strings.Contains(out, list[0]) {
		t.Fatal(out)
	}
	if n, out := w.run("n'importe quoi, mais assez long", "restaurer", "-"); n != 1 || !strings.Contains(out, "pas une sauvegarde") {
		t.Fatal(out)
	}
	if n, out := w.run("", "restaurer", "../"+store.File); n != 1 {
		t.Fatal(out)
	}
	if n, out := w.run("", "restaurer", list[0]); n != 0 || !strings.Contains(out, "ARRÊT D'URGENCE") {
		t.Fatal(out)
	}
	r = w.start()
	if store.Setting(r.db, "temoin") != "" || !r.relay.Stopped() || r.web.Address() != "https://supply.exemple.fr" {
		t.Fatal("restauration incomplète")
	}
	r.stop()

	// Serveur neuf, déjà démarré une fois ou non : le fichier de sauvegarde suffit.
	for _, started := range []bool{false, true} {
		w.o.Dir = t.TempDir()
		if started {
			w.start().stop()
		}
		n, out := w.run(string(saved), "restaurer", "-")
		if n != 0 || started != strings.Contains(out, beforeKey) {
			t.Fatal(out)
		}
		if now, _ := os.ReadFile(filepath.Join(w.o.Dir, "cle-secrete.txt")); !bytes.Equal(now, key) {
			t.Fatal("clé non remise en place")
		}
		if r = w.start(); !r.web.Installed() || !r.relay.Stopped() || store.Setting(r.db, store.BackupKey) != "" {
			t.Fatal("serveur neuf non restauré")
		}
		eventually(t, "tunnel lisible avec la clé restaurée", func() bool { return r.TunnelState() == "connecté" })
		r.stop()
	}

	// Une sauvegarde d'avant la 1.4.0 n'a pas sa clé : elle est demandée, puis acceptée.
	w.o.Dir = t.TempDir()
	old := filepath.Join(t.TempDir(), "ancienne.db")
	_ = os.WriteFile(old, saved, 0o600)
	db, err := store.Open(old)
	if err != nil {
		t.Fatal(err)
	}
	_ = store.SetSetting(db, store.BackupKey, "")
	db.Close()
	saved, _ = os.ReadFile(old)
	if n, out := w.run(string(saved), "restaurer", "-"); n != 1 || !strings.Contains(out, "restaurer-cle") {
		t.Fatal(out)
	}
	if n, out := w.run(string(key), "restaurer-cle"); n != 0 {
		t.Fatal(out)
	}
	if n, out := w.run(string(saved), "restaurer", "-"); n != 0 {
		t.Fatal(out)
	}
}

func TestCommandes(t *testing.T) {
	w := newWorld(t)
	if n, _ := w.run("", "nouveau-code"); n != 1 {
		t.Fatal("code créé sans base")
	}
	r := w.start()
	w.o.Service = "http://" + r.main.Addr().String()
	if n, out := w.run("", "sante"); n != 0 {
		t.Fatal(out)
	}
	if _, err := Start(w.o); err == nil {
		t.Fatal("deux relais sur le même dossier")
	}
	if n, out := w.run("", "adresse", "https://nouveau.exemple.fr"); n != 1 || !strings.Contains(out, "installation") {
		t.Fatal(out)
	}
	r.installAuto(r.address(1))
	for _, bad := range []string{"http://nouveau.exemple.fr", "https://nouveau.exemple.fr/x", "https://127.0.0.1", "nouveau"} {
		if n, _ := w.run("", "adresse", bad); n != 1 {
			t.Errorf("%s acceptée", bad)
		}
	}
	if n, out := w.run("", "adresse", "https://nouveau.exemple.fr/"); n != 0 {
		t.Fatal(out)
	}
	if st, _ := open(t, r.main.Addr().String(), "nouveau.exemple.fr").get("/acces"); st != 200 {
		t.Fatal(st)
	}
	if n, _ := w.run("", "inconnue"); n != 1 {
		t.Fatal("commande inconnue acceptée")
	}
	r.stop()
	if n, _ := w.run("", "sante"); n != 1 {
		t.Fatal("relais arrêté déclaré sain")
	}
}
