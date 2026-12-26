package app

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/flocom/supplyharbor/internal/aliexpress"
	"github.com/flocom/supplyharbor/internal/cj"
	"github.com/flocom/supplyharbor/internal/cloudflare"
	"github.com/flocom/supplyharbor/internal/relay"
	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/tunnel"
	"github.com/flocom/supplyharbor/internal/update"
	"github.com/flocom/supplyharbor/internal/vault"
	"github.com/flocom/supplyharbor/internal/web"
)

// Version du logiciel. L'augmenter sur la branche main publie une nouvelle version, que les
// relais installés prennent tout seuls (voir .github/workflows/ci.yml).
const Version = "1.6.0"

const keyTunnel = "tunnel" // tunnel définitif géré par le relais, chiffré

// Options règle le processus. Defaults donne les vraies valeurs ; seuls les tests les changent.
type Options struct {
	Dir          string
	Listen       string // écouteur principal, publié sur 127.0.0.1 par Docker
	SetupListen  string // écouteur de l'accès temporaire, visible du seul cloudflared
	Service      string // adresse locale du relais, vue par un tunnel
	Cloudflared  string
	Out          io.Writer // journaux
	Cloudflare   string    // adresses extérieures
	Trace        string    // page qui rend l'adresse IP de sortie (” : inconnue)
	AccessKeys   string    // clés de Cloudflare Access (” : celles de l'équipe)
	DoH          []string
	EdgePort     string
	RootCAs      *x509.CertPool
	AliExpress   string
	CJ           string
	Telegram     string
	Timing       relay.Timing
	HTTPShops    bool
	TempLife     time.Duration // durée de l'accès temporaire
	URLWait      time.Duration // attente de l'adresse temporaire avant de proposer SSH
	CloseDelay   time.Duration // le temps que la dernière page arrive
	VerifyFor    time.Duration
	VerifyEvery  time.Duration
	DrainFor     time.Duration
	TunnelRetry  time.Duration // délai de relance de cloudflared (0 : défaut)
	UpdateBase   string        // publication des nouvelles versions (” : pas de mise à jour)
	UpdateFirst  time.Duration // première recherche après le démarrage
	UpdateEvery  time.Duration
	LogThreshold slog.Level
}

// Defaults sont les réglages réels.
func Defaults() Options {
	return Options{
		Dir: "/data", Listen: ":8787", SetupListen: "127.0.0.1:8788", Service: "http://127.0.0.1:8787",
		Cloudflared: "cloudflared", Out: os.Stdout,
		Cloudflare: cloudflare.Base, Trace: "https://www.cloudflare.com/cdn-cgi/trace", DoH: []string{"https://cloudflare-dns.com/dns-query", "https://dns.google/resolve"}, EdgePort: "443",
		AliExpress: aliexpress.Gateway, CJ: cj.Base, Timing: relay.DefaultTiming(),
		TempLife: time.Hour, URLWait: 40 * time.Second, CloseDelay: 8 * time.Second,
		VerifyFor: 50 * time.Second, VerifyEvery: 3 * time.Second, DrainFor: 70 * time.Second,
		UpdateBase: updateBase, UpdateFirst: 2 * time.Minute, UpdateEvery: time.Hour,
	}
}

// managed est un tunnel définitif géré par le relais.
type managed struct {
	info cloudflare.Tunnel
	run  *tunnel.Tunnel
}

// App est le relais en marche.
type App struct {
	o     Options
	log   *slog.Logger
	lock  *os.File
	vault *vault.Vault
	db    *store.DB
	relay *relay.Service
	web   *web.Server
	cf    *cloudflare.Client
	gate  *cloudflare.Gate
	main  net.Listener
	ip    publicIP

	mu        sync.Mutex
	active    *managed // tunnel de l'adresse enregistrée
	candidate *managed // tunnel d'une adresse à vérifier
	temp      *temporary
	closing   bool
	later     sync.WaitGroup // fermetures différées
	stop      chan struct{}
	next      chan update.Release // version prête à être lancée
	updating  sync.Mutex
}

