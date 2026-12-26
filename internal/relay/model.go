package relay

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/supplier"
)

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// App est une application AliExpress.
type App struct {
	ID        int64
	Name      string
	Key       string
	RateMS    int64
	CreatedAt int64
	secret    string // chiffré
}

// Account est un compte fournisseur. Les secrets restent chiffrés dans cette structure.
type Account struct {
	ID              int64
	Supplier, Name  string
	AppID           int64
	AppName, AppKey string
	AppRate         int64
	appSecret       string
	apiKey, keyHash string
	access, refresh string
	openID          string
	AccessExpires   int64
	RefreshExpires  int64
	Refreshable     bool
	ExtID, ExtLabel string
	Level           int
	Whitelist       bool
	Disabled        bool
	Stopped         bool
	SuspendedAt     int64
	Reconnect       bool
	PointsLeft      int
	PointsTotal     int
	PointsAt        int64
	Balance         int64
	BalanceAt       int64
	BalanceMin      int64
	WebhookToken    string
	WebhookURL      string
	WebhookAt       int64
	WebhookError    string
	CreatedAt       int64
	DeletedAt       int64
}

const accountCols = `a.id, a.supplier, a.name, a.app_id, COALESCE(p.name,''), COALESCE(p.app_key,''), COALESCE(p.rate_ms,1000), COALESCE(p.app_secret,''),
	a.api_key, a.key_hash, a.access_token, a.refresh_token, a.open_id, a.access_expires, a.refresh_expires, a.refreshable, a.ext_id, a.ext_label,
	a.level, a.ip_whitelist, a.disabled, a.stopped, a.suspended_at, a.reconnect, a.points_remaining, a.points_total, a.points_at,
	a.balance, a.balance_at, a.balance_min, a.webhook_token, a.webhook_url, a.webhook_at, a.webhook_error, a.created_at, a.deleted_at
	FROM accounts a LEFT JOIN ae_apps p ON p.id = a.app_id`

type scanner interface{ Scan(...any) error }

func scanAccount(r scanner) (*Account, error) {
	a := &Account{}
	err := r.Scan(&a.ID, &a.Supplier, &a.Name, &a.AppID, &a.AppName, &a.AppKey, &a.AppRate, &a.appSecret,
		&a.apiKey, &a.keyHash, &a.access, &a.refresh, &a.openID, &a.AccessExpires, &a.RefreshExpires, &a.Refreshable, &a.ExtID, &a.ExtLabel,
		&a.Level, &a.Whitelist, &a.Disabled, &a.Stopped, &a.SuspendedAt, &a.Reconnect, &a.PointsLeft, &a.PointsTotal, &a.PointsAt,
		&a.Balance, &a.BalanceAt, &a.BalanceMin, &a.WebhookToken, &a.WebhookURL, &a.WebhookAt, &a.WebhookError, &a.CreatedAt, &a.DeletedAt)
	if err != nil {
		return nil, err
	}
	return a, nil
}

// Account lit un compte (nil s'il n'existe pas).
func (s *Service) Account(id int64) (*Account, error) { return loadAccount(s.DB, id) }

