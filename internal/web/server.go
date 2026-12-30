// Package web répond à toutes les demandes HTTP : API des boutiques, retour AliExpress,
// webhooks CJ, administration et assistant d'installation.
package web

import (
	"bytes"
	"context"
	"crypto/hmac"
	"embed"
	"errors"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flocom/supplyharbor/internal/cloudflare"
	"github.com/flocom/supplyharbor/internal/relay"
	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/supplier"
	"github.com/flocom/supplyharbor/internal/vault"
)

// Réglages partagés par l'administration et l'installation.
const (
	KeyAddress   = "adresse"    // adresse publique, « https://nom », sans barre finale
	KeyInstalled = "installe"   // date de fin d'installation
	KeyPassword  = "admin_hash" // ancien mot de passe, effacé au passage à Cloudflare
	KeyPending   = "adresse_en_attente"

	keyAccess        = "acces" // application Cloudflare Access, voir Server.Access
	keyAccessPending = "acces_en_attente"

	staticPath = "/static/" // hors de /admin : lisible avant la connexion
)

//go:embed ui
var files embed.FS

// Server réunit ce dont les pages ont besoin.
type Server struct {
	Relay *relay.Service
	DB    *store.DB
	Vault *vault.Vault
	Log   *slog.Logger
	Now   func() time.Time
	Host  Host
	Gate  *cloudflare.Gate

	pages   map[string]*template.Template
	limits  *limiter      // par adresse
	busy    *limiter      // tous visiteurs confondus
	hashing chan struct{} // un seul calcul de mot de passe à la fois : 19 Mo chacun
	flashMu sync.Mutex
	wizard  wizard
	flashes map[string]string
}

// New prépare le serveur dont les champs publics sont remplis.
func New(s *Server) (*Server, error) {
	if s.Now == nil {
		s.Now = time.Now
	}
	if s.Gate == nil {
		s.Gate = &cloudflare.Gate{}
	}
	s.hashing = make(chan struct{}, 1)
	s.flashes = map[string]string{}
	s.limits = &limiter{seen: map[string][]time.Time{}}
	s.busy = &limiter{seen: map[string][]time.Time{}}
	if err := s.parse(); err != nil {
		return nil, err
	}
	return s, nil
}

// Address est l'adresse publique enregistrée (” avant).
func (s *Server) Address() string { return store.Setting(s.DB, KeyAddress) }

// Installed dit si l'installation est finie.
func (s *Server) Installed() bool { return store.Setting(s.DB, KeyInstalled) != "" }

func hostOf(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

// requestHost est le nom de domaine demandé, sans port 443 ni point final.
func requestHost(r *http.Request) string {
	h := strings.ToLower(r.Host)
	if name, port, err := net.SplitHostPort(h); err == nil && port == "443" {
		h = name
	}
	return strings.TrimSuffix(h, ".")
}

func localHost(h string) bool {
	if name, _, err := net.SplitHostPort(h); err == nil {
		h = name
	}
	h = strings.Trim(h, "[]")
	ip := net.ParseIP(h)
	return h == "localhost" || ip != nil && ip.IsLoopback()
}

const (
	healthPath = "/healthz"
	// ProofPath prouve que l'adresse publique mène bien à CE relais.
	ProofPath = "/.well-known/supplyharbor"
)

// Handler répond sur l'écouteur principal (celui du tunnel définitif).
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+healthPath, s.health)
	mux.HandleFunc("GET "+ProofPath, s.proof)
	mux.HandleFunc("POST /v1/aliexpress/call", s.callAliExpress)
	mux.HandleFunc("POST /v1/cj/call", s.callCJ)
	mux.HandleFunc("GET /v1/status", s.status)
	mux.HandleFunc("/v1/", func(w http.ResponseWriter, _ *http.Request) {
		relayError(w, &relay.Error{Status: 404, Code: "not_found", Message: "Adresse inconnue de l'API du relais."})
	})
	mux.HandleFunc("/webhooks/cj/{token}", s.webhookCJ)
	mux.HandleFunc("GET /oauth/callback", s.oauthCallback)
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin", http.StatusSeeOther)
	})
	s.static(mux)
	s.adminRoutes(mux)
	s.rescueRoutes(mux)
	setup := s.SetupHandler()

	return s.safe(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := requestHost(r)
		if r.URL.Path == healthPath && localHost(h) {
			mux.ServeHTTP(w, r)
			return
		}
		if !s.Installed() {
			// Avant la fin de l'installation : la preuve d'adresse, l'assistant en local (SSH), et
			// la détection du nom de domaine à la première visite. Rien d'autre.
			switch {
			case r.URL.Path == ProofPath:
				mux.ServeHTTP(w, r)
			case localHost(h):
				setup.ServeHTTP(w, r)
			default:
				s.detect(w, r, h)
			}
			return
		}
		if h != hostOf(s.Address()) {
			if p := store.Setting(s.DB, KeyPending); p != "" { // Changement d'adresse en cours.
				if r.URL.Path == ProofPath {
					mux.ServeHTTP(w, r)
					return
				}
				if !localHost(h) {
					s.detect(w, r, h)
					return
				}
			}
			http.Error(w, "Ce nom de domaine n'est pas celui du relais.", http.StatusMisdirectedRequest)
			return
		}
		mux.ServeHTTP(w, r)
	}))
}

