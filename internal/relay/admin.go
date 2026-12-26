package relay

import (
	"context"
	"crypto/hmac"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/flocom/supplyharbor/internal/aliexpress"
	"github.com/flocom/supplyharbor/internal/cj"
	"github.com/flocom/supplyharbor/internal/queue"
	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/supplier"
	"github.com/flocom/supplyharbor/internal/vault"
)

func cleanName(name string) (string, error) {
	name = strings.Join(strings.Fields(name), " ")
	if name == "" || len([]rune(name)) > 60 {
		return "", errors.New("donnez un nom de 60 caractères au plus")
	}
	return name, nil
}

// --- Applications AliExpress ---

var (
	appKeyRe = regexp.MustCompile(`^[0-9]{4,20}$`)
	secretRe = regexp.MustCompile(`^[\x21-\x7e]{8,300}$`)
)

// Apps liste les applications AliExpress.
func (s *Service) Apps() ([]App, error) {
	rows, err := s.DB.Query("SELECT id, name, app_key, rate_ms, created_at FROM ae_apps WHERE deleted_at = 0 ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []App
	for rows.Next() {
		var a App
		if err := rows.Scan(&a.ID, &a.Name, &a.Key, &a.RateMS, &a.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SaveApp crée (id 0) ou modifie une application. Un secret vide garde l'ancien.
func (s *Service) SaveApp(id int64, name, key, secret string, rateMS int64) (int64, error) {
	name, err := cleanName(name)
	if err != nil {
		return 0, err
	}
	key, secret = strings.TrimSpace(key), strings.TrimSpace(secret)
	if id == 0 && !appKeyRe.MatchString(key) {
		return 0, errors.New("App Key invalide : ce sont des chiffres")
	}
	if (id == 0 || secret != "") && !secretRe.MatchString(secret) {
		return 0, errors.New("App Secret invalide")
	}
	if rateMS == 0 {
		rateMS = 1000
	}
	if rateMS < 100 || rateMS > 60000 {
		return 0, errors.New("rythme invalide : entre 100 et 60 000 millisecondes entre deux appels")
	}
	err = s.DB.Tx(func(tx *sql.Tx) error {
		if id == 0 {
			var n int
			if err := tx.QueryRow("SELECT count(*) FROM ae_apps WHERE app_key = ? AND deleted_at = 0", key).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				return errors.New("cette App Key est déjà enregistrée")
			}
			res, err := tx.Exec("INSERT INTO ae_apps(name, app_key, app_secret, rate_ms, created_at) VALUES(?,?,'',?,?)", name, key, rateMS, s.Now().Unix())
			if err != nil {
				return err
			}
			if id, err = res.LastInsertId(); err != nil {
				return err
			}
		} else if _, err := tx.Exec("UPDATE ae_apps SET name=?, rate_ms=? WHERE id=? AND deleted_at=0", name, rateMS, id); err != nil {
			return err
		}
		if secret != "" {
			_, err := tx.Exec("UPDATE ae_apps SET app_secret=? WHERE id=?", s.Vault.Seal(label("app", id), secret), id)
			return err
		}
		return nil
	})
	return id, err
}

// DeleteApp supprime une application sans compte.
func (s *Service) DeleteApp(id int64) error {
	return s.DB.Tx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow("SELECT count(*) FROM accounts WHERE app_id = ? AND deleted_at = 0", id).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return errors.New("supprimez d'abord les comptes acheteurs de cette application")
		}
		_, err := tx.Exec("UPDATE ae_apps SET deleted_at=?, app_secret='' WHERE id=?", s.Now().Unix(), id)
		return err
	})
}

// --- Comptes ---

// Plafonds posés à la création, à ajuster dans l'administration.
var (
	shopCaps    = map[string]int64{"": 20, "EUR": 500_00, "USD": 500_00}
	accountCaps = map[string]int64{"": 50, "EUR": 1500_00, "USD": 1500_00}
)

