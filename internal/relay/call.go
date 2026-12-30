package relay

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/flocom/supplyharbor/internal/cj"
	"github.com/flocom/supplyharbor/internal/queue"
	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/supplier"
)

// Input est une demande de boutique.
type Input struct {
	Request  supplier.Request
	Fresh    bool
	Priority string
	Meta     Meta
}

// Meta accompagne un achat.
type Meta struct {
	Total    string // montant attendu, dans la devise
	Currency string
	Order    string // numéro de commande de la boutique (facultatif)
}

// Answer est la réponse rendue à la boutique.
type Answer struct {
	Status     int
	Body       []byte
	RetryAfter int
	OrderState string
	Sandbox    bool
	Cached     bool
	fault      string // refus du fournisseur, pour le journal
	Stale      bool   // réponse ancienne, servie parce que le fournisseur bloque ou ne répond pas
}

// Call traite une demande de boutique.
func (s *Service) Call(ctx context.Context, shop *Shop, sup string, in Input) (Answer, *Error) {
	if !s.begin() {
		return Answer{}, later("stopping", "Le relais redémarre.", 10*time.Second)
	}
	defer s.work.Done()
	mod := s.suppliers[sup]
	spec, ok := mod.Lookup(in.Request.Op)
	t := &trace{shop: shop.ID, account: shop.AccountFor(sup), start: time.Now()}
	if ok {
		t.op, t.class, t.item = in.Request.Op, spec.Class, itemOf(mod, spec, in.Request)
	}
	ans, e := s.answer(context.WithValue(ctx, traceKey{}, t), shop, mod, spec, ok, in)
	s.recordCall(t, ans, e)
	return ans, e
}

func (s *Service) answer(ctx context.Context, shop *Shop, mod supplier.Supplier, spec supplier.Spec, ok bool, in Input) (Answer, *Error) {
	if !ok {
		return Answer{}, fail(403, "forbidden_operation", "Opération non autorisée par le relais : "+supplier.SafeCode(strings.ReplaceAll(in.Request.Op, " ", "_")))
	}
	switch in.Priority {
	case "", "normal", "customer":
	default:
		return Answer{}, fail(400, "bad_request", "Priorité inconnue : « customer » ou « normal ».")
	}
	switch spec.Class {
	case supplier.Purchase:
		return s.purchase(ctx, shop, mod, in)
	case supplier.Tracking:
		return s.track(ctx, shop, mod, in)
	}
	a, e := s.current(shop, mod.ID())
	if e != nil {
		return Answer{}, e
	}
	if a.Disabled {
		return Answer{}, fail(403, "account_disabled", "Le compte « "+a.Name+" » est désactivé dans le relais.")
	}
	ans, e := s.read(ctx, a, shop.ID, mod, spec, in)
	if in.Request.Op == cj.OpSettings {
		ans.Body = withoutOpenID(ans.Body)
	}
	return ans, e
}

// withoutOpenID retire l'openId des réglages CJ : il sert à signer les webhooks du compte, et une
// boutique qui le connaîtrait pourrait en fabriquer de faux pour les autres.
func withoutOpenID(body []byte) []byte {
	v, ok := supplier.Decode(body)
	if !ok {
		return body
	}
	d, ok := v["data"].(map[string]any)
	if !ok {
		return body
	}
	delete(d, "openId")
	return supplier.Encode(v)
}

// current est le compte actuel de la boutique.
func (s *Service) current(shop *Shop, sup string) (*Account, *Error) {
	a, err := s.Account(shop.AccountFor(sup))
	if err != nil {
		return nil, s.internal(err)
	}
	if a == nil || a.DeletedAt > 0 {
		return nil, fail(403, "no_account", "Aucun compte de ce fournisseur n'est relié à cette boutique dans le relais.")
	}
	return a, nil
}

func prioOf(c supplier.Class, wanted string) queue.Prio {
	switch {
	case c == supplier.Purchase:
		return queue.Purchase
	case c == supplier.Tracking:
		return queue.Tracking
	case wanted == "customer":
		return queue.Customer
	case c == supplier.Freight:
		return queue.Freight
	case c == supplier.Search:
		return queue.Search
	}
	return queue.Product
}

// flight est une lecture en cours, partagée par toutes les demandes identiques.
type flight struct {
	done chan struct{}
	prio queue.Prio
	sent bool // l'appel est parti : même une demande plus urgente a intérêt à l'attendre
	ans  Answer
	err  *Error
}

// errKnown : la réponse est arrivée par une autre demande pendant l'attente dans la file.
var errKnown = fail(200, "known", "Réponse déjà en mémoire.")

