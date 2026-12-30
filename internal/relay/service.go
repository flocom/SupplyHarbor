// Package relay est le moteur : il relie les boutiques aux comptes fournisseurs, tient les
// files d'attente, et garde la trace de chaque achat.
package relay

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/flocom/supplyharbor/internal/aliexpress"
	"github.com/flocom/supplyharbor/internal/cj"
	"github.com/flocom/supplyharbor/internal/queue"
	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/supplier"
	"github.com/flocom/supplyharbor/internal/vault"
)

// Timing réunit les durées. Les tests les raccourcissent.
type Timing struct {
	CJInterval      time.Duration // écart entre deux appels au niveau 1
	CJGap           time.Duration // écart entre deux appels CJ, tous comptes confondus
	LowPointsGap    time.Duration // écart des tâches de fond sous 20 % de points
	LimitDelays     []time.Duration
	Jitter          time.Duration
	SaveDelays      []time.Duration // nouvel essai d'écriture d'une commande déjà créée
	RetryDelays     []time.Duration
	PauseBase       time.Duration
	PauseMax        time.Duration
	PauseMemory     time.Duration
	ReadWait        time.Duration
	CustomerWait    time.Duration
	PurchaseWait    time.Duration
	ReadTimeout     time.Duration
	ReadBudget      time.Duration
	PurchaseTimeout time.Duration
	DryPause        time.Duration // points CJ épuisés : attente avant de redemander la même opération
	WebhookDelays   []time.Duration
	WebhookTimeout  time.Duration
	WebhookGrace    time.Duration // durée pendant laquelle CJ peut vérifier l'adresse sans signature
	LookupDelays    []time.Duration
	TokenBackoff    time.Duration
	Tick            time.Duration
}

// DefaultTiming : les vraies durées.
func DefaultTiming() Timing {
	return Timing{
		CJInterval:      1100 * time.Millisecond,
		CJGap:           105 * time.Millisecond,
		LowPointsGap:    10 * time.Second,
		LimitDelays:     []time.Duration{time.Second, 2 * time.Second},
		Jitter:          400 * time.Millisecond,
		SaveDelays:      []time.Duration{time.Second, 5 * time.Second, 10 * time.Second},
		RetryDelays:     []time.Duration{time.Second, 2 * time.Second},
		PauseBase:       15 * time.Minute,
		PauseMax:        6 * time.Hour,
		PauseMemory:     time.Hour,
		ReadWait:        20 * time.Second,
		CustomerWait:    5 * time.Second,
		PurchaseWait:    45 * time.Second,
		ReadTimeout:     25 * time.Second,
		ReadBudget:      70 * time.Second,
		PurchaseTimeout: 45 * time.Second,
		DryPause:        5 * time.Minute,
		WebhookDelays:   []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 12 * time.Hour},
		WebhookTimeout:  15 * time.Second,
		WebhookGrace:    2 * time.Minute,
		LookupDelays:    []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute},
		TokenBackoff:    5 * time.Minute,
		Tick:            5 * time.Second,
	}
}

// Options construit un Service.
type Options struct {
	DB             *store.DB
	Vault          *vault.Vault
	Log            *slog.Logger
	Now            func() time.Time
	AE             *aliexpress.Module
	CJ             *cj.Module
	Timing         Timing
	TelegramBase   string // https://api.telegram.org, sauf dans les tests
	AllowHTTPShops bool   // tests seulement
	Address        func() string
	BackupDir      string
}

// Service est le moteur du relais.
type Service struct {
	Options
	suppliers map[string]supplier.Supplier
	cjGap     *queue.Spacer
	cache     *cache
	hooks     *http.Client

	mu       sync.Mutex
	queues   map[string]*queue.Queue
	locks    map[int64]*sync.Mutex
	tokenBad map[int64]time.Time // dernier échec de renouvellement
	flights  map[string][]*flight
	dry      map[string]time.Time // opérations sans points CJ (compte|opération → fin)
	saved    map[saver]int        // appels économisés, pas encore écrits en base
	events   []Event              // journal pas encore écrit en base
	flying   map[int64]bool       // achats en cours dans ce processus
	hooking  map[int64]time.Time
	sending  map[int64]bool // webhooks en cours d'envoi
	kick     chan struct{}

	work     sync.WaitGroup
	draining bool
}