func setCaps(q store.Q, scope string, id int64, caps map[string]int64) error {
	if _, err := q.Exec("DELETE FROM caps WHERE scope=? AND scope_id=?", scope, id); err != nil {
		return err
	}
	for cur, limit := range caps {
		if cur != "" && !currencyRe.MatchString(cur) || limit < 0 {
			return errors.New("plafond invalide : devise en 3 lettres et montant positif")
		}
		if _, err := q.Exec("INSERT INTO caps(scope, scope_id, currency, max) VALUES(?,?,?,?)", scope, id, cur, limit); err != nil {
			return err
		}
	}
	return nil
}

// Portées des plafonds.
const (
	CapShop    = "shop"
	CapAccount = "account"
)

// SetCaps remplace les plafonds d'une boutique ou d'un compte. Clé ” : nombre d'achats par jour ;
// sinon une devise, en centimes.
func (s *Service) SetCaps(scope string, id int64, caps map[string]int64) error {
	if scope != CapShop && scope != CapAccount {
		return errors.New("portée inconnue")
	}
	return s.DB.Tx(func(tx *sql.Tx) error { return setCaps(tx, scope, id, caps) })
}

// Caps lit les plafonds.
func (s *Service) Caps(scope string, id int64) (map[string]int64, error) {
	return loadCaps(s.DB, scope, id)
}

// AddAliExpress ajoute un compte acheteur, encore à autoriser.
func (s *Service) AddAliExpress(name string, app int64) (id int64, err error) {
	if name, err = cleanName(name); err != nil {
		return 0, err
	}
	err = s.DB.Tx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow("SELECT count(*) FROM ae_apps WHERE id=? AND deleted_at=0", app).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return errors.New("choisissez une application AliExpress")
		}
		res, err := tx.Exec("INSERT INTO accounts(supplier, name, app_id, created_at) VALUES('aliexpress',?,?,?)", name, app, s.Now().Unix())
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		return setCaps(tx, CapAccount, id, accountCaps)
	})
	return id, err
}

func validLevel(level int) bool { return level == 1 || level == 2 || level == 4 || level == 6 }

// AddCJ ajoute un compte CJ. La même clé n'est enregistrée qu'une fois ; un compte supprimé qui
// revient reprend son historique.
func (s *Service) AddCJ(name, key string, level int, whitelist bool) (id int64, err error) {
	if name, err = cleanName(name); err != nil {
		return 0, err
	}
	key = strings.TrimSpace(key)
	if !secretRe.MatchString(key) {
		return 0, errors.New("clé API CJ invalide")
	}
	if !validLevel(level) {
		return 0, errors.New("vitesse CJ : 1, 2, 4 ou 6 requêtes par seconde")
	}
	hash := s.Vault.MAC("cle-cj", []byte(key))
	err = s.DB.Tx(func(tx *sql.Tx) error {
		var deleted int64
		if err := scanErr(tx.QueryRow("SELECT id, deleted_at FROM accounts WHERE supplier='cj' AND key_hash=? ORDER BY deleted_at LIMIT 1", hash).Scan(&id, &deleted)); err != nil {
			return err
		}
		if id != 0 && deleted == 0 {
			return errors.New("cette clé CJ est déjà enregistrée")
		}
		if id == 0 {
			res, err := tx.Exec("INSERT INTO accounts(supplier, name, key_hash, created_at) VALUES('cj',?,?,?)", name, hash, s.Now().Unix())
			if err != nil {
				return err
			}
			if id, err = res.LastInsertId(); err != nil {
				return err
			}
			if err := setCaps(tx, CapAccount, id, accountCaps); err != nil {
				return err
			}
		}
		_, err := tx.Exec("UPDATE accounts SET name=?, api_key=?, level=?, ip_whitelist=?, deleted_at=0, disabled=0, suspended_at=0 WHERE id=?",
			name, s.Vault.Seal(label("key", id), key), level, whitelist, id)
		return err
	})
	return id, err
}