var errPaused = "Lectures en pause : le fournisseur a bloqué trop d'appels de suite."

// read économise les appels : réponse en mémoire, fusion des lectures identiques, puis appel avec
// relances. Si le fournisseur bloque ou ne répond pas, une réponse récente dépanne la boutique.
func (s *Service) read(ctx context.Context, a *Account, shop int64, mod supplier.Supplier, spec supplier.Spec, in Input) (Answer, *Error) {
	if a.SuspendedAt > 0 {
		return Answer{}, suspended(a)
	}
	began := s.cache.mark()
	key := itoa(a.ID) + "|" + in.Request.Op + "|" + string(supplier.Encode([]any{in.Request.Query, in.Request.Params}))
	if spec.TTL > 0 && !in.Fresh {
		if body, ok := s.cache.get(key, s.Now(), false); ok {
			s.save(a.ID, shop)
			return Answer{Status: 200, Body: body, Cached: true}, nil
		}
	}
	ans, e := s.share(ctx, a, shop, mod, spec, in, key, began)
	if spec.Stale > 0 && !in.Fresh && (e != nil && (e.Code == "busy" || e.Code == "paused" || e.Code == "supplier_unreachable" || e.Code == "supplier_unreadable") || e == nil && ans.RetryAfter > 0) {
		if body, ok := s.cache.get(key, s.Now(), true); ok {
			s.save(a.ID, shop)
			return Answer{Status: 200, Body: body, Cached: true, Stale: true}, nil
		}
	}
	return ans, e
}

// share fait une lecture une seule fois pour toutes les boutiques qui la demandent en même temps.
func (s *Service) share(ctx context.Context, a *Account, shop int64, mod supplier.Supplier, spec supplier.Spec, in Input, key string, began uint64) (Answer, *Error) {
	if e := s.closed(a, spec, in.Request.Op); e != nil {
		return Answer{}, e
	}
	prio := prioOf(spec.Class, in.Priority)
	if spec.Class == supplier.Action { // Une écriture n'est jamais fusionnée.
		return s.attempts(ctx, a, shop, mod, spec, in, prio, key, nil)
	}
	alone := false
	for {
		var f *flight
		s.mu.Lock()
		for _, x := range s.flights[key] {
			// Une demande au moins aussi urgente, ou déjà partie, répondra plus vite qu'un nouvel appel.
			if x.prio <= prio || x.sent && !alone {
				f = x
				break
			}
		}
		joined := f != nil
		if !joined {
			if spec.TTL > 0 && s.cache.since(key, began) { // Arrivée entre la lecture du cache et maintenant.
				s.mu.Unlock()
				if body, ok := s.cache.get(key, s.Now(), false); ok {
					s.save(a.ID, shop)
					return Answer{Status: 200, Body: body, Cached: true}, nil
				}
				began = s.cache.mark()
				continue
			}
			f = &flight{done: make(chan struct{}), prio: prio}
			s.flights[key] = append(s.flights[key], f)
			s.work.Add(1)
			// Détaché de la boutique qui a demandé en premier : d'autres attendent peut-être la réponse.
			go func() {
				defer s.work.Done()
				bg, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.Timing.ReadBudget)
				defer cancel()
				f.ans, f.err = s.attempts(bg, a, shop, mod, spec, in, prio, key, f)
				s.land(key, f)
			}()
		}
		s.mu.Unlock()
		var patience <-chan time.Time
		if f.prio > prio { // Moins urgente que la nôtre : si elle doit recommencer, on ne l'attend pas.
			t := time.NewTimer(s.Timing.CustomerWait)
			defer t.Stop()
			patience = t.C
		}
		select {
		case <-f.done:
		case <-patience:
			alone = true
			continue
		case <-ctx.Done():
			return Answer{}, s.internal(ctx.Err())
		}
		if joined && f.prio < prio && f.err != nil && f.err.Code == "busy" {
			continue // Un client pressé abandonne plus tôt : nous pouvons attendre davantage.
		}
		if joined {
			s.save(a.ID, shop)
		}
		return f.ans, f.err
	}
}

// land termine une lecture partagée.
func (s *Service) land(key string, f *flight) {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := slices.DeleteFunc(s.flights[key], func(x *flight) bool { return x == f })
	if len(list) == 0 {
		delete(s.flights, key)
	} else {
		s.flights[key] = list
	}
	close(f.done)
}

// ahead rend une lecture identique dont l'appel est déjà parti ; sinon, il marque la nôtre partie.
func (s *Service) ahead(key string, f *flight) *flight {
	if f == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.flights[key] {
		if x != f && x.sent {
			return x
		}
	}
	f.sent = true
	return nil
}

