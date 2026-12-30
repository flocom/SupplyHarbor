package web

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/flocom/supplyharbor/internal/aliexpress"
	"github.com/flocom/supplyharbor/internal/cj"
	"github.com/flocom/supplyharbor/internal/cloudflare"
	"github.com/flocom/supplyharbor/internal/fake"
	"github.com/flocom/supplyharbor/internal/relay"
	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/vault"
)

// adminHost ne répond qu'à ce que ces pages demandent ; le reste ferait échouer le test.
type adminHost struct{ Host }

func (adminHost) TunnelState() string { return "connecté" }
func (adminHost) Version() string     { return "essai" }
func (adminHost) UpdateNow(context.Context) (string, error) {
	return "Aucune version plus récente à installer.", nil
}

func (adminHost) AddressCancelled()               {}
func (adminHost) PublicIP(context.Context) string { return "203.0.113.7" }
func (adminHost) LocalService() string            { return "http://127.0.0.1:8787" }
func (adminHost) Verify(_ context.Context, _ string, a cloudflare.Access) error {
	if a.AUD == lateAUD {
		return errors.New("Cloudflare Access ne protège pas encore /admin")
	}
	return nil
}
func (adminHost) Zones(_ context.Context, token string) ([]cloudflare.Zone, error) {
	if token != "bon" {
		return nil, errors.New("jeton refusé")
	}
	return []cloudflare.Zone{{ID: "z", Name: "127.0.0.1", AccountID: "c"}}, nil
}

const (
	adminPassword = "un mot de passe assez long"
	me            = "moi@exemple.fr"
)

var (
	adminAUD = strings.Repeat("a1", 32)
	otherAUD = strings.Repeat("b2", 32)
	lateAUD  = strings.Repeat("c3", 32)
)

// oldPassword pose un mot de passe comme le faisaient les versions d'avant la 1.3.0.
func oldPassword(t *testing.T, s *Server) {
	t.Helper()
	salt := []byte("0123456789abcdef")
	b := base64.RawStdEncoding
	key := argon2.IDKey([]byte(adminPassword), salt, 2, 19*1024, 1, 32)
	if err := store.SetSetting(s.DB, KeyPassword, "$argon2id$v=19$m=19456,t=2,p=1$"+b.EncodeToString(salt)+"$"+b.EncodeToString(key)); err != nil {
		t.Fatal(err)
	}
}

type adminBench struct {
	t      *testing.T
	s      *Server
	logs   *bytes.Buffer
	url    string
	client *http.Client
	csrf   string
	net    http.RoundTripper
	cf     *fake.Access
	proof  string // preuve posée par Cloudflare sur chaque demande
}

// RoundTrip ajoute la preuve, comme Cloudflare Access.
func (b *adminBench) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if b.proof != "" && strings.HasPrefix(r.URL.Path, "/admin") {
		r.Header.Set("Cf-Access-Jwt-Assertion", b.proof)
	}
	return b.net.RoundTrip(r)
}

// newAdmin prépare un relais installé. Aucun fournisseur réel : les adresses ne répondent pas.
func newAdmin(t *testing.T) *adminBench {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, store.File))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	v, err := vault.Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	timing := relay.DefaultTiming()
	timing.RetryDelays, timing.LimitDelays = nil, nil
	svc, err := relay.New(relay.Options{
		DB: db, Vault: v, Log: log, AE: aliexpress.New("http://127.0.0.1:1", time.Now), CJ: cj.New("http://127.0.0.1:1"),
		Timing: timing, TelegramBase: "http://127.0.0.1:1", Address: func() string { return store.Setting(db, KeyAddress) }, BackupDir: filepath.Join(dir, "sauvegardes"),
	})
	if err != nil {
		t.Fatal(err)
	}
	cf := fake.NewAccess()
	t.Cleanup(cf.Close)
	s, err := New(&Server{Relay: svc, DB: db, Vault: v, Log: log, Host: adminHost{}, Gate: &cloudflare.Gate{Base: cf.URL}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewTLSServer(s.Handler())
	t.Cleanup(ts.Close)
	for k, val := range map[string]string{KeyAddress: ts.URL, KeyInstalled: "1", keyAccess: `{"team":"` + fake.Team + `","aud":"` + adminAUD + `"}`} {
		if err := store.SetSetting(db, k, val); err != nil {
			t.Fatal(err)
		}
	}
	jar, _ := cookiejar.New(nil)
	b := &adminBench{t: t, s: s, logs: logs, url: ts.URL, cf: cf, net: ts.Client().Transport}
	b.client = &http.Client{Jar: jar, Transport: b}
	return b
}

func (b *adminBench) read(res *http.Response, err error) (int, string) {
	b.t.Helper()
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		b.t.Fatal(err)
	}
	return res.StatusCode, string(body)
}