// UpdateAccount modifie un compte. key vide garde la clé CJ actuelle.
func (s *Service) UpdateAccount(id int64, name, key string, level int, whitelist bool, balanceMin int64) error {
	name, err := cleanName(name)
	if err != nil {
		return err
	}
	a, err := s.Account(id)
	if err != nil {
		return err
	}
	if a == nil || a.DeletedAt > 0 {
		return errors.New("compte inconnu")
	}
	if a.Supplier == supplier.AliExpress {
		_, err := s.DB.Exec("UPDATE accounts SET name=? WHERE id=?", name, id)
		return err
	}
	if !validLevel(level) {
		return errors.New("vitesse CJ : 1, 2, 4 ou 6 requêtes par seconde")
	}
	if balanceMin < 0 {
		return errors.New("solde minimum invalide")
	}
	key = strings.TrimSpace(key)
	if key != "" && !secretRe.MatchString(key) {
		return errors.New("clé API CJ invalide")
	}
	l := s.lock(id)
	l.Lock()
	defer l.Unlock()
	return s.DB.Tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE accounts SET name=?, level=?, ip_whitelist=?, balance_min=? WHERE id=?", name, level, whitelist, balanceMin, id); err != nil {
			return err
		}
		if key == "" {
			return nil
		}
		hash := s.Vault.MAC("cle-cj", []byte(key))
		var other int
		if err := tx.QueryRow("SELECT count(*) FROM accounts WHERE supplier='cj' AND key_hash=? AND id<>?", hash, id).Scan(&other); err != nil {
			return err
		}
		if other > 0 {
			return errors.New("cette clé CJ est déjà enregistrée pour un autre compte")
		}
		s.tokenFailed(id, false)
		_, err := tx.Exec("UPDATE accounts SET api_key=?, key_hash=?, access_token='', refresh_token='', access_expires=0, refresh_expires=0, suspended_at=0, webhook_url='' WHERE id=?",
			s.Vault.Seal(label("key", id), key), hash, id)
		return err
	})
}

// SetDisabled désactive ou réactive un compte.
func (s *Service) SetDisabled(id int64, on bool) error {
	_, err := s.DB.Exec("UPDATE accounts SET disabled=? WHERE id=?", on, id)
	return err
}

// SetStopped pose ou lève l'arrêt d'urgence d'un compte.
func (s *Service) SetStopped(id int64, on bool) error {
	_, err := s.DB.Exec("UPDATE accounts SET stopped=? WHERE id=?", on, id)
	return err
}

// StopAll pose ou lève l'arrêt d'urgence global.
func (s *Service) StopAll(on bool) error {
	v := ""
	if on {
		v = itoa(s.Now().Unix())
	}
	return store.SetSetting(s.DB, StopKey, v)
}

// Stopped dit si l'arrêt d'urgence global est posé.
func (s *Service) Stopped() bool { return store.Setting(s.DB, StopKey) != "" }

// Reactivate lève la mise en pause d'un compte CJ suspendu, une fois l'accès rétabli chez CJ.
func (s *Service) Reactivate(id int64) error {
	s.tokenFailed(id, false)
	_, err := s.DB.Exec("UPDATE accounts SET suspended_at=0 WHERE id=?", id)
	if err == nil {
		s.closeAlerts("suspendu:" + itoa(id) + ":")
	}
	return err
}