// safe pose les en-têtes de sécurité et transforme une panique en erreur 500 sans détail.
func (s *Server) safe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self' data:; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Robots-Tag", "noindex, nofollow")
		h.Set("Cache-Control", "no-store")
		defer func() {
			if p := recover(); p != nil {
				if err, ok := p.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(p)
				}
				s.Log.Error("panique", "chemin", s.route(r)) // Jamais la valeur : elle pourrait citer une demande.
				http.Error(w, "Erreur interne.", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// route est le chemin écrit dans les journaux : jamais le jeton d'un webhook ni les paramètres.
func (s *Server) route(r *http.Request) string {
	if strings.HasPrefix(r.URL.Path, "/webhooks/") {
		return "/webhooks/…"
	}
	return r.URL.Path
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	var one int
	if err := s.DB.QueryRow("SELECT 1").Scan(&one); err != nil {
		http.Error(w, "base indisponible", http.StatusServiceUnavailable)
		return
	}
	_, _ = io.WriteString(w, "ok\n")
}

// Proof est la réponse attendue pour une question n.
func (s *Server) Proof(n string) string { return s.Vault.MAC("preuve", []byte(n)) }

func (s *Server) proof(w http.ResponseWriter, r *http.Request) {
	n := r.URL.Query().Get("n")
	if len(n) < 16 || len(n) > 64 {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, s.Proof(n))
}

func (s *Server) static(mux *http.ServeMux) {
	mux.HandleFunc("GET "+staticPath+"{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		types := map[string]string{".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".svg": "image/svg+xml"}
		t := types[path.Ext(name)]
		data, err := files.ReadFile("ui/" + name)
		if t == "" || err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", t)
		w.Header().Set("Cache-Control", "public, max-age=3600")
		_, _ = w.Write(data)
	})
}

// --- Pages ---

// View est ce que reçoit chaque page.
type View struct {
	Title string
	Nav   string // rubrique active de l'administration ('' : page seule)
	CSRF  string
	Who   string // e-mail de l'administrateur, donné par Cloudflare
	Flash string
	Error string
	Data  any

	Menu    [][]menuItem // rubriques ; vide pour une page seule
	Stopped bool         // arrêt d'urgence en cours, rappelé sur chaque page
}

// Waiting additionne les pastilles, pour le bouton du menu sur téléphone.
func (v View) Waiting() (n int) {
	for _, sec := range v.Menu {
		for _, x := range sec {
			n += x.Badge
		}
	}
	return n
}

// menuItem est une rubrique. Badge compte ce qui y attend l'administrateur.
type menuItem struct {
	ID, Href, Text string
	Badge          int
}

var sections = [][]menuItem{
	{{"accueil", "/admin", "Accueil", 0}, {"commandes", "/admin/commandes", "Commandes", 0}, {"webhooks", "/admin/webhooks", "Webhooks", 0}, {"activite", "/admin/activite", "Activité", 0}},
	{{"boutiques", "/admin/boutiques", "Boutiques", 0}, {"comptes", "/admin/comptes", "Comptes", 0}, {"reglages", "/admin/reglages", "Réglages", 0}},
}

// menu prépare les rubriques et leurs pastilles.
func (s *Server) menu() [][]menuItem {
	c, err := s.Relay.Counts()
	if err != nil {
		s.Log.Error("menu", "erreur", err.Error()) // La page reste utile sans pastille.
	}
	badges := map[string]int{"commandes": c.Uncertain, "webhooks": c.Unassigned + c.Failed}
	out := make([][]menuItem, len(sections))
	for i, sec := range sections {
		out[i] = slices.Clone(sec)
		for j := range out[i] {
			out[i][j].Badge = badges[out[i][j].ID]
		}
	}
	return out
}

func (s *Server) parse() error {
	names, err := fs.Glob(files, "ui/*.html")
	if err != nil {
		return err
	}
	s.pages = map[string]*template.Template{}
	for _, n := range names {
		base := strings.TrimSuffix(path.Base(n), ".html")
		if base == "layout" {
			continue
		}
		t, err := template.New("layout").Funcs(s.funcs()).ParseFS(files, "ui/layout.html", n)
		if err != nil {
			return err
		}
		s.pages[base] = t
	}
	return nil
}