// Start prépare le relais et ouvre ses écouteurs. Run le fait ensuite travailler.
func Start(o Options) (*App, error) {
	a := &App{o: o, log: slog.New(slog.NewTextHandler(o.Out, &slog.HandlerOptions{Level: o.LogThreshold})), stop: make(chan struct{}), next: make(chan update.Release, 1)}
	var err error
	if a.lock, err = takeLock(o.Dir); err != nil {
		return nil, err
	}
	fail := func(err error) (*App, error) {
		if a.main != nil {
			a.main.Close()
		}
		if a.db != nil {
			a.db.Close()
		}
		a.lock.Close()
		return nil, err
	}
	if a.vault, a.db, err = openData(o.Dir, true); err != nil {
		return fail(err)
	}
	a.cf = cloudflare.New(o.Cloudflare)
	a.gate = &cloudflare.Gate{Base: o.AccessKeys}
	a.relay, err = relay.New(relay.Options{
		DB: a.db, Vault: a.vault, Log: a.log, Now: time.Now, AE: aliexpress.New(o.AliExpress, time.Now), CJ: cj.New(o.CJ),
		Timing: o.Timing, TelegramBase: o.Telegram, AllowHTTPShops: o.HTTPShops,
		Address:   func() string { return store.Setting(a.db, web.KeyAddress) },
		BackupDir: filepath.Join(o.Dir, backupDir),
	})
	if err != nil {
		return fail(err)
	}
	if a.web, err = web.New(&web.Server{Relay: a.relay, DB: a.db, Vault: a.vault, Log: a.log, Host: a, Gate: a.gate}); err != nil {
		return fail(err)
	}
	if a.main, err = net.Listen("tcp", o.Listen); err != nil {
		return fail(fmt.Errorf("port déjà utilisé : %w", err))
	}
	a.log.Info("SupplyHarbor démarre", "version", Version, "adresse", a.web.Address())
	if info, ok := a.savedTunnel(); ok {
		a.active = a.launch(info)
	}
	if !a.web.Installed() {
		a.openTemporary()
	}
	d := update.In(o.Dir)
	if d.Confirm(Version) {
		a.log.Info("mise à jour réussie", "version", Version)
	}
	if v := d.Failed(); v != "" {
		a.relay.Alert("maj:"+v, "La version "+v+" n'a pas réussi à démarrer. Le relais est revenu tout seul à la version "+Version+" et attend la suivante.")
	}
	return a, nil
}

func server(h http.Handler) *http.Server {
	return &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute, WriteTimeout: 4 * time.Minute, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 32 << 10,
		ErrorLog: slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)}
}

// Run travaille jusqu'à l'annulation de ctx, puis termine proprement : les appels en cours vont au
// bout, puis les serveurs, les tunnels et la base se ferment, dans cet ordre.
func (a *App) Run(ctx context.Context) error {
	srv := server(a.web.Handler())
	served := make(chan error, 1)
	go func() { served <- srv.Serve(a.main) }()
	jobs, stopJobs := context.WithCancel(context.Background())
	worked := make(chan struct{})
	go func() { a.relay.Run(jobs); close(worked) }()
	go a.watchUpdates(jobs)

	var err error
	var next *update.Release
	select {
	case <-ctx.Done():
	case r := <-a.next:
		next = &r
	case err = <-served:
	}
	a.log.Info("arrêt demandé : fin des appels en cours")
	a.mu.Lock()
	a.closing = true
	a.mu.Unlock()
	close(a.stop)
	drain, cancel := context.WithTimeout(context.Background(), a.o.DrainFor)
	a.relay.Drain(drain)
	cancel()
	stopJobs()
	<-worked
	end, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if srv.Shutdown(end) != nil {
		srv.Close()
	}
	a.closeTemporary("")
	a.later.Wait()
	a.mu.Lock()
	list := []*managed{a.candidate, a.active}
	a.candidate, a.active = nil, nil
	a.mu.Unlock()
	for _, m := range list {
		if m != nil {
			m.run.Stop()
		}
	}
	if next != nil { // Plus rien n'écrit dans la base. Docker relance ensuite le conteneur.
		if e := a.switchTo(*next); e != nil {
			a.log.Error("mise à jour abandonnée", "erreur", e.Error())
		}
	}
	if e := a.db.Close(); e != nil && err == nil {
		err = e
	}
	a.log.Info("arrêté")
	a.lock.Close()
	return err
}

// --- Tunnel définitif ---

func (a *App) savedTunnel() (t cloudflare.Tunnel, ok bool) {
	raw, err := a.vault.Open("tunnel", store.Setting(a.db, keyTunnel))
	if err != nil {
		a.log.Error("jeton du tunnel illisible", "erreur", err.Error())
	}
	return t, raw != "" && json.Unmarshal([]byte(raw), &t) == nil && t.Token != ""
}

func (a *App) saveTunnel(t *cloudflare.Tunnel) error {
	if t == nil {
		return store.SetSetting(a.db, keyTunnel, "")
	}
	raw, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return store.SetSetting(a.db, keyTunnel, a.vault.Seal("tunnel", string(raw)))
}

func (a *App) launch(t cloudflare.Tunnel) *managed {
	return &managed{info: t, run: tunnel.Start(tunnel.Options{Bin: a.o.Cloudflared, Token: t.Token, Log: a.log, MinBackoff: a.o.TunnelRetry})}
}

// Zones : voir web.Host.
func (a *App) Zones(ctx context.Context, token string) ([]cloudflare.Zone, error) {
	return a.cf.Zones(ctx, token)
}

