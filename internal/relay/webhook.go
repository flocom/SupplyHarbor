package relay

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/flocom/supplyharbor/internal/cj"
	"github.com/flocom/supplyharbor/internal/queue"
	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/supplier"
	"github.com/flocom/supplyharbor/internal/vault"
)

// États d'un webhook.
const (
	HookPending    = "pending"
	HookDelivered  = "delivered"
	HookFailed     = "failed"
	HookUnassigned = "unassigned"
	HookIgnored    = "ignored"
	HookExpired    = "expired"
)

// Webhook est un message de CJ à transmettre.
type Webhook struct {
	ID, AccountID, ShopID, OrderID int64
	Type, State                    string
	Number, Reference              string
	Attempts                       int
	NextAt, CreatedAt, DoneAt      int64
	LastError                      string
	HasPayload                     bool
}

const hookCols = "id, account_id, shop_id, order_id, type, state, order_number, reference, attempts, next_at, created_at, done_at, last_error, payload IS NOT NULL FROM webhooks"

func scanHook(r scanner) (*Webhook, error) {
	w := &Webhook{}
	err := r.Scan(&w.ID, &w.AccountID, &w.ShopID, &w.OrderID, &w.Type, &w.State, &w.Number, &w.Reference, &w.Attempts, &w.NextAt, &w.CreatedAt, &w.DoneAt, &w.LastError, &w.HasPayload)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return w, nil
}