func (s *Server) funcs() template.FuncMap {
	return template.FuncMap{
		"date": func(t int64) string {
			if t == 0 {
				return "—"
			}
			return time.Unix(t, 0).In(s.Relay.Zone()).Format("02/01/2006 15:04")
		},
		"day":   func(iso string) string { return frenchDay(iso, s.Relay.Day()) },
		"tide":  s.tide,
		"share": newShare,
		"money": relay.Money,
		"icon":  icon,
		"asset": asset,
		"num":   thousands,
		"clock": func(t int64) string { return time.Unix(t, 0).In(s.Relay.Zone()).Format("15:04") },
		"took":  took,
		"cut":   cutable,
		"plural": func(n int, one, many string) string {
			if n > 1 {
				return strconv.Itoa(n) + " " + many
			}
			return strconv.Itoa(n) + " " + one
		},
		"word": func(n int64, one, many string) string {
			if n > 1 {
				return many
			}
			return one
		},
		"supplier": func(id string) string {
			switch id {
			case supplier.AliExpress:
				return "AliExpress"
			case supplier.CJ:
				return "CJ"
			}
			return id
		},
	}
}

// tide résume le jour en cours pour l'accueil. Sans données, la page reste utile.
func (s *Server) tide() (t tide) {
	day := s.Relay.Day()
	at, err := time.Parse("2006-01-02", day)
	before := at.AddDate(0, 0, -1).Format("2006-01-02")
	var now, was []relay.Hour
	if err == nil {
		now, err = s.Relay.Hours(day, 0, 0)
	}
	if err == nil {
		was, err = s.Relay.Hours(before, 0, 0)
	}
	t = newTide(now, was, s.Relay.Zone(), s.Now())
	t.Day = day
	if err == nil {
		t.Now, err = s.Relay.Totals(day, 0, 0)
	}
	if err == nil {
		t.Was, err = s.Relay.Totals(before, 0, 0)
	}
	if err != nil {
		s.Log.Error("résumé du jour", "erreur", err.Error())
	}
	return t
}

// render écrit une page. Chaque fichier ui/<page>.html définit le bloc « content ».
func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, page string, v View) {
	if ses := s.session(r); ses != nil {
		v.CSRF, v.Who = ses.csrf, ses.email
		if v.Flash == "" {
			v.Flash = s.takeFlash(ses.hash)
		}
	}
	if v.Nav != "" {
		v.Menu, v.Stopped = s.menu(), s.Relay.Stopped()
	}
	var b bytes.Buffer
	t := s.pages[page]
	if t == nil {
		s.Log.Error("page absente", "page", page)
		http.Error(w, "Erreur interne.", http.StatusInternalServerError)
		return
	}
	if err := t.ExecuteTemplate(&b, "layout", v); err != nil {
		s.Log.Error("page", "page", page, "erreur", err.Error())
		http.Error(w, "Erreur interne.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = b.WriteTo(w)
}

func (s *Server) message(w http.ResponseWriter, r *http.Request, status int, title, text string) {
	s.render(w, r, status, "message", View{Title: title, Data: text})
}

// flash garde un message pour la page suivante de la même session.
func (s *Server) flash(r *http.Request, text string) {
	if ses := s.session(r); ses != nil {
		s.flashMu.Lock()
		s.flashes[ses.hash] = text
		s.flashMu.Unlock()
	}
}

func (s *Server) takeFlash(hash string) string {
	s.flashMu.Lock()
	defer s.flashMu.Unlock()
	t := s.flashes[hash]
	delete(s.flashes, hash)
	return t
}

// --- Points d'entrée extérieurs ---

func (s *Server) webhookCJ(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "message trop grand", http.StatusRequestEntityTooLarge)
		return
	}
	code := s.Relay.ReceiveCJ(r.PathValue("token"), r.Header.Get("sign"), body)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, `{"ok":`+strconv.FormatBool(code == http.StatusOK)+`}`)
}

func (s *Server) oauthCallback(w http.ResponseWriter, r *http.Request) {
	ses := s.session(r)
	if !ses.admin() {
		s.message(w, r, http.StatusForbidden, "Connexion AliExpress", "Connectez-vous à l'administration dans ce navigateur, puis relancez la connexion du compte.")
		return
	}
	q := r.URL.Query()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Minute) // Un code ne sert qu'une fois : on va au bout.
	defer cancel()
	a, err := s.Relay.FinishAuth(ctx, q.Get("state"), q.Get("code"), ses.token)
	if err != nil {
		s.render(w, r, http.StatusBadRequest, "autorisation", View{Title: "Connexion AliExpress", Error: sentence(err.Error())})
		return
	}
	s.Relay.Record(relay.Event{Kind: relay.KindAdmin, Account: a.ID, Text: "Compte connecté à AliExpress."})
	s.render(w, r, http.StatusOK, "autorisation", View{Title: "Connexion AliExpress", Data: a})
}

// sentence met une majuscule et un point à un message d'erreur.
func sentence(t string) string {
	if t == "" {
		return ""
	}
	rs := []rune(t)
	t = strings.ToUpper(string(rs[0])) + string(rs[1:])
	if !strings.HasSuffix(t, ".") && !strings.HasSuffix(t, "?") {
		t += "."
	}
	return t
}

func equal(a, b string) bool { return a != "" && hmac.Equal([]byte(a), []byte(b)) }