// Protect : voir web.Host.
func (a *App) Protect(ctx context.Context, token string, z cloudflare.Zone, host, email string) (cloudflare.Access, error) {
	return a.cf.Protect(ctx, token, z, host, email)
}

// CreateTunnel : voir web.Host.
func (a *App) CreateTunnel(ctx context.Context, token string, z cloudflare.Zone, host string) (string, error) {
	a.mu.Lock()
	var old *cloudflare.Tunnel
	for _, m := range []*managed{a.candidate, a.active} { // Le tunnel en service d'abord : il garde ainsi son nom actuel.
		if m != nil && m.info.AccountID == z.AccountID {
			t := m.info
			old = &t
		}
	}
	a.mu.Unlock()
	t, err := a.cf.Create(ctx, token, z, host, a.o.Service, old)
	if err != nil {
		return "", err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closing {
		return "", errors.New("le relais s'arrête : recommencez après son redémarrage")
	}
	address := "https://" + t.Host
	switch {
	case a.active != nil && a.active.info.ID == t.ID:
		return address, nil // Même tunnel : une route de plus, rien à relancer.
	case a.candidate != nil && a.candidate.info.ID == t.ID:
		a.candidate.info = t
	case a.active == nil: // Installation : gardé tout de suite, pour survivre à un redémarrage.
		if err := a.saveTunnel(&t); err != nil {
			return "", errors.New("le tunnel est créé, mais son jeton n'a pas pu être enregistré")
		}
		a.active = a.launch(t)
	default:
		if a.candidate != nil {
			go a.candidate.run.Stop()
		}
		a.candidate = a.launch(t)
	}
	return address, nil
}

// AddressConfirmed : voir web.Host.
func (a *App) AddressConfirmed(address string, external bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if external {
		if a.candidate != nil {
			a.retire(a.candidate)
			a.candidate = nil
		}
		if a.active != nil {
			a.release(address)
		}
		return
	}
	host := strings.TrimPrefix(address, "https://")
	m := a.active
	if a.candidate != nil && a.candidate.info.Host == host {
		m = a.candidate
		if a.active != nil {
			a.retire(a.active)
		}
	} else if a.candidate != nil {
		a.retire(a.candidate)
	}
	a.active, a.candidate = m, nil
	if m == nil {
		return
	}
	m.info.Host = host
	if err := a.saveTunnel(&m.info); err != nil {
		a.log.Error("tunnel non enregistré", "erreur", err.Error())
	}
}

// AddressCancelled : voir web.Host.
func (a *App) AddressCancelled() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.candidate != nil {
		a.retire(a.candidate)
		a.candidate = nil
	}
}

// afterwards fait un travail une fois la page en cours envoyée (ou à l'arrêt). a.mu est tenu.
func (a *App) afterwards(fn func()) {
	a.later.Add(1)
	go func() {
		defer a.later.Done()
		select {
		case <-time.After(a.o.CloseDelay):
		case <-a.stop:
		}
		fn()
	}()
}

// retire arrête un tunnel remplacé, sans couper la page qui l'annonce.
func (a *App) retire(m *managed) { a.afterwards(m.run.Stop) }

// release passe à un tunnel extérieur. L'ancien tunnel n'est oublié que si l'adresse répond sans lui.
func (a *App) release(address string) {
	a.afterwards(func() {
		a.mu.Lock()
		m, closing := a.active, a.closing
		a.mu.Unlock()
		if m == nil || closing || a.web.Address() != address {
			return
		}
		m.run.Stop()
		err := a.verify(context.Background(), address, nil, min(a.o.VerifyFor, 20*time.Second))
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.active != m || a.closing {
			return
		}
		if err != nil {
			a.log.Warn("l'adresse passe encore par l'ancien tunnel : il est conservé")
			a.active = a.launch(m.info)
			return
		}
		a.active = nil
		if err := a.saveTunnel(nil); err != nil {
			a.log.Error("tunnel", "erreur", err.Error())
		}
	})
}

// TunnelState : voir web.Host.
func (a *App) TunnelState() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.active == nil:
		return "externe"
	case a.active.run.Connected():
		return "connecté"
	}
	return "déconnecté"
}

// LocalService : voir web.Host.
func (a *App) LocalService() string { return a.o.Service }

// Version : voir web.Host.
func (a *App) Version() string { return Version }

// --- Accès temporaire ---

// temporary est l'accès ouvert pendant l'installation.
type temporary struct {
	addr  string
	srv   *http.Server
	tun   *tunnel.Tunnel
	until time.Time
	timer *time.Timer
	slow  *time.Timer

	code   string
	url    string
	noURL  bool   // adresse absente après l'attente : SSH est proposé
	shown  string // dernier encadré affiché
	closed bool
}

