package relay

import (
	"context"
	"database/sql"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/flocom/supplyharbor/internal/supplier"
)

// Rubriques du journal.
const (
	KindRead    = "lecture"
	KindTrack   = "suivi"
	KindOrder   = "commande"
	KindMessage = "message"
	KindAlert   = "alerte"
	KindAdmin   = "admin"
	KindRelay   = "relais"
)

// Résultats d'une demande servie. Tout autre résultat est un code d'erreur.
const (
	ResultOK     = "ok"
	ResultCache  = "memoire"     // réponse déjà connue
	ResultShared = "partagee"    // même demande déjà en cours pour une autre boutique
	ResultStale  = "depannage"   // réponse ancienne, le fournisseur ne répondant pas
	ResultRepeat = "deja_passee" // achat déjà fait : la première réponse est rendue
)

const (
	journalMax    = 60000 // lignes de lecture gardées au plus
	journalBuffer = 500
)

// Event est une ligne du journal : des numéros et des codes, jamais une adresse, un nom ou un téléphone.
type Event struct {
	ID, At               int64
	Kind, Op             string
	Account, Shop, Order int64
	Item                 string // numéro de produit ou référence de commande
	Result, Level        string
	MS, Net              int64 // durée pour la boutique ; durée passée chez le fournisseur
	Tries, HTTP          int
	Text                 string
}

// Record ajoute une ligne au journal. Elle est écrite en base par paquets, pour ménager le disque.
func (s *Service) Record(e Event) {
	if e.At == 0 {
		e.At = s.Now().Unix()
	}
	s.mu.Lock()
	s.events = append(s.events, e)
	full := len(s.events) >= journalBuffer
	s.mu.Unlock()
	if full {
		s.flushEvents()
	}
}

