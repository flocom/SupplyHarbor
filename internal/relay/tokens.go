package relay

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/flocom/supplyharbor/internal/aliexpress"
	"github.com/flocom/supplyharbor/internal/cj"
	"github.com/flocom/supplyharbor/internal/queue"
	"github.com/flocom/supplyharbor/internal/supplier"
)

func label(kind string, id int64) string { return kind + ":" + itoa(id) }

// creds ouvre les secrets d'un compte, jeton renouvelé si besoin. « bad » est un jeton que le
// fournisseur vient de refuser : il est remplacé, une seule fois même si dix appels le demandent.
func (s *Service) creds(ctx context.Context, a *Account, bad string) (supplier.Creds, *Error) {
	l := s.lock(a.ID)
	l.Lock()
	defer l.Unlock()
	fresh, err := s.Account(a.ID)
	if err != nil {
		return supplier.Creds{}, s.internal(err)
	}
	if fresh == nil || fresh.DeletedAt > 0 {
		return supplier.Creds{}, fail(403, "account_missing", "Ce compte fournisseur n'existe plus dans le relais.")
	}
	*a = *fresh
	if a.Supplier == supplier.CJ {
		return s.cjCreds(ctx, a, bad)
	}
	return s.aeCreds(ctx, a, bad)
}

func (s *Service) tokenFailedRecently(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return time.Since(s.tokenBad[id]) < s.Timing.TokenBackoff
}

func (s *Service) tokenFailed(id int64, failed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if failed {
		s.tokenBad[id] = time.Now()
	} else {
		delete(s.tokenBad, id)
	}
}

func (s *Service) aeCreds(ctx context.Context, a *Account, bad string) (supplier.Creds, *Error) {
	reconnect := fail(503, "account_disconnected", "Compte AliExpress « "+a.Name+" » à reconnecter dans le relais.")
	secret, err := s.Vault.Open(label("app", a.AppID), a.appSecret)
	if err != nil {
		return supplier.Creds{}, s.internal(err)
	}
	access, err := s.Vault.Open(label("access", a.ID), a.access)
	if err != nil {
		return supplier.Creds{}, s.internal(err)
	}
	c := supplier.Creds{AppKey: a.AppKey, AppSecret: secret, AccessToken: access}
	now := s.Now().Unix()
	if access == "" || a.Reconnect {
		return c, reconnect
	}
	valid := a.AccessExpires == 0 || a.AccessExpires > now
	refused := bad != "" && bad == access
	if !refused && (a.AccessExpires == 0 || a.AccessExpires-now > 30*60) {
		return c, nil
	}
	if a.Refreshable && (a.RefreshExpires == 0 || a.RefreshExpires > now) && !s.tokenFailedRecently(a.ID) {
		refresh, err := s.Vault.Open(label("refresh", a.ID), a.refresh)
		if err != nil {
			return c, s.internal(err)
		}
		var t aliexpress.Tokens
		r, e := s.send(ctx, a, 0, queue.Purchase, s.Timing.PurchaseWait, s.Timing.ReadTimeout, "/auth/token/refresh", nil, func(ctx context.Context) (r supplier.Reply) {
			t, r = s.AE.Token(ctx, c, "/auth/token/refresh", "refresh_token", refresh)
			return r
		})
		if e == nil && r.Kind == supplier.OK {
			if err := s.saveAE(s.DB, a.ID, t, true); err != nil {
				return c, s.internal(err)
			}
			s.tokenFailed(a.ID, false)
			c.AccessToken = t.Access
			return c, nil
		}
		s.tokenFailed(a.ID, true)
		if e == nil && (r.Kind == supplier.Refused || r.Kind == supplier.BadToken) {
			_, _ = s.DB.Exec("UPDATE accounts SET reconnect = 1 WHERE id = ?", a.ID)
			s.Alert("reconnexion:"+itoa(a.ID)+":"+s.Day(), "AliExpress refuse de renouveler l'accès du compte « "+a.Name+" ». Reconnectez-le dans le relais.")
			return c, reconnect
		}
	} else if refused && !a.Refreshable {
		_, _ = s.DB.Exec("UPDATE accounts SET reconnect = 1 WHERE id = ?", a.ID)
		s.Alert("reconnexion:"+itoa(a.ID)+":"+s.Day(), "AliExpress refuse l'accès du compte « "+a.Name+" ». Reconnectez-le dans le relais.")
	}
	if valid && !refused {
		return c, nil
	}
	return c, reconnect
}