// DeleteAccount supprime un compte et ses secrets. Refusé tant qu'il sert.
func (s *Service) DeleteAccount(id int64) error {
	l := s.lock(id)
	l.Lock()
	defer l.Unlock()
	return s.DB.Tx(func(tx *sql.Tx) error {
		var open, shops int
		if err := tx.QueryRow("SELECT count(*) FROM orders WHERE account_id = ? AND "+openOrders, id, s.Now().Add(-120*24*time.Hour).Unix()).Scan(&open); err != nil {
			return err
		}
		if open > 0 {
			return errors.New("ce compte a " + itoa(int64(open)) + " commande(s) ouverte(s) : désactivez-le plutôt")
		}
		if err := tx.QueryRow("SELECT count(*) FROM shops WHERE ae_account = ? OR cj_account = ?", id, id).Scan(&shops); err != nil {
			return err
		}
		if shops > 0 {
			return errors.New("ce compte est encore relié à une boutique")
		}
		_, err := tx.Exec("UPDATE accounts SET deleted_at=?, api_key='', access_token='', refresh_token='', open_id='', access_expires=0, refresh_expires=0, webhook_url='' WHERE id=?", s.Now().Unix(), id)
		return err
	})
}

// --- Autorisation AliExpress ---

const oauthLife = 15 * time.Minute

type pendingAuth struct {
	Account int64  `json:"a"`
	State   string `json:"e"`
	Session string `json:"s"`
	At      int64  `json:"t"`
}

// CallbackURL est l'adresse de retour à déclarer chez AliExpress, la même pour toutes les applications.
func (s *Service) CallbackURL() string {
	if s.Address() == "" {
		return ""
	}
	return s.Address() + "/oauth/callback"
}

// StartAuth prépare l'autorisation d'un compte et rend l'adresse AliExpress à ouvrir. Une seule
// demande est en attente à la fois : la dernière remplace la précédente.
func (s *Service) StartAuth(account int64, session string) (string, error) {
	a, err := s.Account(account)
	if err != nil {
		return "", err
	}
	if a == nil || a.DeletedAt > 0 || a.Supplier != supplier.AliExpress {
		return "", errors.New("compte AliExpress inconnu")
	}
	if s.CallbackURL() == "" {
		return "", errors.New("enregistrez d'abord l'adresse publique")
	}
	p := pendingAuth{Account: account, State: vault.Token(24), Session: vault.Hash(session), At: s.Now().Unix()}
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	if err := store.SetSetting(s.DB, "oauth", s.Vault.Seal("oauth", string(raw))); err != nil {
		return "", err
	}
	return s.AE.Base() + "/oauth/authorize?response_type=code&force_auth=true&redirect_uri=" + url.QueryEscape(s.CallbackURL()) +
		"&client_id=" + url.QueryEscape(a.AppKey) + "&state=" + url.QueryEscape(p.State), nil
}