func (s *Service) flushEvents() {
	s.mu.Lock()
	list := s.events
	s.events = nil
	s.mu.Unlock()
	if len(list) == 0 {
		return
	}
	err := s.DB.Tx(func(tx *sql.Tx) error {
		st, err := tx.Prepare("INSERT INTO journal(at, kind, op, account_id, shop_id, order_id, item, result, level, ms, net, tries, http, text) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)")
		if err != nil {
			return err
		}
		defer st.Close()
		for _, e := range list {
			if _, err := st.Exec(e.At, e.Kind, e.Op, e.Account, e.Shop, e.Order, e.Item, e.Result, e.Level, e.MS, e.Net, e.Tries, e.HTTP, e.Text); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil { // Un journal incomplet ne doit jamais gêner une boutique.
		s.Log.Error("journal", "erreur", err.Error())
	}
}

// --- Suivi d'une demande ---

type traceKey struct{}

// trace retient ce qui arrive à une demande de boutique, pour n'en écrire qu'une ligne.
type trace struct {
	op    string
	class supplier.Class
	item  string
	shop  int64
	start time.Time

	mu             sync.Mutex // une lecture partagée peut finir après le départ de la boutique
	account, order int64
	tries, http    int
	net            time.Duration
}

func traceOf(ctx context.Context) *trace {
	t, _ := ctx.Value(traceKey{}).(*trace)
	return t
}

// belongs rattache la demande à une commande et au compte qui l'a passée.
func (t *trace) belongs(order, account int64) {
	if t != nil {
		t.mu.Lock()
		t.order, t.account = order, account
		t.mu.Unlock()
	}
}

// traceCall note un appel parti chez le fournisseur : dans la demande en cours, ou à part si le
// relais l'a fait pour lui-même (jeton, solde, recherche d'une commande).
func (s *Service) traceCall(ctx context.Context, a *Account, shop int64, op string, r supplier.Reply, took time.Duration) {
	if t := traceOf(ctx); t != nil && t.op == op {
		t.mu.Lock()
		t.tries++
		t.http = r.Status
		t.net += took
		t.mu.Unlock()
		return
	}
	level := "ok"
	if r.Kind != supplier.OK {
		level = "bad"
	}
	s.Record(Event{Kind: KindRelay, Op: op, Account: a.ID, Shop: shop, Result: kindName(r), Level: level, MS: took.Milliseconds(), Net: took.Milliseconds(), Tries: 1, HTTP: r.Status})
}

// recordCall écrit la ligne d'une demande de boutique.
func (s *Service) recordCall(t *trace, ans Answer, fault *Error) {
	t.mu.Lock()
	e := Event{Kind: KindRead, Op: t.op, Account: t.account, Shop: t.shop, Order: t.order, Item: t.item, Result: ResultOK, Level: "ok", MS: time.Since(t.start).Milliseconds(), Net: t.net.Milliseconds(), Tries: t.tries, HTTP: t.http}
	t.mu.Unlock()
	switch {
	case t.op == "": // Opération interdite : son nom, écrit par la boutique, n'est pas retenu.
	case t.class == supplier.Purchase:
		if e.Order > 0 {
			return // La commande écrit elle-même ses changements.
		}
		e.Kind = KindOrder
	case t.class == supplier.Tracking:
		e.Kind = KindTrack
	}
	switch {
	case fault != nil:
		e.Result, e.Level = fault.Code, "bad"
		switch fault.Code {
		case "busy", "paused", "client_gone", "order_in_progress", "order_unknown", "purchases_disabled":
			e.Level = "warn"
		}
	case e.Kind == KindOrder:
		e.Result = ResultRepeat
	case ans.fault != "": // Le refus vaut aussi pour les boutiques qui partageaient la demande.
		e.Result, e.Level = ans.fault, "bad"
	case ans.Stale:
		e.Result, e.Level = ResultStale, "warn"
	case ans.Cached:
		e.Result = ResultCache
	case e.Tries == 0:
		e.Result = ResultShared
	}
	s.Record(e)
}

var itemRe = regexp.MustCompile(`^[A-Za-z0-9\-]{4,40}$`)

// itemOf lit le numéro du produit demandé, ou la référence d'une commande. Rien d'autre n'est retenu :
// ni les mots d'une recherche, ni une destination.
func itemOf(mod supplier.Supplier, spec supplier.Spec, r supplier.Request) string {
	switch spec.Class {
	case supplier.Purchase, supplier.Tracking:
		v := strings.TrimSpace(mod.OrderNumber(r))
		if spec.Class == supplier.Purchase {
			v = mod.Reference(r)
		}
		if len(v) <= 60 && referenceRe.MatchString(v) {
			return v
		}
		return ""
	}
	for _, k := range []string{"product_id", "productId", "pid", "vid"} {
		v := r.Query[k]
		if v == "" {
			v = supplier.Str(r.Params[k])
		}
		if itemRe.MatchString(v) {
			return v
		}
	}
	return ""
}

// --- Lecture ---

// Filter choisit des lignes du journal. Un champ vide ne filtre pas.
type Filter struct {
	Kind                 string
	Account, Shop, Order int64
	Problems             bool   // seulement ce qui n'a pas marché
	Main                 bool   // sans les lectures, les suivis ni les appels du relais
	Day                  string // AAAA-MM-JJ
	At, ID               int64  // seulement avant cette ligne
	Limit                int
}

// span rend le début et la fin d'un jour dans le fuseau du relais.
func (s *Service) span(day string) (from, to int64, ok bool) {
	d, err := time.ParseInLocation("2006-01-02", day, s.Zone())
	if err != nil {
		return 0, 0, false
	}
	return d.Unix(), d.AddDate(0, 0, 1).Unix(), true
}

// Journal lit les lignes, la plus récente d'abord.
func (s *Service) Journal(f Filter) ([]Event, error) {
	s.flushEvents()
	where, args := []string{"1"}, []any{}
	add := func(cond string, a ...any) { where, args = append(where, cond), append(args, a...) }
	if f.Kind != "" {
		add("kind = ?", f.Kind)
	}
	if f.Account > 0 {
		add("account_id = ?", f.Account)
	}
	if f.Shop > 0 {
		add("shop_id = ?", f.Shop)
	}
	if f.Order > 0 {
		add("order_id > 0 AND order_id = ?", f.Order) // la première condition sert l'index
	}
	if f.Problems {
		add("level IN ('warn','bad')")
	}
	if f.Main {
		add("kind NOT IN ('lecture','suivi','relais')")
	}
	if from, to, ok := s.span(f.Day); ok {
		add("at >= ? AND at < ?", from, to)
	}
	if f.At > 0 {
		add("(at, id) < (?, ?)", f.At, f.ID)
	}
	rows, err := s.DB.Query("SELECT id, at, kind, op, account_id, shop_id, order_id, item, result, level, ms, net, tries, http, text FROM journal WHERE "+strings.Join(where, " AND ")+" ORDER BY at DESC, id DESC LIMIT ?", append(args, f.Limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.At, &e.Kind, &e.Op, &e.Account, &e.Shop, &e.Order, &e.Item, &e.Result, &e.Level, &e.MS, &e.Net, &e.Tries, &e.HTTP, &e.Text); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// requests réunit les demandes des boutiques ; served, celles où aucun appel n'est parti.
const (
	requests = "kind IN ('lecture','suivi') AND shop_id > 0"
	served   = "result IN ('memoire','partagee','depannage')"
)

// Totals résume un jour. Une demande compte une fois, quels que soient ses essais.
type Totals struct {
	Asked, Served, Errors, Orders int64
	MS                            int64 // durée moyenne d'une réponse du fournisseur (0 : inconnue)
	Detail                        bool  // le journal couvre ce jour ; sinon, Asked et Errors comptent des appels
}

// Rate est la part des demandes servies sans appeler le fournisseur, en pour cent.
func (t Totals) Rate() int64 { return t.Served * 100 / max(1, t.Asked) }

// only limite une requête à une boutique et à un compte (0 : tous).
const only = " AND (? = 0 OR shop_id = ?) AND (? = 0 OR account_id = ?)"

// Totals additionne un jour, pour une boutique et un compte (0 : tous).
func (s *Service) Totals(day string, shop, account int64) (t Totals, err error) {
	s.flushSaved()
	s.flushEvents()
	from, to, _ := s.span(day)
	who := []any{shop, shop, account, account}
	err = s.DB.QueryRow("SELECT count(*), COALESCE(sum("+served+"),0), COALESCE(sum(level = 'bad'),0), COALESCE(sum(net) / max(sum(tries),1),0) FROM journal WHERE at >= ? AND at < ? AND "+requests+only,
		append([]any{from, to}, who...)...).Scan(&t.Asked, &t.Served, &t.Errors, &t.MS)
	if err != nil {
		return t, err
	}
	if err = s.DB.QueryRow("SELECT count(*) FROM orders WHERE day = ? AND state IN ('creee','payee') AND imported = 0"+only, append([]any{day}, who...)...).Scan(&t.Orders); err != nil {
		return t, err
	}
	if t.Detail = t.Asked > 0; t.Detail {
		return t, nil
	}
	var calls int64
	if err = s.DB.QueryRow("SELECT COALESCE(sum(n),0), COALESCE(sum(errors),0) FROM calls WHERE day = ?"+only, append([]any{day}, who...)...).Scan(&calls, &t.Errors); err != nil {
		return t, err
	}
	err = s.DB.QueryRow("SELECT COALESCE(sum(n),0) FROM saved WHERE day = ?"+only, append([]any{day}, who...)...).Scan(&t.Served)
	t.Asked = calls + t.Served
	return t, err
}

// Hour résume une heure de demandes.
type Hour struct {
	At                 int64
	Asked, Saved, Fail int64
}

// Hours découpe un jour en heures, y compris les heures vides.
func (s *Service) Hours(day string, shop, account int64) ([]Hour, error) {
	s.flushEvents()
	from, to, ok := s.span(day)
	if !ok {
		return nil, nil
	}
	out := make([]Hour, (to-from+3599)/3600) // 23 ou 25 heures les jours de changement d'heure.
	for i := range out {
		out[i].At = from + int64(i)*3600
	}
	rows, err := s.DB.Query("SELECT (at - ?) / 3600, count(*), sum("+served+"), sum(level = 'bad') FROM journal WHERE at >= ? AND at < ? AND "+requests+only+" GROUP BY 1", from, from, to, shop, shop, account, account)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		var h Hour
		if err := rows.Scan(&i, &h.Asked, &h.Saved, &h.Fail); err != nil {
			return nil, err
		}
		h.At = out[i].At
		out[i] = h
	}
	return out, rows.Err()
}

// OpRow résume une opération sur un jour : appels partis, demandes servies par le relais, durée moyenne.
type OpRow struct {
	Op                        string
	N, Saved, Errors, Limited int64
	MS                        int64 // durée moyenne d'une réponse du fournisseur (0 : inconnue)
}

// Ops détaille un jour par opération.
func (s *Service) Ops(day string) ([]OpRow, error) {
	s.flushEvents()
	from, to, ok := s.span(day)
	if !ok {
		return nil, nil
	}
	rows, err := s.DB.Query(`SELECT op, sum(n), sum(saved), sum(errors), sum(limited), CAST(sum(ms) AS INTEGER) FROM (
		SELECT op, n, 0 AS saved, errors, limited, 0 AS ms FROM calls WHERE day = ?
		UNION ALL SELECT op, 0, sum(`+served+`), 0, 0, sum(net) / max(sum(tries), 1) FROM journal WHERE at >= ? AND at < ? AND op NOT IN ('', 'pause') AND kind IN ('lecture','suivi','relais') GROUP BY op)
		GROUP BY op ORDER BY sum(n) + sum(saved) DESC, op`, day, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OpRow
	for rows.Next() {
		var o OpRow
		if err := rows.Scan(&o.Op, &o.N, &o.Saved, &o.Errors, &o.Limited, &o.MS); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// ErrorGroup réunit les erreurs identiques des fournisseurs.
type ErrorGroup struct {
	Code, Op    string
	Account     int64
	Shops       []int64 // boutiques touchées (0 : le relais lui-même)
	N           int64
	First, Last int64
}

// ErrorGroups résume les erreurs des « days » derniers jours, la plus récente d'abord.
func (s *Service) ErrorGroups(days int) ([]ErrorGroup, error) {
	rows, err := s.DB.Query("SELECT code, op, account_id, count(*), min(at), max(at), group_concat(DISTINCT shop_id) FROM errors WHERE at >= ? GROUP BY 1, 2, 3 ORDER BY 6 DESC LIMIT 100", s.Now().AddDate(0, 0, -days).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ErrorGroup
	for rows.Next() {
		var g ErrorGroup
		var shops string
		if err := rows.Scan(&g.Code, &g.Op, &g.Account, &g.N, &g.First, &g.Last, &shops); err != nil {
			return nil, err
		}
		for _, x := range strings.Split(shops, ",") {
			id, _ := strconv.ParseInt(x, 10, 64)
			g.Shops = append(g.Shops, id)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}