func (b *adminBench) get(path string) (int, string) {
	b.t.Helper()
	return b.read(b.client.Get(b.url + path))
}

// post envoie un formulaire (« champ », « valeur », …) avec le jeton anti-CSRF.
func (b *adminBench) post(path string, kv ...string) (int, string) {
	b.t.Helper()
	f := url.Values{"csrf": {b.csrf}}
	for i := 0; i+1 < len(kv); i += 2 {
		f.Set(kv[i], kv[i+1])
	}
	return b.read(b.client.PostForm(b.url+path, f))
}

var csrfField = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// enter ouvre l'administration avec une preuve de Cloudflare.
func (b *adminBench) enter(aud, email string) (int, string) {
	b.t.Helper()
	b.proof = b.cf.Sign(aud, email, nil)
	return b.open("/admin")
}

// open lit une page et retient son jeton anti-CSRF.
func (b *adminBench) open(path string) (int, string) {
	b.t.Helper()
	code, body := b.get(path)
	if m := csrfField.FindStringSubmatch(body); m != nil {
		b.csrf = m[1]
	}
	return code, body
}

func (b *adminBench) signIn(password string) (int, string) {
	b.t.Helper()
	code, body := b.post("/admin/connexion", "password", password)
	if m := csrfField.FindStringSubmatch(body); m != nil {
		b.csrf = m[1]
	}
	return code, body
}

func (b *adminBench) want(code int, body string, status int, texts ...string) {
	b.t.Helper()
	if code != status {
		b.t.Fatalf("statut %d au lieu de %d : %s", code, status, body)
	}
	for _, x := range texts {
		if !strings.Contains(body, x) {
			b.t.Fatalf("« %s » absent de : %s", x, body[max(0, strings.Index(body, "<h1>")):])
		}
	}
}