// FinishAuth reçoit le retour d'AliExpress. Sans « state », le code n'est accepté que pour
// l'administrateur qui a lancé la demande il y a moins de 15 minutes : c'est aussi vérifié avec « state ».
func (s *Service) FinishAuth(ctx context.Context, state, code, session string) (*Account, error) {
	var p pendingAuth
	err := s.DB.Tx(func(tx *sql.Tx) error { // Lue et effacée d'un coup : elle ne sert qu'une fois.
		sealed := store.Setting(tx, "oauth")
		if sealed == "" {
			return errors.New("aucune connexion AliExpress n'est en attente : relancez-la depuis « Comptes »")
		}
		raw, err := s.Vault.Open("oauth", sealed)
		if err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return err
		}
		if s.Now().Unix()-p.At <= int64(oauthLife/time.Second) {
			if session == "" || !hmac.Equal([]byte(vault.Hash(session)), []byte(p.Session)) {
				return errors.New("cette connexion a été lancée depuis une autre session : relancez-la depuis « Comptes »")
			}
			if state != "" && !hmac.Equal([]byte(state), []byte(p.State)) {
				return errors.New("ce retour d'AliExpress ne correspond pas à la demande en attente")
			}
		}
		return store.SetSetting(tx, "oauth", "")
	})
	if err != nil {
		return nil, err
	}
	if s.Now().Unix()-p.At > int64(oauthLife/time.Second) {
		return nil, errors.New("cette demande a plus de 15 minutes : relancez la connexion")
	}
	if code == "" {
		return nil, errors.New("AliExpress n'a pas donné d'autorisation : relancez la connexion")
	}
	a, err := s.Account(p.Account)
	if err != nil {
		return nil, err
	}
	if a == nil || a.DeletedAt > 0 {
		return nil, errors.New("ce compte a été supprimé")
	}
	secret, err := s.Vault.Open(label("app", a.AppID), a.appSecret)
	if err != nil {
		return nil, err
	}
	c := supplier.Creds{AppKey: a.AppKey, AppSecret: secret}
	var t aliexpress.Tokens
	r, e := s.send(ctx, a, 0, queue.Purchase, s.Timing.PurchaseWait, s.Timing.ReadTimeout, "/auth/token/create", nil, func(ctx context.Context) (r supplier.Reply) {
		t, r = s.AE.Token(ctx, c, "/auth/token/create", "code", code)
		return r
	})
	if e != nil {
		return nil, errors.New(e.Message)
	}
	if r.Kind != supplier.OK {
		return nil, errors.New("AliExpress a refusé l'autorisation (" + strings.TrimPrefix(r.Code, "?") + "). Vérifiez l'App Secret et l'adresse de retour, puis recommencez")
	}
	l := s.lock(a.ID)
	l.Lock()
	defer l.Unlock()
	who := t.Label
	if who == "" {
		who = "sans nom"
	}
	err = s.DB.Tx(func(tx *sql.Tx) error {
		var known, other string
		if err := tx.QueryRow("SELECT ext_id FROM accounts WHERE id=?", a.ID).Scan(&known); err != nil {
			return err
		}
		if known != "" && known != t.ID {
			return errors.New("AliExpress a connecté un autre acheteur (« " + who + " ») que celui de « " + a.Name + " ». Rien n'a été modifié. Déconnectez-vous d'AliExpress, puis recommencez avec le bon acheteur, ou ajoutez un nouveau compte")
		}
		if t.ID != "" {
			if err := scanErr(tx.QueryRow("SELECT name FROM accounts WHERE supplier='aliexpress' AND app_id=? AND ext_id=? AND id<>? AND deleted_at=0", a.AppID, t.ID, a.ID).Scan(&other)); err != nil {
				return err
			}
			if other != "" {
				return errors.New("l'acheteur « " + who + " » est déjà relié sous le nom « " + other + " ». Rien n'a été modifié")
			}
		}
		if err := s.saveAE(tx, a.ID, t, false); err != nil {
			return err
		}
		// Sans « state », rien ne prouve que ce code vient de la demande : un nouvel acheteur reste
		// désactivé jusqu'à ce que l'administrateur ait vérifié son nom.
		_, err := tx.Exec("UPDATE accounts SET ext_id=?, ext_label=?, disabled = CASE WHEN ? THEN 1 ELSE disabled END WHERE id=?", t.ID, t.Label, state == "" && known == "", a.ID)
		return err
	})
	if err != nil {
		return nil, err
	}
	s.tokenFailed(a.ID, false)
	s.closeAlerts("reconnexion:" + itoa(a.ID) + ":")
	s.closeAlerts("echeance:" + itoa(a.ID) + ":")
	return s.Account(a.ID)
}

// --- Boutiques ---

var codeRe = regexp.MustCompile(`^[A-Z0-9]{2,8}$`)

// ShopWebhookPath est la route d'Encaisse qui reçoit les messages CJ.
const ShopWebhookPath = "/wp-json/dbg/v1/cj-webhook"

func (s *Service) cleanHook(address string) (string, error) {
	address = strings.TrimSpace(address)
	if address == "" {
		return "", nil
	}
	if !strings.Contains(address, "://") {
		address = "https://" + address
	}
	u, err := url.Parse(address)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || (u.Scheme != "https" && !(u.Scheme == "http" && s.AllowHTTPShops)) {
		return "", errors.New("adresse de boutique invalide : elle commence par https://")
	}
	if strings.Trim(u.Path, "/") == "" && u.RawQuery == "" {
		u.Path = ShopWebhookPath
	}
	return u.String(), nil
}