// waiting : notre appel est à refaire, peut-être bien plus tard. Les demandes urgentes ne l'attendent plus.
func (s *Service) waiting(f *flight) {
	if f != nil {
		s.mu.Lock()
		f.sent = false
		s.mu.Unlock()
	}
}

// closed dit pourquoi il est inutile d'appeler : lectures en pause, ou points CJ épuisés.
func (s *Service) closed(a *Account, spec supplier.Spec, op string) *Error {
	if spec.Class == supplier.Tracking {
		return nil
	}
	if left := s.paused(a); left > 0 {
		return later("paused", errPaused, left)
	}
	s.mu.Lock()
	left := s.dry[itoa(a.ID)+"|"+op].Sub(s.Now())
	s.mu.Unlock()
	if left > 0 {
		return later("paused", "Le compte CJ « "+a.Name+" » n'a plus assez de points pour cette opération.", left)
	}
	return nil
}

func (s *Service) attempts(ctx context.Context, a *Account, shop int64, mod supplier.Supplier, spec supplier.Spec, in Input, prio queue.Prio, key string, f *flight) (Answer, *Error) {
	wait := s.Timing.ReadWait
	if prio == queue.Customer {
		wait = s.Timing.CustomerWait
	}
	started := s.cache.mark()
	// Pendant l'attente, une autre demande a pu apporter la réponse, ou le fournisseur tout bloquer.
	var other *flight
	before := func() *Error {
		if e := s.closed(a, spec, in.Request.Op); e != nil {
			return e
		}
		// Dans cet ordre : une lecture range sa réponse avant de disparaître de la liste.
		if other = s.ahead(key, f); other != nil || spec.TTL > 0 && s.cache.since(key, started) {
			return errKnown
		}
		return nil
	}
	limits, cuts, bad := 0, 0, ""
	for {
		c, e := s.creds(ctx, a, bad)
		if e != nil {
			return Answer{}, e
		}
		r, e := s.send(ctx, a, shop, prio, wait, s.Timing.ReadTimeout, in.Request.Op, before, func(ctx context.Context) supplier.Reply {
			return mod.Call(ctx, c, in.Request)
		})
		if e == errKnown && other != nil {
			select {
			case <-other.done:
			case <-ctx.Done():
				return Answer{}, later("busy", "Trop de demandes en attente pour ce compte.", 10*time.Second)
			}
			if other.err == nil {
				s.save(a.ID, shop)
				return other.ans, nil
			}
			other = nil
			continue
		}
		if e == errKnown {
			if body, ok := s.cache.get(key, s.Now(), false); ok {
				s.save(a.ID, shop)
				return Answer{Status: 200, Body: body, Cached: true}, nil
			}
			started = s.cache.mark() // Effacée entre-temps, faute de place.
			s.waiting(f)
			continue
		}
		if e != nil {
			return Answer{}, e
		}
		if r.Kind != supplier.OK {
			s.waiting(f)
		}
		pass := Answer{Status: r.Status, Body: r.Body}
		if r.Kind != supplier.OK {
			pass.fault = kindName(r)
		}
		switch r.Kind {
		case supplier.OK:
			if spec.TTL > 0 && mod.Cacheable(in.Request, r) {
				s.cache.put(key, r.Body, s.Now(), spec.TTL, spec.Stale)
			}
			return pass, nil
		case supplier.Limited:
			limits++
			if limits > len(s.Timing.LimitDelays) {
				if a.Supplier == supplier.AliExpress {
					pass.RetryAfter = int(s.pause(a) / time.Second)
				} else {
					pass.RetryAfter = 10
				}
				return pass, nil
			}
			d := s.Timing.LimitDelays[limits-1]
			s.queueOf(a).Block(d) // Le blocage vaut pour toute la file.
			if err := sleep(ctx, d+s.jitter()); err != nil {
				return pass, nil
			}
			continue
		case supplier.BadToken:
			if bad == "" {
				bad = c.AccessToken
				continue
			}
			return pass, nil
		case supplier.NoPoints:
			s.mu.Lock()
			s.dry[itoa(a.ID)+"|"+in.Request.Op] = s.Now().Add(s.Timing.DryPause) // Les autres opérations coûtent peut-être moins.
			s.mu.Unlock()
			pass.RetryAfter = 600
			return pass, nil
		case supplier.Temporary, supplier.Cut, supplier.NotSent:
			if spec.Class != supplier.Action && cuts < len(s.Timing.RetryDelays) {
				if err := sleep(ctx, s.Timing.RetryDelays[cuts]+s.jitter()); err == nil {
					cuts++
					continue
				}
			}
			// Une erreur en JSON avec un statut normal reste lisible par Encaisse : on la rend telle quelle.
			if r.Kind == supplier.Temporary && r.Status < 500 {
				return pass, nil
			}
			return Answer{}, later("supplier_unreachable", "Le fournisseur ne répond pas correctement ("+kindName(r)+").", time.Minute)
		case supplier.Unreadable:
			return Answer{}, later("supplier_unreadable", "Réponse illisible du fournisseur ("+r.Code+").", time.Minute)
		}
		return pass, nil
	}
}

