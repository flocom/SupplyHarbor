package relay

import (
	"context"
	"time"

	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/supplier"
)

func (s *Service) wake() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// Run fait tourner les tâches de fond jusqu'à l'arrêt.
func (s *Service) Run(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			s.job(func() { s.Upkeep(ctx) })
			_ = sleep(ctx, 6*s.Timing.Tick)
		}
	}()
	t := time.NewTicker(s.Timing.Tick)
	defer t.Stop()
	for {
		s.job(func() {
			s.deliver(ctx)
			s.sendAlerts(ctx)
		})
		select {
		case <-ctx.Done():
			<-done
			s.flushSaved()
			s.flushEvents()
			return
		case <-t.C:
		case <-s.kick:
		}
	}
}

func (s *Service) job(fn func()) {
	if s.begin() {
		defer s.work.Done()
		fn()
	}
}

// Upkeep fait une passe d'entretien.
func (s *Service) Upkeep(ctx context.Context) {
	s.flushSaved()
	s.flushEvents()
	s.orphans()
	s.lookups(ctx)
	s.watchUncertain()
	s.registerWebhooks(ctx)
	s.watchAccounts(ctx)
	hour := s.Now().UTC().Format("2006-01-02T15")
	if store.Setting(s.DB, "dernier_menage") != hour {
		s.purge()
		_ = store.SetSetting(s.DB, "dernier_menage", hour)
	}
	if s.BackupDir != "" && store.Setting(s.DB, "sauvegarde_complete") != s.Day() {
		if err := s.Backup(ctx); err != nil {
			s.Log.Error("sauvegarde", "erreur", err.Error())
			s.Alert("sauvegarde:"+s.Day(), "La sauvegarde quotidienne a échoué. Vérifiez l'espace disque du serveur.")
		}
	}
}

// Backup écrit la sauvegarde du jour (7 conservées, avec la clé : un fichier suffit pour tout restaurer).
func (s *Service) Backup(ctx context.Context) error {
	if _, err := s.DB.Backup(ctx, s.BackupDir, s.Vault.Text(), s.Now().In(s.Zone()), 7); err != nil {
		return err
	}
	return store.SetSetting(s.DB, "sauvegarde_complete", s.Day())
}

// orphans : une commande que plus personne ne suit (panne de la base, par exemple) devient
// incertaine si elle a pu partir, refusée sinon.
func (s *Service) orphans() {
	rows, err := s.DB.Query("SELECT id FROM orders WHERE state IN ('envoyee','preparee') AND updated_at < ?", s.Now().Add(-5*time.Minute).Unix())
	if err != nil {
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		s.mu.Lock()
		alive := s.flying[id]
		s.mu.Unlock()
		if !alive {
			_, _ = s.DB.Exec("UPDATE orders SET state='incertaine', code='interrompue', note='Le résultat de l''appel n''a pas pu être enregistré.', updated_at=? WHERE id=? AND state='envoyee'", s.Now().Unix(), id)
			_, _ = s.DB.Exec("UPDATE orders SET state='refusee', code='non_envoyee', note='Non envoyée.', updated_at=? WHERE id=? AND state='preparee'", s.Now().Unix(), id)
		}
	}
}

// lookups cherche chez CJ les commandes incertaines, à intervalles croissants, puis s'arrête.
func (s *Service) lookups(ctx context.Context) {
	list, err := s.Orders(Uncertain, 0, 200)
	if err != nil {
		s.internal(err)
		return
	}
	for _, o := range list {
		if !s.canLookup(o) || o.Lookups > len(s.Timing.LookupDelays) {
			continue
		}
		if o.Lookups > 0 && s.Now().Before(time.Unix(o.LookupAt, 0).Add(s.Timing.LookupDelays[o.Lookups-1])) {
			continue
		}
		s.lookup(ctx, o)
	}
}

func (s *Service) watchUncertain() {
	list, err := s.Orders(Uncertain, 0, 200)
	if err != nil {
		return
	}
	for _, o := range list {
		shop, _ := s.Shop(o.ShopID)
		s.alertUncertain(shop, o)
	}
}

// Deadline est la date limite de reconnexion d'un compte AliExpress (0 : inconnue).
func (a *Account) Deadline() int64 {
	if a.Supplier != supplier.AliExpress || a.access == "" {
		return 0
	}
	if a.Refreshable {
		return a.RefreshExpires
	}
	return a.AccessExpires
}