func (s *Service) checkLink(q store.Q, id int64, sup string) error {
	if id == 0 {
		return nil
	}
	a, err := loadAccount(q, id)
	if err != nil {
		return err
	}
	if a == nil || a.DeletedAt > 0 || a.Supplier != sup {
		return errors.New("compte fournisseur inconnu")
	}
	return nil
}

// AddShop crée une boutique, achats désactivés et CJ en mode d'essai. Le code est définitif.
func (s *Service) AddShop(code, name, address string, ae, cjID int64) (id int64, err error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if !codeRe.MatchString(code) {
		return 0, errors.New("code de boutique invalide : 2 à 8 lettres ou chiffres")
	}
	if name, err = cleanName(name); err != nil {
		return 0, err
	}
	if address, err = s.cleanHook(address); err != nil {
		return 0, err
	}
	err = s.DB.Tx(func(tx *sql.Tx) error {
		if err := errors.Join(s.checkLink(tx, ae, supplier.AliExpress), s.checkLink(tx, cjID, supplier.CJ)); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow("SELECT count(*) FROM shops WHERE code=?", code).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return errors.New("le code " + code + " est déjà pris")
		}
		res, err := tx.Exec("INSERT INTO shops(code, name, webhook_url, ae_account, cj_account, created_at) VALUES(?,?,?,?,?,?)", code, name, address, ae, cjID, s.Now().Unix())
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		return setCaps(tx, CapShop, id, shopCaps)
	})
	return id, err
}

// UpdateShop modifie une boutique. Changer de compte ne touche que les nouvelles commandes.
func (s *Service) UpdateShop(id int64, name, address string, ae, cjID int64) error {
	name, err := cleanName(name)
	if err != nil {
		return err
	}
	if address, err = s.cleanHook(address); err != nil {
		return err
	}
	return s.DB.Tx(func(tx *sql.Tx) error {
		if err := errors.Join(s.checkLink(tx, ae, supplier.AliExpress), s.checkLink(tx, cjID, supplier.CJ)); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE shops SET name=?, webhook_url=?, ae_account=?, cj_account=? WHERE id=?", name, address, ae, cjID, id)
		return err
	})
}

// SetShopModes règle les achats, le mode réel CJ et le débit du solde CJ (payType 2).
func (s *Service) SetShopModes(id int64, purchases, real, balance bool) error {
	_, err := s.DB.Exec("UPDATE shops SET purchases=?, real_mode=?, allow_balance=? WHERE id=?", purchases, real, balance, id)
	return err
}

type linkCode struct {
	URL    string `json:"u"`
	ID     string `json:"i"`
	Secret string `json:"s"`
}

// NewLink fabrique le code de liaison d'une boutique et remplace l'ancien. Il n'est montré qu'une fois.
func (s *Service) NewLink(shop int64) (string, error) {
	if s.Address() == "" {
		return "", errors.New("enregistrez d'abord l'adresse publique")
	}
	l := linkCode{URL: s.Address(), ID: "sh_" + vault.Token(12), Secret: vault.Token(32)}
	res, err := s.DB.Exec("UPDATE shops SET key_id=?, key_secret=?, key_at=? WHERE id=?", l.ID, s.Vault.Seal(label("shop", shop), l.Secret), s.Now().Unix(), shop)
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", errors.New("boutique inconnue")
	}
	raw, err := json.Marshal(l)
	if err != nil {
		return "", err
	}
	return "SH1." + base64.RawURLEncoding.EncodeToString(raw), nil
}

// RevokeLink coupe la liaison d'une boutique.
func (s *Service) RevokeLink(shop int64) error {
	_, err := s.DB.Exec("UPDATE shops SET key_id='', key_secret='', key_at=0 WHERE id=?", shop)
	return err
}

// --- État et essais ---