func loadAccount(q store.Q, id int64) (*Account, error) {
	a, err := scanAccount(q.QueryRow("SELECT "+accountCols+" WHERE a.id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return a, err
}

// Accounts liste les comptes d'un fournisseur (” : tous), sans les comptes supprimés.
func (s *Service) Accounts(sup string) ([]*Account, error) {
	rows, err := s.DB.Query("SELECT "+accountCols+" WHERE a.deleted_at = 0 AND (? = '' OR a.supplier = ?) ORDER BY a.supplier, a.name", sup, sup)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Account
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// scope est la portée des limites : l'application chez AliExpress, le compte chez CJ.
func (a *Account) scope() string {
	if a.Supplier == supplier.AliExpress {
		return "ae:" + itoa(a.AppID)
	}
	return "cj:" + itoa(a.ID)
}

// Connected dit si le compte a de quoi appeler son fournisseur.
func (a *Account) Connected(now time.Time) bool {
	if a.Supplier == supplier.CJ {
		return a.apiKey != ""
	}
	if a.access == "" || a.Reconnect {
		return false
	}
	t := now.Unix()
	return a.AccessExpires == 0 || a.AccessExpires > t || (a.Refreshable && (a.RefreshExpires == 0 || a.RefreshExpires > t))
}

func (a *Account) lowPoints(now time.Time) bool {
	// CJ rend des points chaque minute : au-delà d'une heure, la mesure ne vaut plus rien.
	return a.PointsLeft >= 0 && a.PointsTotal > 0 && now.Unix()-a.PointsAt < 3600 && a.PointsLeft*5 < a.PointsTotal
}

// Shop est une boutique.
type Shop struct {
	ID           int64
	Code, Name   string
	WebhookURL   string
	AEAccount    int64
	CJAccount    int64
	Purchases    bool
	RealMode     bool
	AllowBalance bool
	KeyID        string
	keySecret    string
	KeyAt        int64
	CreatedAt    int64
}

const shopCols = "id, code, name, webhook_url, ae_account, cj_account, purchases, real_mode, allow_balance, key_id, key_secret, key_at, created_at FROM shops"

func scanShop(r scanner) (*Shop, error) {
	h := &Shop{}
	err := r.Scan(&h.ID, &h.Code, &h.Name, &h.WebhookURL, &h.AEAccount, &h.CJAccount, &h.Purchases, &h.RealMode, &h.AllowBalance, &h.KeyID, &h.keySecret, &h.KeyAt, &h.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return h, nil
}

// Shop lit une boutique (nil si elle n'existe pas).
func (s *Service) Shop(id int64) (*Shop, error) { return loadShop(s.DB, "id = ?", id) }

func loadShop(q store.Q, where string, arg any) (*Shop, error) {
	return scanShop(q.QueryRow("SELECT "+shopCols+" WHERE "+where, arg))
}

// Shops liste les boutiques.
func (s *Service) Shops() ([]*Shop, error) {
	rows, err := s.DB.Query("SELECT " + shopCols + " ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Shop
	for rows.Next() {
		h, err := scanShop(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// AccountFor est le compte actuel de la boutique chez ce fournisseur.
func (h *Shop) AccountFor(sup string) int64 {
	if sup == supplier.CJ {
		return h.CJAccount
	}
	return h.AEAccount
}

// États d'une commande.
const (
	Prepared  = "preparee" // intention écrite, rien n'est parti
	Sent      = "envoyee"  // appel en cours
	Created   = "creee"
	Paid      = "payee"
	Refused   = "refusee"
	Uncertain = "incertaine"
)

// Order est une commande passée (ou tentée) par une boutique.
type Order struct {
	ID, ShopID     int64
	Supplier       string
	Reference      string
	SentReference  string
	AccountID      int64
	fingerprint    string
	State          string
	Attempts       int
	Amount         int64
	Currency       string
	ShopOrder      string
	Sandbox        bool
	PayType        int
	result         string
	Code, Note     string
	SupplierStatus string
	Tracking       string
	Final          bool
	Imported       bool
	Lookups        int
	LookupAt       int64
	CreatedAt      int64
	UpdatedAt      int64
	Numbers        []string
}

const orderCols = `id, shop_id, supplier, reference, sent_reference, account_id, fingerprint, state, attempts, amount, currency, shop_order, sandbox, pay_type,
	result, code, note, supplier_status, tracking, final, imported, lookups, lookup_at, created_at, updated_at,
	COALESCE((SELECT group_concat(number, ' ') FROM order_numbers n WHERE n.order_id = orders.id), '') FROM orders`

func scanOrder(r scanner) (*Order, error) {
	o := &Order{}
	var numbers string
	err := r.Scan(&o.ID, &o.ShopID, &o.Supplier, &o.Reference, &o.SentReference, &o.AccountID, &o.fingerprint, &o.State, &o.Attempts, &o.Amount, &o.Currency, &o.ShopOrder, &o.Sandbox, &o.PayType,
		&o.result, &o.Code, &o.Note, &o.SupplierStatus, &o.Tracking, &o.Final, &o.Imported, &o.Lookups, &o.LookupAt, &o.CreatedAt, &o.UpdatedAt, &numbers)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	o.Numbers = strings.Fields(numbers)
	return o, nil
}

// Order lit une commande (nil si elle n'existe pas).
func (s *Service) Order(id int64) (*Order, error) { return loadOrder(s.DB, "id = ?", id) }

func loadOrder(q store.Q, where string, args ...any) (*Order, error) {
	return scanOrder(q.QueryRow("SELECT "+orderCols+" WHERE "+where, args...))
}

// Orders liste les commandes d'un état (” : toutes), les plus récentes d'abord.
func (s *Service) Orders(state string, shop int64, limit int) ([]*Order, error) {
	rows, err := s.DB.Query("SELECT "+orderCols+" WHERE (? = '' OR state = ?) AND (? = 0 OR shop_id = ?) ORDER BY id DESC LIMIT ?", state, state, shop, shop, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// openOrders : une commande est ouverte tant qu'elle n'est ni refusée ni terminée,
// pendant 120 jours au plus.
const openOrders = "state <> 'refusee' AND final = 0 AND (state IN ('preparee','envoyee','incertaine') OR created_at > ?)"

// OpenOrders compte les commandes ouvertes d'un compte.
func (s *Service) OpenOrders(account int64) (n int, err error) {
	err = s.DB.QueryRow("SELECT count(*) FROM orders WHERE account_id = ? AND "+openOrders, account, s.Now().Add(-120*24*time.Hour).Unix()).Scan(&n)
	return n, err
}