type execer interface {
	Exec(string, ...any) (sql.Result, error)
}

func (s *Service) saveAE(q execer, id int64, t aliexpress.Tokens, renewal bool) error {
	unix := func(x time.Time) int64 {
		if x.IsZero() {
			return 0
		}
		return x.Unix()
	}
	// Un renouvellement ne prolonge pas la date limite : un écart de quelques secondes vient du calcul,
	// et une date qui bouge ferait repartir les alertes.
	_, err := q.Exec(`UPDATE accounts SET access_token=?, refresh_token=?, access_expires=?, refreshable=?, reconnect=0,
		refresh_expires = CASE WHEN ? AND (? = 0 OR abs(refresh_expires - ?) < 3600) THEN refresh_expires ELSE ? END WHERE id=?`,
		s.Vault.Seal(label("access", id), t.Access), s.Vault.Seal(label("refresh", id), t.Refresh), unix(t.Expires), t.Refreshable,
		renewal, unix(t.RefreshExpire), unix(t.RefreshExpire), unix(t.RefreshExpire), id)
	return err
}

func (s *Service) cjCreds(ctx context.Context, a *Account, bad string) (supplier.Creds, *Error) {
	if e := s.cjGate(a); e != nil {
		return supplier.Creds{}, e
	}
	access, err := s.Vault.Open(label("access", a.ID), a.access)
	if err != nil {
		return supplier.Creds{}, s.internal(err)
	}
	c := supplier.Creds{AccessToken: access}
	now := s.Now().Unix()
	refused := bad != "" && bad == access
	if access != "" && !refused && a.AccessExpires > now+3600 {
		return c, nil
	}
	if s.tokenFailedRecently(a.ID) {
		if access != "" && !refused && a.AccessExpires > now {
			return c, nil
		}
		return c, later("account_disconnected", "CJ vient de refuser la clé du compte « "+a.Name+" ». Nouvel essai dans quelques minutes.", s.Timing.TokenBackoff)
	}
	get := func(path, field, value string) (cj.Tokens, supplier.Reply, *Error) {
		var t cj.Tokens
		r, e := s.send(ctx, a, 0, queue.Purchase, s.Timing.PurchaseWait, s.Timing.ReadTimeout, "POST "+path, nil, func(ctx context.Context) (r supplier.Reply) {
			t, r = s.CJ.Token(ctx, path, field, value)
			return r
		})
		return t, r, e
	}
	if a.refresh != "" && a.RefreshExpires > now+60 {
		refresh, err := s.Vault.Open(label("refresh", a.ID), a.refresh)
		if err != nil {
			return c, s.internal(err)
		}
		t, r, e := get("authentication/refreshAccessToken", "refreshToken", refresh)
		// CJ rend le même jeton pendant 24 h : s'il vient d'être refusé, on repart de la clé.
		if e == nil && r.Kind == supplier.OK && !(refused && t.Access == bad) {
			return s.saveCJ(a, t)
		}
		if e == nil && r.Kind == supplier.Suspended {
			return c, suspended(a)
		}
	}
	key, err := s.Vault.Open(label("key", a.ID), a.apiKey)
	if err != nil {
		return c, s.internal(err)
	}
	t, r, e := get("authentication/getAccessToken", "apiKey", key)
	if e != nil {
		return c, e
	}
	if r.Kind != supplier.OK {
		s.tokenFailed(a.ID, true)
		if r.Kind == supplier.Suspended {
			return c, suspended(a)
		}
		return c, later("account_disconnected", "CJ n'a pas donné de jeton au compte « "+a.Name+" » (code "+r.Code+"). Vérifiez sa clé API dans le relais.", s.Timing.TokenBackoff)
	}
	c, e = s.saveCJ(a, t)
	if e == nil && refused && t.Access == bad {
		s.tokenFailed(a.ID, true) // Le même jeton encore : inutile de le redemander à chaque appel.
	}
	return c, e
}

func suspended(a *Account) *Error {
	return fail(503, "account_suspended", "Accès API CJ suspendu pour le compte « "+a.Name+" ». Réactivez-le sur la page API de CJ, puis dans le relais.")
}