// StatusFor décrit à une boutique ses comptes, leur file, leurs pauses et leurs points.
func (s *Service) StatusFor(shop *Shop) (map[string]any, *Error) {
	now := s.Now()
	out := map[string]any{
		"shop":              map[string]any{"code": shop.Code, "name": shop.Name},
		"purchases_enabled": shop.Purchases, "purchases_stopped": s.Stopped(),
		"cj_sandbox": !shop.RealMode, "cj_balance_allowed": shop.AllowBalance, "time": now.Unix(),
	}
	for _, sup := range []string{supplier.AliExpress, supplier.CJ} {
		id := shop.AccountFor(sup)
		if id == 0 {
			out[sup] = nil
			continue
		}
		a, err := s.Account(id)
		if err != nil {
			return nil, s.internal(err)
		}
		if a == nil || a.DeletedAt > 0 {
			out[sup] = nil
			continue
		}
		all, own := s.queueOf(a).Len(shop.ID)
		m := map[string]any{
			"name": a.Name, "connected": a.Connected(now) && !a.Disabled && a.SuspendedAt == 0, "disabled": a.Disabled,
			"suspended": a.SuspendedAt > 0, "purchases_stopped": a.Stopped, "queue": all, "queue_shop": own, "paused_until": nil,
		}
		if t := s.PauseOf(a); !t.IsZero() {
			m["paused_until"] = t.Unix()
		}
		if sup == supplier.CJ {
			m["points"] = nil
			if a.PointsLeft >= 0 {
				m["points"] = map[string]any{"remaining": a.PointsLeft, "total": a.PointsTotal, "at": a.PointsAt}
			}
		} else if d := a.Deadline(); d > 0 {
			m["reconnect_before"] = d
		}
		out[sup] = m
	}
	return out, nil
}

// Test fait un appel sans effet avec un compte et décrit le résultat.
func (s *Service) Test(ctx context.Context, id int64) (string, error) {
	a, err := s.Account(id)
	if err != nil {
		return "", err
	}
	if a == nil || a.DeletedAt > 0 {
		return "", errors.New("compte inconnu")
	}
	req := supplier.Request{Op: "aliexpress.ds.text.search", Params: map[string]any{
		"keyWord": "lamp", "local": "fr_FR", "countryCode": "FR", "currency": "EUR", "sortBy": "orders,desc", "pageSize": 1, "pageIndex": 1,
	}}
	if a.Supplier == supplier.CJ {
		req = supplier.Request{Op: cj.OpSettings, Verb: "GET", Path: "setting/get"}
	}
	r, e := s.once(ctx, a, req)
	if e != nil {
		return "", errors.New(e.Message)
	}
	if r.Kind != supplier.OK {
		return "", errors.New("le fournisseur a refusé (" + kindName(r) + ")")
	}
	if a.Supplier == supplier.AliExpress {
		return "Connexion réussie : AliExpress répond.", nil
	}
	v, _ := supplier.Decode(r.Body)
	data := supplier.Map(v["data"])
	name := supplier.Str(data["openName"])
	if name != "" {
		_, _ = s.DB.Exec("UPDATE accounts SET ext_label=? WHERE id=?", name, a.ID)
	}
	text := "Connexion réussie : CJ répond."
	switch qps := supplier.Str(supplier.Map(data["setting"])["qpsLimit"]); qps {
	case "1", "2", "4", "6":
		_, _ = s.DB.Exec("UPDATE accounts SET level=? WHERE id=?", qps, a.ID)
		text += " Vitesse annoncée : " + qps + " requête(s) par seconde."
	}
	return text, nil
}

// Balance lit le solde CJ, en centimes de dollar.
func (s *Service) Balance(ctx context.Context, a *Account) (int64, error) {
	r, e := s.once(ctx, a, supplier.Request{Op: cj.OpBalance, Verb: "GET", Path: "shopping/pay/getBalance"})
	if e != nil {
		return 0, errors.New(e.Message)
	}
	if r.Kind != supplier.OK {
		return 0, errors.New("CJ a refusé (" + kindName(r) + ")")
	}
	v, _ := supplier.Decode(r.Body)
	cents, err := ParseAmount(supplier.Str(supplier.Map(v["data"])["amount"]))
	if err != nil {
		return 0, err
	}
	_, err = s.DB.Exec("UPDATE accounts SET balance=?, balance_at=? WHERE id=?", cents, s.Now().Unix(), a.ID)
	return cents, err
}