// paused est la durée restante de la pause des lectures.
func (s *Service) paused(a *Account) time.Duration {
	var until int64
	if err := s.DB.QueryRow("SELECT until_at FROM pauses WHERE scope = ?", a.scope()).Scan(&until); err != nil {
		return 0
	}
	return max(0, time.Unix(until, 0).Sub(s.Now()))
}

// pause arrête les lectures : 15 minutes, puis le double à chaque récidive, 6 heures au plus.
func (s *Service) pause(a *Account) time.Duration {
	now, d := s.Now(), s.Timing.PauseBase
	n, fresh := 1, true
	err := s.DB.Tx(func(tx *sql.Tx) error {
		var until int64
		var last int
		err := scanErr(tx.QueryRow("SELECT until_at, n FROM pauses WHERE scope = ?", a.scope()).Scan(&until, &last))
		if err != nil {
			return err
		}
		if until > now.Unix() { // Une autre demande vient de la poser : pas de double peine.
			d = time.Unix(until, 0).Sub(now)
			n, fresh = last, false
			return nil
		}
		if last > 0 && time.Unix(until, 0).Add(s.Timing.PauseMemory).After(now) {
			n = last + 1
		}
		d = time.Duration(math.Min(float64(s.Timing.PauseMax), float64(s.Timing.PauseBase)*math.Pow(2, float64(min(n, 12)-1))))
		_, err = tx.Exec("INSERT INTO pauses(scope, until_at, n) VALUES(?,?,?) ON CONFLICT(scope) DO UPDATE SET until_at=excluded.until_at, n=excluded.n", a.scope(), now.Add(d).Unix(), n)
		return err
	})
	if err != nil {
		s.Log.Error("pause", "erreur", err.Error())
	}
	if fresh {
		s.Record(Event{Kind: KindRelay, Op: "pause", Account: a.ID, Level: "warn", Text: minutes(d)})
	}
	if n >= 3 {
		s.Alert("pause:"+a.scope()+":"+s.Day(), "AliExpress bloque trop d'appels de l'application « "+a.AppName+" » : lectures en pause pendant "+minutes(d)+". Les achats et le suivi continuent.")
	}
	return d
}

func minutes(d time.Duration) string {
	m := int(math.Ceil(d.Minutes()))
	if m >= 120 {
		return strconv.Itoa(m/60) + " heures"
	}
	return strconv.Itoa(m) + " minutes"
}

// Pauses liste les pauses en cours (portée → fin).
func (s *Service) Pauses() map[string]time.Time {
	out := map[string]time.Time{}
	rows, err := s.DB.Query("SELECT scope, until_at FROM pauses WHERE until_at > ?", s.Now().Unix())
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		var u int64
		if rows.Scan(&k, &u) == nil {
			out[k] = time.Unix(u, 0)
		}
	}
	return out
}

// ClearPause lève une pause à la main.
func (s *Service) ClearPause(a *Account) error {
	_, err := s.DB.Exec("DELETE FROM pauses WHERE scope = ?", a.scope())
	return err
}

// PauseOf est la fin de la pause d'un compte (zéro : aucune).
func (s *Service) PauseOf(a *Account) time.Time {
	if d := s.paused(a); d > 0 {
		return s.Now().Add(d)
	}
	return time.Time{}
}