func (a *App) openTemporary() {
	t := &temporary{until: time.Now().Add(a.o.TempLife)}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.temp = t
	if err := a.newCode(t); err != nil {
		a.log.Error("code d'installation", "erreur", err.Error())
	}
	t.timer = time.AfterFunc(a.o.TempLife, func() {
		a.closeTemporary("Accès temporaire fermé après " + minutes(a.o.TempLife) + ". Pour le rouvrir : docker compose restart")
	})
	noTunnel := func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if t.url == "" && !t.closed {
			t.noURL = true
			a.show(t)
		}
	}
	l, err := net.Listen("tcp", a.o.SetupListen)
	if err != nil {
		a.log.Error("accès temporaire indisponible", "erreur", err.Error())
		t.slow = time.AfterFunc(0, noTunnel)
		return
	}
	t.addr = l.Addr().String()
	t.srv = server(a.web.Temporary())
	go func() { _ = t.srv.Serve(l) }()
	a.log.Info("ouverture de l'accès temporaire, une minute au plus")
	t.slow = time.AfterFunc(a.o.URLWait, noTunnel)
	t.tun = tunnel.Start(tunnel.Options{Bin: a.o.Cloudflared, Target: "http://" + l.Addr().String(), Log: a.log, MinBackoff: a.o.TunnelRetry,
		OnURL: func(u string) { go a.newURL(t, u) }})
}

func (a *App) newURL(t *temporary, u string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if t.closed {
		return
	}
	t.url = u
	if store.Setting(a.db, "code_hash") == "" { // L'ancien code a servi ; à une autre adresse, il en faut un neuf.
		if err := a.newCode(t); err != nil {
			a.log.Error("code d'installation", "erreur", err.Error())
		}
	}
	a.show(t)
}

// newCode crée un code valable jusqu'à la fermeture de l'accès. a.mu est tenu.
func (a *App) newCode(t *temporary) error {
	code, err := web.NewCode(a.db, a.vault, web.CodeInstall, time.Now(), time.Until(t.until))
	if err == nil {
		t.code = code
	}
	return err
}

// NewCode : voir web.Host.
func (a *App) NewCode() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.temp == nil || a.temp.closed {
		return errors.New("l'accès temporaire est fermé")
	}
	if err := a.newCode(a.temp); err != nil {
		return err
	}
	a.show(a.temp)
	return nil
}

// Finished : voir web.Host.
func (a *App) Finished() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.afterwards(func() { a.closeTemporary("Installation terminée : accès temporaire fermé.") })
}

func (a *App) closeTemporary(message string) {
	a.mu.Lock()
	t := a.temp
	if t == nil || t.closed {
		a.mu.Unlock()
		return
	}
	t.closed = true
	a.mu.Unlock()
	t.timer.Stop()
	t.slow.Stop()
	if t.tun != nil {
		t.tun.Stop()
	}
	if t.srv != nil {
		t.srv.Close()
	}
	if message != "" {
		a.log.Info(message)
	}
}

func minutes(d time.Duration) string {
	return strconv.Itoa(max(1, int(d.Round(time.Minute)/time.Minute))) + " minutes"
}

const sshCommand = "ssh -L 8787:127.0.0.1:8787 utilisateur@adresse-du-serveur"

// show affiche l'encadré, seulement si l'adresse ou le code a changé. a.mu est tenu.
func (a *App) show(t *temporary) {
	if t.url == "" && !t.noURL {
		return // L'adresse arrive.
	}
	lines := []string{"INSTALLATION DE SUPPLYHARBOR", ""}
	if t.url != "" {
		lines = append(lines, "1. Ouvrez cette adresse temporaire :", "   "+t.url)
	} else {
		lines = append(lines,
			"L'adresse temporaire n'a pas pu s'ouvrir. Passez par SSH :",
			"1. Sur votre ordinateur, lancez (avec votre utilisateur et votre serveur) :",
			"   "+sshCommand,
			"   puis ouvrez http://localhost:8787")
	}
	lines = append(lines, "", "2. Saisissez ce code d'installation :", "   "+t.code, "", "Le code sert une seule fois. Accès ouvert jusqu'à la fin de l'installation,", minutes(a.o.TempLife)+" au plus. Pour le rouvrir : docker compose restart")
	text := box(lines)
	if text == t.shown {
		return
	}
	t.shown = text
	_, _ = io.WriteString(a.o.Out, text)
}

func box(lines []string) string {
	width := 0
	for _, l := range lines {
		width = max(width, utf8.RuneCountInString(l))
	}
	var b strings.Builder
	edge := strings.Repeat("═", width+4)
	b.WriteString("\n╔" + edge + "╗\n")
	for _, l := range lines {
		b.WriteString("║  " + l + strings.Repeat(" ", width-utf8.RuneCountInString(l)) + "  ║\n")
	}
	b.WriteString("╚" + edge + "╝\n\n")
	return b.String()
}