// once fait une lecture pour le relais lui-même, sans cache ni relance.
func (s *Service) once(ctx context.Context, a *Account, req supplier.Request) (supplier.Reply, *Error) {
	if a.SuspendedAt > 0 {
		return supplier.Reply{}, suspended(a)
	}
	c, e := s.creds(ctx, a, "")
	if e != nil {
		return supplier.Reply{}, e
	}
	return s.send(ctx, a, 0, queue.Tracking, s.Timing.ReadWait, s.Timing.ReadTimeout, req.Op, nil, func(ctx context.Context) supplier.Reply {
		return s.suppliers[a.Supplier].Call(ctx, c, req)
	})
}

// --- Tableaux ---

// CallRow est un compteur d'appels.
type CallRow struct {
	Day                       string
	Account, Shop             int64
	N, Saved, Errors, Limited int64
}

// Calls additionne les appels et ceux que le relais a évités. Sans jour : un total par jour, sur
// « days » jours. Avec un jour : le détail par compte et par boutique.
func (s *Service) Calls(day string, days int) ([]CallRow, error) {
	from, to, cols := day, day, "account_id, shop_id"
	if day == "" {
		from, to, cols = s.Now().In(s.Zone()).AddDate(0, 0, 1-days).Format("2006-01-02"), "9999", "0, 0"
	}
	rows, err := s.DB.Query(`SELECT day, `+cols+`, sum(n), sum(saved), sum(errors), sum(limited) FROM (
		SELECT day, account_id, shop_id, n, 0 AS saved, errors, limited FROM calls WHERE day BETWEEN ? AND ?
		UNION ALL SELECT day, account_id, shop_id, 0, n, 0, 0 FROM saved WHERE day BETWEEN ? AND ?)
		GROUP BY 1, 2, 3 ORDER BY 1 DESC, 4 DESC, 5 DESC`, from, to, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CallRow
	for rows.Next() {
		var c CallRow
		if err := rows.Scan(&c.Day, &c.Account, &c.Shop, &c.N, &c.Saved, &c.Errors, &c.Limited); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ErrorRow est une erreur d'appel.
type ErrorRow struct {
	At            int64
	Account, Shop int64
	Op, Code      string
}

// Errors liste les dernières erreurs.
func (s *Service) Errors(limit int) ([]ErrorRow, error) {
	rows, err := s.DB.Query("SELECT at, account_id, shop_id, op, code FROM errors ORDER BY id DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ErrorRow
	for rows.Next() {
		var e ErrorRow
		if err := rows.Scan(&e.At, &e.Account, &e.Shop, &e.Op, &e.Code); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// Counts résume ce qui demande une action.
type Counts struct{ Uncertain, Unassigned, Failed, OrdersToday, CallsToday, SavedToday int }

// Counts compte ce qui attend l'administrateur.
func (s *Service) Counts() (c Counts, err error) {
	err = s.DB.QueryRow(`SELECT (SELECT count(*) FROM orders WHERE state='incertaine'), (SELECT count(*) FROM webhooks WHERE state='unassigned'),
		(SELECT count(*) FROM webhooks WHERE state='failed'), (SELECT count(*) FROM orders WHERE day=? AND state IN ('creee','payee') AND imported=0), (SELECT COALESCE(sum(n),0) FROM calls WHERE day=?), (SELECT COALESCE(sum(n),0) FROM saved WHERE day=?)`, s.Day(), s.Day(), s.Day()).
		Scan(&c.Uncertain, &c.Unassigned, &c.Failed, &c.OrdersToday, &c.CallsToday, &c.SavedToday)
	return c, err
}