// track lit une commande, avec le compte qui l'a passée et seulement pour la boutique qui la possède.
func (s *Service) track(ctx context.Context, shop *Shop, mod supplier.Supplier, in Input) (Answer, *Error) {
	unknown := fail(404, "order_unknown", "Cette commande n'appartient pas à cette boutique, ou le relais ne la connaît pas. Une commande passée avant le relais s'importe dans l'administration.")
	asked := strings.TrimSpace(mod.OrderNumber(in.Request))
	if asked == "" {
		return Answer{}, fail(400, "bad_request", "Numéro de commande manquant.")
	}
	o, err := loadOrder(s.DB, "shop_id = ? AND supplier = ? AND reference = ?", shop.ID, mod.ID(), asked)
	if err == nil && o == nil {
		o, err = loadOrder(s.DB, "shop_id = ? AND supplier = ? AND id = (SELECT order_id FROM order_numbers WHERE supplier = ? AND number = ?)", shop.ID, mod.ID(), mod.ID(), asked)
	}
	if err != nil {
		return Answer{}, s.internal(err)
	}
	if o == nil || o.State == Refused || o.State == Prepared {
		return Answer{}, unknown
	}
	if o.State == Uncertain || o.State == Sent {
		if o.State == Uncertain && s.canLookup(o) {
			s.lookup(ctx, o)
			if o, err = s.Order(o.ID); err != nil {
				return Answer{}, s.internal(err)
			}
		}
		if o.State != Created && o.State != Paid {
			return Answer{}, uncertain(o)
		}
	}
	traceOf(ctx).belongs(o.ID, o.AccountID)
	a, err := s.Account(o.AccountID)
	if err != nil {
		return Answer{}, s.internal(err)
	}
	if a == nil || a.DeletedAt > 0 {
		return Answer{}, fail(403, "account_missing", "Le compte qui a passé cette commande a été supprimé du relais.")
	}
	// La boutique a pu demander par référence. Une référence peut ressembler au numéro d'une autre
	// boutique : seul un numéro enregistré pour CETTE commande part chez le fournisseur.
	number := asked
	if !contains(o.Numbers, asked) {
		if len(o.Numbers) == 0 {
			return Answer{}, unknown
		}
		number = o.Numbers[0]
	}
	in.Request = mod.WithOrderNumber(in.Request, number)
	spec, _ := mod.Lookup(in.Request.Op)
	ans, e := s.read(ctx, a, shop.ID, mod, spec, in)
	if e != nil {
		return ans, e
	}
	if info, ok := mod.ReadOrder(ans.Body); ok {
		s.learn(o, info)
	}
	ans.Body = rename(ans.Body, o.SentReference, o.Reference)
	ans.OrderState = o.State
	ans.Sandbox = o.Sandbox
	return ans, nil
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// learn retient l'état et le suivi lus chez le fournisseur.
func (s *Service) learn(o *Order, info supplier.OrderInfo) {
	if err := learn(s.DB, s.Now().Unix(), o, info); err != nil {
		s.Log.Error("commande", "erreur", err.Error())
	}
}

func learn(q store.Q, now int64, o *Order, info supplier.OrderInfo) error {
	if o.State == Created && info.Paid {
		o.State = Paid
	}
	_, err := q.Exec(`UPDATE orders SET supplier_status = CASE WHEN ? = '' THEN supplier_status ELSE ? END, tracking = CASE WHEN ? = '' THEN tracking ELSE ? END,
		final = max(final, ?), state = CASE WHEN state = 'creee' AND ? THEN 'payee' ELSE state END, updated_at = ? WHERE id = ?`,
		info.Status, info.Status, info.Tracking, info.Tracking, info.Final, info.Paid, now, o.ID)
	return err
}

// rename remplace la référence préfixée par celle de la boutique dans les textes d'un JSON,
// sans toucher au reste : les autres octets sont rendus tels quels.
func rename(body []byte, from, to string) []byte {
	if from == to || from == "" || !bytes.Contains(body, []byte(from[:1])) {
		return body
	}
	var out bytes.Buffer
	for i := 0; i < len(body); {
		if body[i] != '"' {
			j := bytes.IndexByte(body[i:], '"')
			if j < 0 {
				j = len(body) - i
			}
			out.Write(body[i : i+j])
			i += j
			continue
		}
		j := i + 1
		for j < len(body) && body[j] != '"' {
			if body[j] == '\\' {
				j++
			}
			j++
		}
		j = min(j+1, len(body))
		raw := body[i:j]
		var text string
		if json.Unmarshal(raw, &text) == nil && strings.Contains(text, from) {
			raw = supplier.Encode(strings.ReplaceAll(text, from, to))
		}
		out.Write(raw)
		i = j
	}
	return out.Bytes()
}

// ParseAmount lit un montant positif et le rend en centimes, arrondi au centime supérieur.
func ParseAmount(text string) (int64, error) {
	text = strings.TrimSpace(text)
	whole, frac, _ := strings.Cut(text, ".")
	if whole == "" || len(whole) > 9 || len(frac) > 12 || strings.Trim(whole+frac, "0123456789") != "" {
		return 0, errors.New("montant illisible")
	}
	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, err
	}
	up := len(frac) > 2 && strings.Trim(frac[2:], "0") != ""
	cents, err := strconv.ParseInt((frac + "00")[:2], 10, 64)
	if err != nil {
		return 0, err
	}
	total := w*100 + cents
	if up {
		total++
	}
	return total, nil
}