// New prépare le moteur. Au démarrage, un achat resté « envoyée » devient « incertaine » :
// l'arrêt est survenu pendant l'appel.
func New(o Options) (*Service, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.TelegramBase == "" {
		o.TelegramBase = "https://api.telegram.org"
	}
	s := &Service{
		Options:   o,
		suppliers: map[string]supplier.Supplier{supplier.AliExpress: o.AE, supplier.CJ: o.CJ},
		cjGap:     &queue.Spacer{Gap: o.Timing.CJGap},
		cache:     newCache(24 << 20),
		hooks: &http.Client{
			Transport:     &http.Transport{Proxy: nil, MaxIdleConnsPerHost: 1, IdleConnTimeout: 30 * time.Second},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		queues: map[string]*queue.Queue{}, locks: map[int64]*sync.Mutex{}, tokenBad: map[int64]time.Time{},
		flights: map[string][]*flight{}, flying: map[int64]bool{}, hooking: map[int64]time.Time{},
		dry: map[string]time.Time{}, saved: map[saver]int{}, sending: map[int64]bool{}, kick: make(chan struct{}, 1),
	}
	if err := s.recoverOrders(); err != nil {
		return nil, err
	}
	return s, nil
}

// Error est une erreur du relais lui-même.
type Error struct {
	Status     int
	Code       string
	Message    string
	RetryAfter int // secondes
}

func (e *Error) Error() string { return e.Code + " : " + e.Message }

func fail(status int, code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

func later(code, message string, d time.Duration) *Error {
	sec := int((d + time.Second - 1) / time.Second)
	return &Error{Status: http.StatusServiceUnavailable, Code: code, Message: message, RetryAfter: max(1, sec)}
}

func (s *Service) internal(err error) *Error {
	if errors.Is(err, context.Canceled) {
		return fail(499, "client_gone", "La boutique a fermé la connexion.")
	}
	s.Log.Error("erreur interne", "erreur", err.Error())
	return later("internal", "Erreur interne du relais.", 30*time.Second)
}

// begin compte un travail à terminer avant l'arrêt. false : le relais s'arrête.
func (s *Service) begin() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.draining {
		return false
	}
	s.work.Add(1)
	return true
}

// Drain refuse les nouvelles demandes et attend la fin des appels en cours.
func (s *Service) Drain(ctx context.Context) {
	s.mu.Lock()
	s.draining = true
	s.mu.Unlock()
	done := make(chan struct{})
	go func() { s.work.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (s *Service) lock(account int64) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.locks[account]
	if l == nil {
		l = &sync.Mutex{}
		s.locks[account] = l
	}
	return l
}

// queueOf : une file par application AliExpress, une file par compte CJ.
func (s *Service) queueOf(a *Account) *queue.Queue {
	key, interval := a.scope(), time.Duration(0)
	if a.Supplier == supplier.AliExpress {
		interval = time.Duration(a.AppRate) * time.Millisecond
	} else {
		interval = s.Timing.CJInterval / time.Duration(max(1, a.Level))
	}
	s.mu.Lock()
	q := s.queues[key]
	if q == nil {
		q = queue.New(interval, 6)
		s.queues[key] = q
	}
	s.mu.Unlock()
	q.SetInterval(interval)
	if a.Supplier == supplier.CJ {
		slow := time.Duration(0)
		if a.lowPoints(s.Now()) {
			slow = s.Timing.LowPointsGap
		}
		q.SetSlow(slow)
	}
	return q
}

func (s *Service) jitter() time.Duration {
	if s.Timing.Jitter <= 0 {
		return 0
	}
	return rand.N(s.Timing.Jitter)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Zone est le fuseau des plafonds « par jour » et des dates affichées.
func (s *Service) Zone() *time.Location {
	if l, err := time.LoadLocation(store.Setting(s.DB, "fuseau")); err == nil && l != time.UTC {
		return l
	}
	if l, err := time.LoadLocation("Europe/Paris"); err == nil {
		return l
	}
	return time.UTC
}

// Day est le jour courant dans le fuseau du relais.
func (s *Service) Day() string { return s.Now().In(s.Zone()).Format("2006-01-02") }

// count tient les compteurs d'appels et le journal des erreurs.
func (s *Service) count(a *Account, shop int64, op string, r supplier.Reply) {
	bad, limited := 0, 0
	if r.Kind != supplier.OK {
		bad = 1
	}
	if r.Kind == supplier.Limited || r.Kind == supplier.NoPoints {
		limited = 1
	}
	_, err := s.DB.Exec(`INSERT INTO calls(day, account_id, shop_id, op, n, errors, limited) VALUES(?,?,?,?,1,?,?)
		ON CONFLICT(day, account_id, shop_id, op) DO UPDATE SET n = n+1, errors = errors+excluded.errors, limited = limited+excluded.limited`,
		s.Day(), a.ID, shop, op, bad, limited)
	if err == nil && bad == 1 {
		_, err = s.DB.Exec("INSERT INTO errors(at, account_id, shop_id, op, code) VALUES(?,?,?,?,?)", s.Now().Unix(), a.ID, shop, op, kindName(r))
	}
	if err != nil {
		s.Log.Error("compteur", "erreur", err.Error())
	}
	if r.Points != nil {
		if _, err := s.DB.Exec("UPDATE accounts SET points_remaining=?, points_total=?, points_at=? WHERE id=?", r.Points.Remaining, r.Points.Total, s.Now().Unix(), a.ID); err != nil {
			s.Log.Error("points", "erreur", err.Error())
		}
	}
	lvl := slog.LevelDebug
	if bad == 1 {
		lvl = slog.LevelWarn
	}
	s.Log.Log(context.Background(), lvl, "appel", "fournisseur", a.Supplier, "compte", a.ID, "boutique", shop, "operation", op, "http", r.Status, "resultat", kindName(r))
}

func kindName(r supplier.Reply) string {
	names := map[supplier.Kind]string{
		supplier.OK: "ok", supplier.Refused: "refus", supplier.Limited: "limite", supplier.NoPoints: "points", supplier.BadToken: "jeton",
		supplier.Suspended: "suspendu", supplier.IPLimit: "adresse_ip", supplier.Temporary: "panne", supplier.Unreadable: "illisible",
		supplier.Cut: "coupure", supplier.NotSent: "non_envoye",
	}
	if r.Code == "" {
		return names[r.Kind]
	}
	return names[r.Kind] + ":" + r.Code
}

// send fait un appel : place dans la file, écart global CJ, appel, compteurs.
func (s *Service) send(ctx context.Context, a *Account, shop int64, prio queue.Prio, wait, timeout time.Duration, op string, before func() *Error, call func(ctx context.Context) supplier.Reply) (supplier.Reply, *Error) {
	release, err := s.queueOf(a).Acquire(ctx, shop, prio, wait)
	if err != nil {
		var busy queue.Busy
		if errors.As(err, &busy) {
			return supplier.Reply{}, later("busy", "Trop de demandes en attente pour ce compte.", busy.RetryAfter)
		}
		return supplier.Reply{}, s.internal(err)
	}
	defer release()
	if a.Supplier == supplier.CJ {
		if err := s.cjGap.Wait(ctx); err != nil {
			return supplier.Reply{}, s.internal(err)
		}
	}
	if before != nil {
		if e := before(); e != nil {
			return supplier.Reply{}, e
		}
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	began := time.Now()
	r := call(cctx)
	s.count(a, shop, op, r)
	s.traceCall(ctx, a, shop, op, r, time.Since(began))
	s.react(a, r)
	return r, nil
}

// react applique au compte ce que la réponse nous apprend.
func (s *Service) react(a *Account, r supplier.Reply) {
	now := s.Now().Unix()
	switch r.Kind {
	case supplier.Suspended:
		if res, err := s.DB.Exec("UPDATE accounts SET suspended_at=? WHERE id=? AND suspended_at=0", now, a.ID); err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				s.Alert("suspendu:"+itoa(a.ID)+":"+itoa(now), "Le compte CJ « "+a.Name+" » est suspendu (souvent après 30 jours sans achat). Ouvrez "+cjAPIPage+" avec ce compte, réactivez l'accès API, puis cliquez sur « J'ai réactivé » dans le relais.")
			}
		}
	case supplier.NoPoints:
		if r.Points == nil {
			_, _ = s.DB.Exec("UPDATE accounts SET points_remaining=0, points_at=? WHERE id=?", now, a.ID)
		}
	case supplier.IPLimit:
		s.Alert("ip:"+itoa(a.ID)+":"+s.Day(), "CJ refuse le compte « "+a.Name+" » : plus de 3 comptes CJ utilisent l'adresse IP de ce serveur depuis 24 h.")
	}
}

const cjAPIPage = "https://www.cjdropshipping.com/my.html#/authorize/APIStores"

func scanErr(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}