// Webhooks liste les webhooks d'un état (” : tous sauf les ignorés), les plus récents d'abord.
func (s *Service) Webhooks(state string, limit int) ([]*Webhook, error) {
	rows, err := s.DB.Query("SELECT "+hookCols+" WHERE (state = ? OR (? = '' AND state <> 'ignored')) ORDER BY id DESC LIMIT ?", state, state, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Webhook
	for rows.Next() {
		w, err := scanHook(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

type message struct {
	doc     map[string]any
	params  map[string]any
	kind    string
	numbers []string // numéros CJ
	refs    []string // références envoyées par le relais
	splits  []string // nouveaux numéros après un découpage par CJ
	status  string
	track   string
	arrived bool
}

func readMessage(body []byte) (message, bool) {
	doc, ok := supplier.Decode(body)
	if !ok {
		return message{}, false
	}
	m := message{doc: doc, params: supplier.Map(doc["params"]), kind: strings.ToUpper(supplier.SafeCode(supplier.Str(doc["type"])))}
	add := func(l *[]string, v any, limit int) {
		if t := supplier.Str(v); t != "" && len(t) <= limit && !contains(*l, t) {
			*l = append(*l, t)
		}
	}
	for _, k := range []string{"cjOrderId", "orderId", "originalOrderId"} {
		add(&m.numbers, m.params[k], 200)
	}
	add(&m.refs, m.params["orderNumber"], 200)
	if l, ok := m.params["storeOrderNumbers"].([]any); ok {
		for _, v := range l {
			add(&m.refs, v, 200)
		}
	}
	if l, ok := m.params["splitOrderList"].([]any); ok {
		for _, v := range l {
			add(&m.splits, supplier.Map(v)["orderCode"], 64)
		}
	}
	if m.kind == "ORDER" {
		m.status = strings.ToUpper(supplier.SafeCode(supplier.Str(m.params["orderStatus"])))
	}
	for _, k := range []string{"trackingNumber", "trackNumber"} {
		if t := supplier.SafeCode(strings.ReplaceAll(supplier.Str(m.params[k]), " ", "")); t != "" {
			m.track = t
		}
	}
	m.arrived = supplier.Str(m.params["trackingStatus"]) == "12"
	return m, true
}

// ReceiveCJ traite un webhook de CJ et rend le statut HTTP à répondre. Tout se passe en base :
// la réponse part bien avant les 3 secondes accordées par CJ.
func (s *Service) ReceiveCJ(token, sign string, body []byte) int {
	if !s.begin() {
		return http.StatusServiceUnavailable
	}
	defer s.work.Done()
	if !keyRe.MatchString(token) {
		return http.StatusNotFound
	}
	a, err := scanAccount(s.DB.QueryRow("SELECT "+accountCols+" WHERE a.webhook_token = ? AND a.supplier = 'cj'", token))
	if errors.Is(err, sql.ErrNoRows) {
		return http.StatusNotFound
	}
	if err != nil {
		s.internal(err)
		return http.StatusServiceUnavailable
	}
	if sign == "" {
		s.mu.Lock()
		grace := s.hooking[a.ID]
		s.mu.Unlock()
		if s.Now().Before(grace) { // CJ vérifie que l'adresse répond pendant son enregistrement.
			return http.StatusOK
		}
		return http.StatusUnauthorized
	}
	open, err := s.Vault.Open(label("open", a.ID), a.openID)
	if err != nil || open == "" || !hmac.Equal([]byte(cj.Sign(body, open)), []byte(sign)) {
		s.Log.Warn("webhook refusé : signature", "compte", a.ID)
		return http.StatusUnauthorized
	}
	m, ok := readMessage(body)
	if !ok {
		s.Log.Warn("webhook illisible", "compte", a.ID)
		return http.StatusOK
	}
	// L'identifiant n'est jamais tronqué : deux messages différents seraient pris pour un doublon.
	id := supplier.Str(m.doc["messageId"])
	if !keyRe.MatchString(id) {
		from := []byte(id)
		if id == "" {
			from = body
		}
		h := sha256.Sum256(from)
		id = "sha-" + hex.EncodeToString(h[:16])
	}
	var notes [][2]string
	var closed []string
	day := s.Day() // Lit la base : jamais pendant une transaction.
	err = s.DB.Tx(func(tx *sql.Tx) error {
		notes, closed = nil, nil
		return s.file(tx, a, m, id, day, &notes, &closed)
	})
	if err != nil {
		s.internal(err)
		return http.StatusServiceUnavailable // CJ réessaiera peut-être : rien n'a été enregistré.
	}
	for _, n := range notes {
		s.Alert(n[0], n[1])
	}
	for _, n := range closed {
		s.closeAlerts(n)
	}
	s.wake()
	return http.StatusOK
}

// plainRef ne garde qu'un vrai numéro. CJ peut mettre un nom de client dans ces champs : il ne doit
// pas entrer en clair dans la base.
func plainRef(v string) string {
	if len(v) <= 100 && referenceRe.MatchString(v) && strings.ContainsAny(v, "0123456789") {
		return v
	}
	return ""
}

// file enregistre un message, une fois par boutique concernée.
func (s *Service) file(tx *sql.Tx, a *Account, m message, id, day string, notes *[][2]string, closed *[]string) error {
	now := s.Now().Unix()
	insert := func(suffix, state string, shop, order int64, payload []byte, number, ref string) (bool, error) {
		var sealed any
		if payload != nil {
			sealed = s.Vault.SealBytes("webhook", payload)
		}
		res, err := tx.Exec(`INSERT OR IGNORE INTO webhooks(account_id, message_id, type, shop_id, order_id, state, payload, order_number, reference, next_at, created_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?)`, a.ID, id+suffix, m.kind, shop, order, state, sealed, plainRef(number), plainRef(ref), now, now)
		if err != nil {
			return false, err
		}
		n, _ := res.RowsAffected()
		return n > 0, nil
	}
	first := func(l []string) string {
		if len(l) > 0 {
			return l[0]
		}
		return ""
	}
	switch m.kind {
	case "ORDER", "LOGISTIC", "LOGISTICS", "ORDERSPLIT":
	default:
		_, err := insert("", HookIgnored, 0, 0, nil, "", "")
		return err
	}
	var seen int
	if err := tx.QueryRow("SELECT count(*) FROM webhooks WHERE account_id = ? AND message_id = ?", a.ID, id).Scan(&seen); err != nil {
		return err
	}
	if seen > 0 {
		return nil
	}

	// Le numéro CJ d'abord, puis nos références préfixées. Toujours avec le compte qui a reçu le message.
	var orders []*Order
	have := map[int64]bool{}
	take := func(o *Order, err error) error {
		if err == nil && o != nil && o.AccountID == a.ID && !have[o.ID] {
			have[o.ID] = true
			orders = append(orders, o)
		}
		return err
	}
	for _, n := range m.numbers {
		if err := take(loadOrder(tx, "supplier = 'cj' AND id = (SELECT order_id FROM order_numbers WHERE supplier = 'cj' AND number = ?)", n)); err != nil {
			return err
		}
	}
	byNumber := len(orders)
	for _, r := range m.refs { // Une référence importée n'a pas de préfixe : elle ne désigne aucune boutique à coup sûr.
		if err := take(loadOrder(tx, "supplier = 'cj' AND sent_reference = ? AND account_id = ? AND imported = 0", r, a.ID)); err != nil {
			return err
		}
	}
	if len(orders) == 0 {
		payload := supplier.Copy(m.doc)
		delete(payload, "openId")
		added, err := insert("", HookUnassigned, 0, 0, supplier.Encode(payload), first(m.numbers), first(m.refs))
		if added {
			*notes = append(*notes, [2]string{"attribuer:" + itoa(a.ID) + ":" + day, "Un message CJ du compte « " + a.Name + " » ne correspond à aucune boutique. Attribuez-le dans « Webhooks »."})
		}
		return err
	}

	paid, final := cj.Status(m.status)
	for i, o := range orders {
		// Un seul numéro et une seule commande : ce numéro est bien le sien.
		var aliases []string
		if m.kind == "ORDERSPLIT" && i < byNumber {
			aliases = m.splits
		} else if len(orders) == 1 && m.kind == "ORDER" {
			aliases = m.numbers
		}
		for _, n := range aliases {
			if !numberRe.MatchString(n) {
				continue
			}
			if _, err := tx.Exec("INSERT OR IGNORE INTO order_numbers(supplier, number, order_id) VALUES('cj',?,?)", n, o.ID); err != nil {
				return err
			}
		}
		var known int
		if err := tx.QueryRow("SELECT count(*) FROM order_numbers WHERE order_id = ?", o.ID).Scan(&known); err != nil {
			return err
		}
		if (o.State == Uncertain || o.State == Refused) && m.kind == "ORDER" && len(aliases) > 0 && known > 0 { // Sans numéro, le suivi serait impossible.
			was := o.State
			o.State = Created
			if _, err := tx.Exec("UPDATE orders SET state='creee', note='Confirmée par un message de CJ.', updated_at=? WHERE id=?", now, o.ID); err != nil {
				return err
			}
			*closed = append(*closed, "incertaine:"+itoa(o.ID)+":")
			if was == Refused {
				*notes = append(*notes, [2]string{"retrouvee:" + itoa(o.ID), "CJ annonce la commande " + o.Reference + ", que le relais croyait refusée. Elle est maintenant marquée « créée » : vérifiez qu'elle n'a pas été passée deux fois."})
			}
		}
		if err := learn(tx, now, o, supplier.OrderInfo{Status: m.status, Tracking: m.track, Paid: paid, Final: final || m.arrived}); err != nil {
			return err
		}
	}

	shops := map[int64][]*Order{}
	var ids []int64
	for _, o := range orders {
		if shops[o.ShopID] == nil {
			ids = append(ids, o.ShopID)
		}
		shops[o.ShopID] = append(shops[o.ShopID], o)
	}
	for i, shop := range ids {
		suffix := ""
		if i > 0 {
			suffix = "#" + itoa(shop)
		}
		o := shops[shop][0]
		if _, err := insert(suffix, HookPending, shop, o.ID, m.forShop(shops[shop], len(ids) > 1), first(m.numbers), o.Reference); err != nil {
			return err
		}
	}
	return nil
}

// forShop prépare le message d'une boutique : ses références d'origine, sans l'openId (il sert à
// signer) ni les références d'une autre boutique.
func (m message) forShop(orders []*Order, mixed bool) []byte {
	doc, params := supplier.Copy(m.doc), supplier.Copy(m.params)
	delete(doc, "openId")
	back := func(v any) (string, bool) {
		for _, o := range orders {
			if supplier.Str(v) == o.SentReference {
				return o.Reference, true
			}
		}
		return "", false
	}
	if t, ok := back(params["orderNumber"]); ok {
		params["orderNumber"] = t
	}
	if l, ok := params["storeOrderNumbers"].([]any); ok {
		own := []any{}
		for _, v := range l {
			if t, ok := back(v); ok {
				own = append(own, t)
			} else if !mixed {
				own = append(own, v)
			}
		}
		params["storeOrderNumbers"] = own
	}
	if mixed { // Message commun à plusieurs boutiques : seuls les champs connus passent, et les numéros de la boutique.
		kept := map[string]any{}
		for _, k := range []string{"orderStatus", "trackNumber", "trackingNumber", "trackingStatus", "trackingUrl", "logisticName", "storeOrderNumbers"} {
			if v, ok := params[k]; ok {
				kept[k] = v
			}
		}
		if _, ok := back(m.params["orderNumber"]); ok {
			kept["orderNumber"] = params["orderNumber"]
		}
		for _, k := range []string{"cjOrderId", "orderId", "originalOrderId"} {
			for _, o := range orders {
				if v := supplier.Str(params[k]); v != "" && contains(o.Numbers, v) {
					kept[k] = params[k]
				}
			}
		}
		params = kept
	}
	doc["params"] = params
	return supplier.Encode(doc)
}

// Assign attribue un message à une boutique, et retient la commande pour les messages suivants.
func (s *Service) Assign(id, shopID int64) error {
	w, err := scanHook(s.DB.QueryRow("SELECT "+hookCols+" WHERE id = ?", id))
	if err != nil {
		return err
	}
	if w == nil || w.State != HookUnassigned || !w.HasPayload {
		return errors.New("ce message n'est plus à attribuer")
	}
	shop, err := s.Shop(shopID)
	if err != nil {
		return err
	}
	if shop == nil {
		return errors.New("boutique inconnue")
	}
	if w.Number != "" {
		ref := w.Reference
		if ref == "" {
			ref = w.Number
		}
		if err := s.Import(shopID, w.AccountID, ref, w.Number); err != nil {
			return err
		}
	}
	_, err = s.DB.Exec(`UPDATE webhooks SET state='pending', shop_id=?, attempts=0, next_at=?, last_error='',
		order_id = COALESCE((SELECT order_id FROM order_numbers WHERE supplier='cj' AND number=webhooks.order_number), 0)
		WHERE state='unassigned' AND payload IS NOT NULL AND (id = ? OR (account_id = ? AND order_number <> '' AND order_number = ?))`,
		shopID, s.Now().Unix(), id, w.AccountID, w.Number)
	s.wake()
	return err
}

// Retry relance un message en échec.
func (s *Service) Retry(id int64) error {
	res, err := s.DB.Exec("UPDATE webhooks SET state='pending', attempts=0, next_at=?, last_error='' WHERE id=? AND state IN ('failed','pending') AND payload IS NOT NULL", s.Now().Unix(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errors.New("ce message ne peut plus être relancé : son contenu a été effacé")
	}
	s.wake()
	return nil
}

// Discard efface un message à la main.
func (s *Service) Discard(id int64) error {
	_, err := s.DB.Exec("UPDATE webhooks SET state='expired', payload=NULL, done_at=? WHERE id=? AND state IN ('failed','unassigned','pending')", s.Now().Unix(), id)
	return err
}

// maxHooks : boutiques servies en même temps.
const maxHooks = 24

// deliver lance les transmissions dues. Une boutique hors ligne ne retarde pas les autres.
func (s *Service) deliver(ctx context.Context) {
	// Quelques messages par boutique : une boutique hors ligne avec mille messages ne cache pas les autres.
	rows, err := s.DB.Query(`SELECT id, shop_id FROM (SELECT id, shop_id, row_number() OVER (PARTITION BY shop_id ORDER BY id) AS place
		FROM webhooks WHERE state='pending' AND next_at <= ?) WHERE place <= 20 ORDER BY id`, s.Now().Unix())
	if err != nil {
		s.Log.Error("webhooks", "erreur", err.Error())
		return
	}
	byShop := map[int64][]int64{}
	for rows.Next() {
		var id, shop int64
		if rows.Scan(&id, &shop) == nil {
			byShop[shop] = append(byShop[shop], id)
		}
	}
	rows.Close()
	for shop, ids := range byShop {
		s.mu.Lock()
		busy := s.sending[shop] || s.draining || len(s.sending) >= maxHooks
		if !busy {
			s.sending[shop] = true
			s.work.Add(1)
		}
		s.mu.Unlock()
		if busy {
			continue
		}
		go func() {
			defer s.work.Done()
			defer func() {
				s.mu.Lock()
				delete(s.sending, shop)
				s.mu.Unlock()
			}()
			for _, id := range ids {
				if ctx.Err() != nil || !s.deliverOne(ctx, shop, id) {
					return // Boutique injoignable : le reste attend le prochain passage.
				}
			}
		}()
	}
}

func (s *Service) deliverOne(ctx context.Context, shopID, id int64) bool {
	var sealed []byte
	var attempts int
	err := s.DB.QueryRow("SELECT payload, attempts FROM webhooks WHERE id=? AND state='pending' AND payload IS NOT NULL", id).Scan(&sealed, &attempts)
	if err != nil {
		return true
	}
	reason := ""
	payload, err := s.Vault.OpenBytes("webhook", sealed)
	shop, err2 := s.Shop(shopID)
	switch {
	case err != nil:
		reason = "contenu illisible"
	case err2 != nil:
		s.internal(err2)
		return false
	case shop == nil || shop.WebhookURL == "":
		reason = "la boutique n'a pas d'adresse de webhook"
	case shop.KeyID == "":
		reason = "la liaison de la boutique est révoquée"
	default:
		reason = s.post(ctx, shop, payload)
	}
	if ctx.Err() != nil && reason != "" {
		return false
	}
	now := s.Now()
	if reason == "" {
		_, err = s.DB.Exec("UPDATE webhooks SET state='delivered', payload=NULL, attempts=attempts+1, last_error='', done_at=? WHERE id=?", now.Unix(), id)
	} else if attempts < len(s.Timing.WebhookDelays) {
		_, err = s.DB.Exec("UPDATE webhooks SET attempts=attempts+1, last_error=?, next_at=? WHERE id=? AND state='pending'", reason, now.Add(s.Timing.WebhookDelays[attempts]).Unix(), id)
	} else {
		_, err = s.DB.Exec("UPDATE webhooks SET state='failed', attempts=attempts+1, last_error=? WHERE id=? AND state='pending'", reason, id)
		name := "?"
		if shop != nil {
			name = shop.Name
		}
		s.Alert("webhook:"+itoa(shopID)+":"+s.Day(), "Un message CJ n'a pas pu être transmis à « "+name+" » ("+reason+"). Relancez-le dans « Webhooks » avant 7 jours.")
	}
	if err == nil && reason != "" { // Boutique hors ligne : inutile d'essayer aussitôt chacun de ses autres messages.
		soon := now.Add(s.Timing.WebhookDelays[0]).Unix()
		_, err = s.DB.Exec("UPDATE webhooks SET next_at=? WHERE shop_id=? AND state='pending' AND next_at < ?", soon, shopID, soon)
	}
	if err != nil {
		s.internal(err)
	}
	return reason == ""
}

// post transmet un message signé ; ” : la boutique l'a accepté.
func (s *Service) post(ctx context.Context, shop *Shop, body []byte) string {
	secret, err := s.Vault.Open(label("shop", shop.ID), shop.keySecret)
	if err != nil {
		return "secret illisible"
	}
	u, err := url.Parse(shop.WebhookURL)
	if err != nil {
		return "adresse invalide"
	}
	ctx, cancel := context.WithTimeout(ctx, s.Timing.WebhookTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return "adresse invalide"
	}
	ts, nonce := itoa(s.Now().Unix()), vault.Token(18)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "SupplyHarbor")
	req.Header.Set(HeaderShop, shop.KeyID)
	req.Header.Set(HeaderTimestamp, ts)
	req.Header.Set(HeaderNonce, nonce)
	req.Header.Set(HeaderSignature, Signature(secret, ts, nonce, http.MethodPost, u.RequestURI(), body))
	res, err := s.hooks.Do(req)
	if err != nil {
		return "la boutique ne répond pas"
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return "HTTP " + itoa(int64(res.StatusCode))
	}
	return ""
}

func (s *Service) hookURL(a *Account) string {
	address := s.Address()
	if address == "" || a.WebhookToken == "" {
		return ""
	}
	return address + "/webhooks/cj/" + a.WebhookToken
}

// RegisterWebhook enregistre l'adresse du relais chez CJ pour un compte.
func (s *Service) RegisterWebhook(ctx context.Context, id int64) error {
	a, err := s.Account(id)
	if err != nil {
		return err
	}
	if a == nil || a.DeletedAt > 0 || a.Supplier != supplier.CJ {
		return errors.New("compte CJ inconnu")
	}
	if s.Address() == "" {
		return errors.New("l'adresse publique n'est pas encore enregistrée")
	}
	if a.WebhookToken == "" {
		a.WebhookToken = vault.Token(24)
		if _, err := s.DB.Exec("UPDATE accounts SET webhook_token=? WHERE id=?", a.WebhookToken, a.ID); err != nil {
			return err
		}
	}
	address := s.hookURL(a)
	grace := func() {
		s.mu.Lock()
		s.hooking[a.ID] = s.Now().Add(s.Timing.WebhookGrace)
		s.mu.Unlock()
	}
	problem := ""
	c, e := s.creds(ctx, a, "")
	if e == nil {
		var r supplier.Reply
		grace()
		r, e = s.send(ctx, a, 0, queue.Tracking, s.Timing.ReadWait, s.Timing.ReadTimeout, "POST webhook/set", nil, func(ctx context.Context) supplier.Reply {
			return s.CJ.SetWebhook(ctx, c.AccessToken, address)
		})
		if e == nil && r.Kind != supplier.OK {
			problem = "CJ a refusé l'adresse (" + kindName(r) + ")"
		}
		if e == nil && r.Kind == supplier.OK {
			grace()
		}
	}
	if e != nil {
		problem = e.Message
	}
	if problem != "" {
		_, _ = s.DB.Exec("UPDATE accounts SET webhook_error=?, webhook_at=? WHERE id=?", problem, s.Now().Unix(), a.ID)
		return errors.New(problem)
	}
	_, err = s.DB.Exec("UPDATE accounts SET webhook_url=?, webhook_error='', webhook_at=? WHERE id=?", address, s.Now().Unix(), a.ID)
	return err
}

// registerWebhooks tient à jour l'adresse des comptes CJ reliés à une boutique : premier
// enregistrement, changement d'adresse, et rappel quotidien (CJ coupe un webhook après trop d'échecs).
func (s *Service) registerWebhooks(ctx context.Context) {
	if s.Address() == "" {
		return
	}
	list, err := s.Accounts(supplier.CJ)
	if err != nil {
		s.internal(err)
		return
	}
	now := s.Now().Unix()
	for _, a := range list {
		var shops int
		if s.DB.QueryRow("SELECT count(*) FROM shops WHERE cj_account = ?", a.ID).Scan(&shops) != nil || shops == 0 {
			continue
		}
		if a.Disabled || a.SuspendedAt > 0 || a.WebhookError != "" && now-a.WebhookAt < 600 {
			continue
		}
		if a.WebhookError == "" && a.WebhookURL != "" && a.WebhookURL == s.hookURL(a) && now-a.WebhookAt < 24*3600 {
			continue
		}
		if err := s.RegisterWebhook(ctx, a.ID); err != nil {
			s.Log.Warn("webhook CJ non enregistré", "compte", a.ID)
		}
	}
}

// purgeHooks efface le contenu des messages de plus de 7 jours.
func (s *Service) purgeHooks(q store.Q) error {
	now := s.Now()
	if _, err := q.Exec("UPDATE webhooks SET state='expired', payload=NULL, done_at=? WHERE payload IS NOT NULL AND created_at < ?", now.Unix(), now.Add(-7*24*time.Hour).Unix()); err != nil {
		return err
	}
	_, err := q.Exec("DELETE FROM webhooks WHERE created_at < ?", now.Add(-90*24*time.Hour).Unix())
	return err
}