// watchAccounts renouvelle les jetons et surveille les échéances.
func (s *Service) watchAccounts(ctx context.Context) {
	list, err := s.Accounts("")
	if err != nil {
		s.internal(err)
		return
	}
	now := s.Now()
	for _, a := range list {
		if a.Disabled {
			continue
		}
		if a.Supplier == supplier.AliExpress {
			if a.Connected(now) && a.AccessExpires > 0 && a.AccessExpires-now.Unix() <= 30*60 {
				_, _ = s.creds(ctx, a, "")
			}
			s.watchDeadline(a, now)
			continue
		}
		s.watchIdle(a, now)
		if a.BalanceMin > 0 && a.SuspendedAt == 0 && now.Unix()-a.BalanceAt > 6*3600 {
			s.checkBalance(ctx, a)
		}
	}
}

func (s *Service) watchDeadline(a *Account, now time.Time) {
	end := a.Deadline()
	if end == 0 {
		return
	}
	left := time.Unix(end, 0).Sub(now)
	date := time.Unix(end, 0).In(s.Zone()).Format("02/01/2006 à 15:04")
	key := "echeance:" + itoa(a.ID) + ":" + itoa(end) + ":"
	if left <= 0 {
		s.Alert(key+"0", "L'autorisation AliExpress du compte « "+a.Name+" » est expirée. Reconnectez-le dans le relais.")
		return
	}
	for _, d := range []int64{1, 3, 7} {
		if left <= time.Duration(d)*24*time.Hour {
			s.Alert(key+itoa(d), "Le compte AliExpress « "+a.Name+" » doit être reconnecté avant le "+date+" (dans "+itoa(d)+" jour(s) au plus).")
			return
		}
	}
}

// LastPurchase est la date du dernier achat réel d'un compte (0 : aucun).
func (s *Service) LastPurchase(account int64) (at int64) {
	_ = s.DB.QueryRow("SELECT COALESCE(max(created_at), 0) FROM orders WHERE account_id = ? AND state IN ('creee','payee') AND sandbox = 0 AND imported = 0", account).Scan(&at)
	return at
}

func (s *Service) watchIdle(a *Account, now time.Time) {
	if a.SuspendedAt > 0 {
		return
	}
	from := max(a.CreatedAt, s.LastPurchase(a.ID))
	days := (now.Unix() - from) / (24 * 3600)
	for _, d := range []int64{27, 20} {
		if days >= d {
			s.Alert("inactif:"+itoa(a.ID)+":"+itoa(from)+":"+itoa(d), "Aucun achat connu avec le compte CJ « "+a.Name+" » depuis "+itoa(days)+" jours. CJ suspend l'accès API après 30 jours sans achat.")
			return
		}
	}
}

func (s *Service) checkBalance(ctx context.Context, a *Account) {
	cents, err := s.Balance(ctx, a)
	if err != nil {
		_, _ = s.DB.Exec("UPDATE accounts SET balance_at = ? WHERE id = ?", s.Now().Add(-5*time.Hour).Unix(), a.ID) // Nouvel essai dans une heure.
		return
	}
	if cents < a.BalanceMin {
		s.Alert("solde:"+itoa(a.ID)+":"+s.Day(), "Solde CJ bas pour « "+a.Name+" » : "+Money(cents)+" USD.")
	}
}

func (s *Service) purge() {
	now := s.Now()
	ago := func(d int) int64 { return now.AddDate(0, 0, -d).Unix() }
	steps := []struct {
		sql string
		arg any
	}{
		{"DELETE FROM nonces WHERE at < ?", now.Add(-2*clockSkew).Unix() - 60},
		{"DELETE FROM errors WHERE at < ?", ago(30)},
		{"DELETE FROM calls WHERE day < ?", now.AddDate(0, 0, -90).Format("2006-01-02")},
		{"DELETE FROM saved WHERE day < ?", now.AddDate(0, 0, -90).Format("2006-01-02")},
		{"DELETE FROM journal WHERE at < ? AND kind IN ('lecture','suivi','relais')", ago(15)},
		{"DELETE FROM journal WHERE id < (SELECT max(id) FROM journal) - ? AND kind IN ('lecture','suivi','relais')", journalMax},
		{"DELETE FROM journal WHERE at < ?", ago(90)},
		{"DELETE FROM alerts WHERE created_at < ?", ago(180)},
		{"DELETE FROM sessions WHERE created_at < ?", ago(30)},
	}
	for _, x := range steps {
		if _, err := s.DB.Exec(x.sql, x.arg); err != nil {
			s.internal(err)
		}
	}
	if err := s.purgeHooks(s.DB); err != nil {
		s.internal(err)
	}
}