func (s *Service) saveCJ(a *Account, t cj.Tokens) (supplier.Creds, *Error) {
	open := a.openID
	if open != "" && t.OpenID != "" {
		if old, err := s.Vault.Open(label("open", a.ID), open); err != nil {
			return supplier.Creds{}, s.internal(err)
		} else if old != "" && old != t.OpenID { // Ses commandes seraient suivies avec le compte d'un autre.
			s.tokenFailed(a.ID, true)
			return supplier.Creds{}, fail(503, "account_disconnected", "La clé enregistrée pour « "+a.Name+" » appartient à un autre compte CJ. Remettez une clé du compte d'origine, et ajoutez l'autre comme nouveau compte.")
		}
	}
	if t.OpenID != "" {
		open = s.Vault.Seal(label("open", a.ID), t.OpenID)
	}
	refresh := a.refresh
	if t.Refresh != "" {
		refresh = s.Vault.Seal(label("refresh", a.ID), t.Refresh)
	}
	_, err := s.DB.Exec("UPDATE accounts SET access_token=?, refresh_token=?, access_expires=?, refresh_expires=?, open_id=? WHERE id=?",
		s.Vault.Seal(label("access", a.ID), t.Access), refresh, t.Expires.Unix(), t.RefreshExpires.Unix(), open, a.ID)
	if err != nil {
		return supplier.Creds{}, s.internal(err)
	}
	s.tokenFailed(a.ID, false)
	return supplier.Creds{AccessToken: t.Access}, nil
}

// cjUser nomme une clé utilisée. Une clé remplacée compte encore 24 h : elle peut être celle d'un autre compte CJ.
const cjUser = "CASE WHEN a.key_hash = i.key_hash THEN a.name ELSE a.name || ' (ancienne clé)' END"

var errIPLimit = errors.New("limite de comptes CJ")

// cjGate applique la règle de CJ : au plus 3 comptes sur la même adresse IP en 24 h, sauf ceux
// dont la liste blanche d'IP est activée. La fenêtre est glissante, donc un peu plus stricte que
// celle de CJ. Le relais ne cherche jamais à contourner cette limite.
func (s *Service) cjGate(a *Account) *Error {
	now := s.Now()
	var names []string
	third := false
	err := s.DB.Tx(func(tx *sql.Tx) error {
		if !a.Whitelist {
			rows, err := tx.Query(`SELECT `+cjUser+` FROM cj_ip i JOIN accounts a ON a.id = i.account_id
				WHERE i.last_at > ? AND i.key_hash <> ? AND a.ip_whitelist = 0 ORDER BY i.last_at`, now.Add(-24*time.Hour).Unix(), a.keyHash)
			if err != nil {
				return err
			}
			for rows.Next() {
				var name string
				if err := rows.Scan(&name); err != nil {
					rows.Close()
					return err
				}
				names = append(names, "« "+name+" »")
			}
			if err := rows.Close(); err != nil {
				return err
			}
			if len(names) >= 3 {
				return errIPLimit
			}
			var known int
			if err := tx.QueryRow("SELECT count(*) FROM cj_ip WHERE key_hash = ? AND last_at > ?", a.keyHash, now.Add(-24*time.Hour).Unix()).Scan(&known); err != nil {
				return err
			}
			third = known == 0 && len(names) == 2
		}
		_, err := tx.Exec("INSERT INTO cj_ip(key_hash, account_id, last_at) VALUES(?,?,?) ON CONFLICT(key_hash) DO UPDATE SET account_id = excluded.account_id, last_at = excluded.last_at", a.keyHash, a.ID, now.Unix())
		return err
	})
	if errors.Is(err, errIPLimit) {
		list := names[0] + ", " + names[1] + " et " + names[2]
		return fail(403, "cj_ip_limit", "CJ accepte au plus 3 comptes par adresse IP sur 24 h. "+list+" sont déjà utilisés : le compte « "+a.Name+" » attend. Activez la liste blanche d'IP chez CJ (niveau 2 ou plus) pour l'un des comptes, puis cochez « Liste blanche activée » dans le relais.")
	}
	if err != nil {
		return s.internal(err)
	}
	if third {
		s.Alert("cj3:"+s.Day(), "3 comptes CJ sont maintenant utilisés depuis ce serveur ("+names[0]+", "+names[1]+" et « "+a.Name+" »). CJ en refuse un 4e pendant 24 h, sauf avec la liste blanche d'IP.")
	}
	return nil
}