func TestAdminCloudflare(t *testing.T) {
	b := newAdmin(t)
	refused := func(what string) {
		t.Helper()
		if code, body := b.get("/admin/comptes"); code != 403 || !strings.Contains(body, "pas confirmé votre identité") || strings.Contains(body, "Ajouter") {
			t.Fatalf("%s : %d", what, code)
		}
	}
	refused("sans preuve")
	b.proof = b.cf.Sign(otherAUD, me, nil)
	refused("autre application")
	b.proof = b.cf.Sign(adminAUD, me, func(_, x map[string]any) { x["exp"] = time.Now().Unix() - 5 })
	refused("preuve expirée")

	code, body := b.enter(adminAUD, me)
	b.want(code, body, 200, "État du relais", "/cdn-cgi/access/logout")
	if strings.Contains(body, "mot de passe. <a") {
		t.Fatal("rappel de l'ancien mot de passe")
	}

	// Sans jeton, avec un faux jeton ou depuis un autre site : refusé.
	for _, token := range []string{"", "faux"} {
		code, _ = b.read(b.client.PostForm(b.url+"/admin/arret", url.Values{"csrf": {token}, "on": {"1"}}))
		if code != 403 || b.s.Relay.Stopped() {
			t.Fatalf("CSRF accepté (%d)", code)
		}
	}
	req, _ := http.NewRequest("POST", b.url+"/admin/arret", strings.NewReader(url.Values{"csrf": {b.csrf}, "on": {"1"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if code, _ = b.read(b.client.Do(req)); code != 403 || b.s.Relay.Stopped() {
		t.Fatalf("autre site accepté (%d)", code)
	}
	code, body = b.post("/admin/arret", "on", "1")
	b.want(code, body, 200, "Arrêt d'urgence en cours")

	// Le témoin du navigateur ne suffit jamais, et il ne passe pas d'une personne à l'autre.
	b.proof = ""
	refused("témoin seul")
	first := b.csrf
	b.enter(adminAUD, "autre@exemple.fr")
	if b.csrf == first {
		t.Fatal("session partagée entre deux personnes")
	}

	// L'ancien mot de passe n'ouvre rien, même s'il en reste un.
	oldPassword(t, b.s)
	b.proof = ""
	if code, _ = b.signIn(adminPassword); code != 403 {
		t.Fatalf("ancien mot de passe accepté : %d", code)
	}
	refused("après l'ancien mot de passe")
	if strings.Contains(b.logs.String(), "exemple.fr") {
		t.Fatal("e-mail dans les journaux")
	}

	// Réglage illisible : fermé, et non rouvert au mot de passe.
	if err := store.SetSetting(b.s.DB, keyAccess, "{"); err != nil {
		t.Fatal(err)
	}
	b.proof = b.cf.Sign(adminAUD, me, nil)
	refused("réglage abîmé")
}

// Un relais installé avant la 1.3.0 garde son mot de passe jusqu'au passage à Cloudflare.
func TestAdminLegacy(t *testing.T) {
	b := newAdmin(t)
	oldPassword(t, b.s)
	if err := store.SetSetting(b.s.DB, keyAccess, ""); err != nil {
		t.Fatal(err)
	}
	code, body := b.get("/admin/comptes")
	b.want(code, body, 200, "Se connecter")
	code, body = b.signIn("mauvais mot de passe")
	b.want(code, body, 401, "incorrect")
	code, body = b.signIn(adminPassword)
	b.want(code, body, 200, "État du relais", "Passez à la connexion par Cloudflare", "/admin/deconnexion")
	code, body = b.open("/admin/reglages/acces")
	b.want(code, body, 200, "Automatique", "À la main")
	code, body = b.post("/admin/reglages/acces/manuel", "equipe", "pirate.fr", "aud", adminAUD)
	b.want(code, body, 400, "Nom d&#39;équipe invalide")
	code, body = b.post("/admin/reglages/acces/proteger", "jeton", "faux", "email", me)
	b.want(code, body, 400, "Jeton refusé", me)
	code, body = b.post("/admin/reglages/acces/proteger", "jeton", "bon", "email", "rien")
	b.want(code, body, 400, "e-mail invalide")

	// La protection n'est pas encore en place : rien ne change, et on peut réessayer.
	code, body = b.post("/admin/reglages/acces/manuel", "equipe", "equipe-essai", "aud", lateAUD)
	b.want(code, body, 502, "ne protège pas encore", "Vérifier et enregistrer")
	if !b.s.CheckPassword(adminPassword) {
		t.Fatal("mot de passe effacé trop tôt")
	}
	code, body = b.get("/admin/reglages/acces/manuel") // Retour de la connexion Cloudflare, en GET.
	b.want(code, body, 200, "Vérifier et enregistrer")
	b.post("/admin/reglages/acces/annuler")

	code, body = b.post("/admin/reglages/acces/manuel", "equipe", "equipe-essai", "aud", adminAUD)
	b.want(code, body, 200, "uniquement par Cloudflare")
	if store.Setting(b.s.DB, KeyPassword) != "" || b.s.CheckPassword(adminPassword) {
		t.Fatal("ancien mot de passe gardé")
	}
	if code, _ = b.get("/admin"); code != 403 {
		t.Fatalf("ancienne session encore ouverte : %d", code)
	}
	code, body = b.enter(adminAUD, me)
	b.want(code, body, 200, "État du relais")
}

func TestRescue(t *testing.T) {
	b := newAdmin(t)
	code, body := b.get("/acces")
	b.want(code, body, 200, "docker compose exec supplyharbor supplyharbor nouveau-code", "/static/style.css")
	if code, _ = b.get("/static/style.css"); code != 200 {
		t.Fatal("style illisible sans connexion")
	}
	link := func() (int, string) {
		return b.post("/acces/manuel", "equipe", "equipe-essai", "aud", otherAUD)
	}
	linked := func() bool { a, _ := b.s.Access(); return a.AUD == otherAUD }
	if link(); linked() {
		t.Fatal("relié sans code")
	}
	install, _ := NewCode(b.s.DB, b.s.Vault, CodeInstall, time.Now(), time.Hour)
	code, body = b.post("/acces/code", "code", install)
	b.want(code, body, 403, "Aucun code valable")
	one, _ := NewCode(b.s.DB, b.s.Vault, CodeAccess, time.Now(), 15*time.Minute)
	code, body = b.post("/acces/code", "code", "AAAA-AAAA-AAAA")
	b.want(code, body, 403, "Code incorrect")
	code, body = b.post("/acces/code", "code", strings.ToLower(one))
	b.want(code, body, 200, "Automatique", "À la main")
	b.csrf = csrfField.FindStringSubmatch(body)[1]
	if code, _ = b.get("/admin"); code != 403 { // Le code n'ouvre que cette page.
		t.Fatalf("administration ouverte par le code : %d", code)
	}
	for _, p := range []string{"domaines", "creer", "existant", "confirmer"} { // Et ne change pas l'adresse.
		if code, _ = b.post("/acces/" + p); code != 404 {
			t.Errorf("%s : %d", p, code)
		}
	}
	code, body = link()
	b.want(code, body, 200, "uniquement par Cloudflare")
	if !linked() {
		t.Fatal("application non reliée")
	}
	code, body = b.post("/acces/code", "code", one)
	b.want(code, body, 403, "Aucun code valable")
	if code, _ = b.enter(adminAUD, me); code != 403 {
		t.Fatal("ancienne application encore acceptée")
	}
	code, body = b.enter(otherAUD, me)
	b.want(code, body, 200, "État du relais")
}

func TestAdminLoginLimited(t *testing.T) {
	b := newAdmin(t)
	oldPassword(t, b.s)
	if err := store.SetSetting(b.s.DB, keyAccess, ""); err != nil {
		t.Fatal(err)
	}
	for range loginTries {
		if code, _ := b.signIn("faux"); code != 401 {
			t.Fatalf("statut %d", code)
		}
	}
	code, body := b.signIn(adminPassword) // Même le bon mot de passe attend.
	b.want(code, body, 429, "Attendez 15 minutes")
	b.s.Now = func() time.Time { return time.Now().Add(16 * time.Minute) }
	code, body = b.signIn(adminPassword)
	b.want(code, body, 200, "État du relais")
}

// TestAdminPages parcourt l'administration avec des données et cherche les secrets dans le HTML.
func TestAdminPages(t *testing.T) {
	b := newAdmin(t)
	b.enter(adminAUD, me)
	const appSecret, cjKey, bot = "SECRETAPPLICATION123", "CJ123@api@SECRETCLEAPI", "123456789:SECRETROBOTsecretrobotSECRET"
	const accessToken, refreshToken = "SECRETACCES", "SECRETRENOUVELLEMENT"

	step := func(want, path string, kv ...string) string {
		t.Helper()
		code, body := b.post(path, kv...)
		b.want(code, body, 200, want)
		return body
	}
	step("Application ajoutée", "/admin/applications", "name", "Appli", "app_key", "501234", "app_secret", appSecret)
	step("App Key invalide", "/admin/applications", "name", "Appli", "app_key", "abc", "app_secret", appSecret)
	step("Application enregistrée", "/admin/applications/1", "name", "Appli 2", "app_secret", "", "rate_ms", "500")
	step("reste à le connecter", "/admin/comptes/aliexpress", "name", "Acheteur", "app", "1")
	step("Compte ajouté", "/admin/comptes/cj", "name", "CJ un", "api_key", cjKey, "level", "2")
	for _, page := range []string{"/admin/comptes", "/admin/comptes/2"} { // L'adresse à déclarer chez CJ, à côté de la case.
		if _, body := b.get(page); !strings.Contains(body, `<code id="ip-serveur">203.0.113.7</code>`) {
			t.Error(page + " : adresse IP du serveur absente")
		}
	}
	if _, body := b.get("/admin/comptes/1"); strings.Contains(body, "ip-serveur") {
		t.Error("adresse IP montrée sur un compte AliExpress")
	}
	step("déjà enregistrée", "/admin/comptes/cj", "name", "CJ bis", "api_key", cjKey, "level", "2")
	step("Compte enregistré", "/admin/comptes/2", "name", "CJ principal", "level", "4", "whitelist", "on", "balance_min", "12,50")
	a, err := b.s.Relay.Account(2)
	if err != nil || a.Level != 4 || !a.Whitelist || a.BalanceMin != 1250 || a.Name != "CJ principal" {
		t.Fatalf("compte : %+v %v", a, err)
	}
	body := step("Ouvrir AliExpress", "/admin/comptes/1/connecter")
	if !strings.Contains(body, `href="http://127.0.0.1:1/oauth/authorize?`) || !strings.Contains(body, url.QueryEscape(b.url+"/oauth/callback")) || !strings.Contains(body, `rel="noreferrer"`) {
		t.Fatal("lien d'autorisation absent :", body)
	}
	step("Arrêter les achats", "/admin/comptes/2/arret", "on", "0")
	step("Achats de ce compte arrêtés", "/admin/comptes/2/arret", "on", "1")
	step("Compte désactivé", "/admin/comptes/2/desactiver", "on", "1")
	step("Compte réactivé", "/admin/comptes/2/desactiver")
	step("Achats de ce compte repris", "/admin/comptes/2/arret")
	step("Compte remis en service", "/admin/comptes/2/reactive")
	step("Pause levée", "/admin/comptes/1/pause")
	step("Plafonds enregistrés", "/admin/comptes/2/plafonds", "count", "3", "cap_EUR", "", "cap_USD", "99,90", "new_currency", "gbp", "new_amount", "10")
	caps, err := b.s.Relay.Caps(relay.CapAccount, 2)
	if err != nil || len(caps) != 3 || caps[""] != 3 || caps["USD"] != 9990 || caps["GBP"] != 1000 {
		t.Fatalf("plafonds : %v %v", caps, err)
	}
	step("invalide", "/admin/comptes/2/plafonds", "count", "3", "cap_USD", "beaucoup")

	step("Boutique ajoutée", "/admin/boutiques", "name", "Lampes <b>", "code", "la", "address", "https://lampes.example", "ae", "1", "cj", "2")
	step("déjà pris", "/admin/boutiques", "name", "Autre", "code", "LA")
	step("encore relié", "/admin/comptes/2/supprimer")
	h, err := b.s.Relay.Shop(1)
	if err != nil || h.Purchases || h.RealMode || h.AllowBalance {
		t.Fatalf("une boutique neuve doit être sans achat : %+v %v", h, err)
	}
	step("Achats enregistrés", "/admin/boutiques/1/modes", "purchases", "on")
	if h, _ = b.s.Relay.Shop(1); !h.Purchases || h.RealMode || h.AllowBalance {
		t.Fatalf("modes : %+v", h)
	}
	step("Boutique enregistrée", "/admin/boutiques/1", "name", "Lampes <b>", "address", "https://lampes.example", "ae", "1", "cj", "2")
	step("Plafonds enregistrés", "/admin/boutiques/1/plafonds", "count", "5", "cap_EUR", "100")
	body = step("2 commande(s) importée(s)", "/admin/boutiques/1/import", "account", "2", "lines", "1042;2412250012345678900\r\n\r\n1043\t2412250012345678901\nsans numéro\n1044;2412250012345678900")
	b.want(200, body, 200, "sans numéro", "déjà attribué")

	link := regexp.MustCompile(`SH1\.[A-Za-z0-9_-]+`)
	first := link.FindString(step("affiché qu", "/admin/boutiques/1/liaison"))
	second := link.FindString(step("affiché qu", "/admin/boutiques/1/liaison"))
	if first == "" || second == "" || first == second {
		t.Fatal("code de liaison absent ou non renouvelé")
	}

	now := time.Now().Unix()
	db, v := b.s.DB, b.s.Vault
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE accounts SET access_token=?, refresh_token=?, access_expires=?, refresh_expires=?, refreshable=1, ext_id='user_id:1', ext_label='Acheteur-FR' WHERE id=1",
		v.Seal("access:1", accessToken), v.Seal("refresh:1", refreshToken), now+3600, now+2*24*3600)
	exec("UPDATE accounts SET points_remaining=10, points_total=50000, points_at=?, balance=1234, balance_at=?, webhook_token='SECRETJETONWEBHOOK', webhook_url='https://x.example/webhooks/cj/SECRETJETONWEBHOOK', webhook_at=?, open_id=? WHERE id=2", now, now, now, v.Seal("open:2", "SECRETOPENID"))
	exec("INSERT INTO pauses(scope, until_at, n) VALUES('ae:1', ?, 1)", now+900)
	exec("INSERT INTO calls(day, account_id, shop_id, op, n, errors, limited) VALUES(?, 1, 1, 'x', 7, 2, 1), (?, 1, 0, 'x', 1, 0, 0)", b.s.Relay.Day(), b.s.Relay.Day())
	exec("INSERT INTO errors(at, account_id, shop_id, op, code) VALUES(?, 1, 1, 'aliexpress.ds.product.get', 'limite:ApiCallLimit')", now)
	for i, st := range []string{relay.Uncertain, relay.Uncertain, relay.Refused, relay.Paid, relay.Sent, relay.Prepared} {
		exec("INSERT INTO orders(shop_id, supplier, reference, sent_reference, account_id, state, attempts, amount, currency, pay_type, sandbox, created_at, updated_at) VALUES(1,'cj',?,?,2,?,1,1999,'EUR',3,1,?,?)",
			"R"+strconv.Itoa(i), "LA-R"+strconv.Itoa(i), st, now, now)
	}
	for i, st := range []string{relay.HookUnassigned, relay.HookFailed, relay.HookPending, relay.HookDelivered, relay.HookExpired, relay.HookUnassigned} {
		exec("INSERT INTO webhooks(account_id, message_id, type, shop_id, state, payload, order_number, reference, attempts, last_error, created_at) VALUES(2,?,'ORDER',?,?,?,?,?,1,'HTTP 500',?)",
			"m"+strconv.Itoa(i), map[bool]int{true: 0, false: 1}[st == relay.HookUnassigned], st, v.SealBytes("webhook", []byte("{}")), "25122500000000000"+strconv.Itoa(i), "VIEUX-"+strconv.Itoa(i), now)
	}
	b.s.Relay.Alert("essai:1", "Alerte <script>d'essai</script>")
	b.s.Relay.Alert("essai:2", "Seconde alerte")

	step("eton de robot Telegram invalide", "/admin/reglages/telegram", "token", "x", "chat", "12345")
	step("Telegram enregistré", "/admin/reglages/telegram", "token", bot, "chat", "-100123456")
	step("ne répond pas", "/admin/reglages/telegram/essai")
	step("Fuseau inconnu", "/admin/reglages/fuseau", "zone", "Mars/Base")
	step("Fuseau enregistré", "/admin/reglages/fuseau", "zone", "America/Montreal")
	step("supplyharbor-20", "/admin/reglages/sauvegarde")

	secrets := []string{appSecret, cjKey, "SECRET", bot, accessToken, refreshToken, first, second, v.Text(), b.proof}
	pages := map[string][]string{
		"/admin":                                 {"Tunnel connecté", "Seconde alerte", "&lt;script&gt;"},
		"/admin/comptes":                         {"/oauth/callback", "Appli 2", "Acheteur-FR", "3 comptes par adresse IP"},
		"/admin/comptes/1":                       {"À reconnecter avant", "Lever la pause", "Reconnecter"},
		"/admin/comptes/2":                       {"12,34 USD", "Tâches de fond ralenties", "99,90"},
		"/admin/boutiques":                       {"Lampes &lt;b&gt;", "Activés"},
		"/admin/boutiques/1":                     {"wp-json/dbg/v1/cj-webhook", "Révoquer"},
		"/admin/commandes":                       {"R0", "Importée", "19,99 EUR"},
		"/admin/commandes?etat=payee&boutique=1": {"R3"},
		"/admin/commandes/3":                     {"Vérifiez chez le fournisseur", "LA-R0"},
		"/admin/commandes/6":                     {"Payée"},
		"/admin/webhooks":                        {"À attribuer", "En échec", "HTTP 500", "VIEUX-0"},
		"/admin/activite":                        {"Appli 2", "Achats enregistrés", "Vos actions", "data-live"},
		"/admin/activite?vue=chiffres":           {"Par type de demande", "Le relais lui-même"},
		"/admin/activite?vue=erreurs":            {"limite:ApiCallLimit", "le fournisseur a freiné", "Fiche produit"},
		"/admin/activite?boutique=1&type=admin":  {"Plafonds enregistrés", "Tout effacer"},
		"/admin/reglages":                        {"America/Montreal", "/admin/reglages/adresse", "Télécharger", "essai", fake.Team, me},
	}
	for path, texts := range pages {
		code, body := b.get(path)
		b.want(code, body, 200, append(texts, "</html>")...)
		for _, x := range secrets {
			if strings.Contains(body, x) {
				t.Errorf("secret « %s » visible dans %s", x, path)
			}
		}
		if strings.Contains(body, "style=") || strings.Contains(body, "onclick") || strings.Contains(body, "<script>") {
			t.Errorf("style ou script en ligne dans %s", path)
		}
	}
	if _, body = b.get("/admin/commandes?etat=payee&boutique=1"); strings.Contains(body, ">R0<") {
		t.Error("filtre des commandes sans effet")
	}
	for _, path := range []string{"/admin/comptes/99", "/admin/boutiques/99", "/admin/commandes/99", "/admin/commandes/abc", "/admin/rien"} {
		if code, _ := b.get(path); code != 404 {
			t.Errorf("%s : statut %d", path, code)
		}
	}
	for _, x := range secrets {
		if strings.Contains(b.logs.String(), x) {
			t.Errorf("secret « %s » dans les journaux", x)
		}
	}

	step("ndiquez le numéro", "/admin/commandes/3/creee", "numbers", " ")
	step("marquée « créée »", "/admin/commandes/3/creee", "numbers", "2512250000000000077")
	step("marquée « non créée »", "/admin/commandes/4/non-creee")
	step("n&#39;est plus incertaine", "/admin/commandes/4/non-creee")
	if o, _ := b.s.Relay.Order(3); o.State != relay.Created || len(o.Numbers) != 1 {
		t.Errorf("commande 3 : %+v", o)
	}
	step("Message attribué", "/admin/webhooks/1/attribuer", "shop", "1")
	step("Message relancé", "/admin/webhooks/2/relancer")
	step("Message effacé", "/admin/webhooks/6/effacer")
	step("Alerte fermée", "/admin/alertes/1/fermer")
	if body = step("Alertes fermées", "/admin/alertes/fermer"); strings.Contains(body, "Seconde alerte") {
		t.Error("alerte non fermée")
	}
	step("Liaison révoquée", "/admin/boutiques/1/revoquer")
	step("Alertes Telegram coupées", "/admin/reglages/telegram", "off", "1")
	step("upprimez d", "/admin/applications/1/supprimer")
}

func TestAdminBackupDownload(t *testing.T) {
	b := newAdmin(t)
	b.enter(adminAUD, me)
	code, body := b.post("/admin/reglages/sauvegarde")
	b.want(code, body, 200, "Télécharger", "contient tous vos accès")
	list, _ := store.Backups(b.s.Relay.BackupDir)
	code, body = b.post("/admin/reglages/sauvegarde/telecharger", "name", list[0])
	if code != 200 || !strings.HasPrefix(body, "SQLite format 3") || !strings.Contains(body, b.s.Vault.Text()) {
		t.Fatalf("sauvegarde incomplète : %d", code)
	}
	for _, name := range []string{"", "../" + store.File, "../cle-secrete.txt"} {
		code, body = b.post("/admin/reglages/sauvegarde/telecharger", "name", name)
		b.want(code, body, 200, "existe plus")
	}
	if code, _ = b.get("/admin/reglages/sauvegarde/telecharger?name=" + list[0]); code == 200 {
		t.Fatal("téléchargement par un simple lien")
	}
	b.proof = ""
	if code, _ = b.post("/admin/reglages/sauvegarde/telecharger", "name", list[0]); code != 403 {
		t.Fatalf("sans Cloudflare : %d", code)
	}
	if strings.Contains(b.logs.String(), b.s.Vault.Text()) || store.Setting(b.s.DB, store.BackupKey) != "" {
		t.Fatal("clé dans les journaux ou dans la base en service")
	}
}

// Des inconnus qui multiplient les essais ne ferment pas la porte à l'administrateur.
func TestLoginFlood(t *testing.T) {
	s := &Server{Now: time.Now, limits: &limiter{seen: map[string][]time.Time{}}, busy: &limiter{seen: map[string][]time.Time{}}}
	try := func(ip string) bool {
		r := httptest.NewRequest("POST", "/admin/connexion", nil)
		r.Header.Set("CF-Connecting-IP", ip)
		return s.mayTry(r)
	}
	n := 0
	for i := range 200 { // Un seul bloc IPv6 : un seul visiteur.
		if try(fmt.Sprintf("2001:db8:0:1::%x", i)) {
			n++
		}
	}
	if n != loginTries {
		t.Errorf("%d essais depuis un même bloc", n)
	}
	for i := range 100 {
		try(fmt.Sprintf("198.51.100.%d", i))
	}
	if !try("192.0.2.1") || !try("192.0.2.1") || try("192.0.2.1") {
		t.Error("administrateur bloqué, ou pas de frein")
	}
}
