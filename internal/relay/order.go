package relay

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/flocom/supplyharbor/internal/queue"
	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/supplier"
)

var (
	currencyRe = regexp.MustCompile(`^[A-Z]{3}$`)
	// Une référence est un numéro technique : pas d'espace, pas de phrase, donc pas de nom de client.
	referenceRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9#_./:\-]*$`)
	numberRe    = regexp.MustCompile(`^[A-Za-z0-9_\-]{4,64}$`)
)

// StopKey est le réglage de l'arrêt d'urgence global.
const StopKey = "arret_achats"

// purchase passe une commande. L'ordre des étapes compte : l'intention est écrite et validée en
// base AVANT que quoi que ce soit parte, et un appel au résultat inconnu n'est jamais renvoyé.
func (s *Service) purchase(ctx context.Context, shop *Shop, mod supplier.Supplier, in Input) (Answer, *Error) {
	ref := mod.Reference(in.Request)
	if ref == "" {
		return Answer{}, fail(400, "missing_reference", "Référence de commande manquante (out_order_id chez AliExpress, orderNumber chez CJ).")
	}
	if !referenceRe.MatchString(ref) {
		return Answer{}, fail(400, "bad_reference", "Référence de commande invalide : lettres, chiffres et # _ . / : - seulement.")
	}
	sent := shop.Code + "-" + ref
	if len(sent) > mod.MaxReference() {
		return Answer{}, fail(400, "bad_reference", "Référence de commande trop longue une fois préfixée par le code de la boutique ("+itoa(int64(mod.MaxReference()))+" caractères au plus).")
	}
	amount, err := ParseAmount(in.Meta.Total)
	cur := strings.ToUpper(strings.TrimSpace(in.Meta.Currency))
	if err != nil || amount <= 0 || !currencyRe.MatchString(cur) {
		return Answer{}, fail(400, "missing_total", "meta.expected_total (montant positif) et meta.currency (code de 3 lettres) sont obligatoires pour un achat.")
	}
	shopOrder := strings.TrimSpace(in.Meta.Order)
	if shopOrder != "" && (len(shopOrder) > 60 || !referenceRe.MatchString(shopOrder)) {
		return Answer{}, fail(400, "bad_request", "meta.order invalide.")
	}
	print := s.Vault.MAC("achat", supplier.Encode(in.Request.Params))

	// Une référence déjà connue ne dépend plus des réglages actuels : on rend son résultat.
	o, err := loadOrder(s.DB, "shop_id = ? AND supplier = ? AND reference = ?", shop.ID, mod.ID(), ref)
	if err != nil {
		return Answer{}, s.internal(err)
	}
	if o != nil && o.State == Uncertain && o.fingerprint == print && s.canLookup(o) {
		s.lookup(ctx, o)
	}
	if ans, e, done := s.known(shop, mod, ref, print); done {
		return ans, e
	}

	a, e := s.current(shop, mod.ID())
	if e != nil {
		return Answer{}, e
	}
	req, sandbox, payType, e := s.prepare(shop, mod, in.Request)
	if e != nil {
		return Answer{}, e
	}
	req = mod.WithReference(req, sent)
	// Le jeton d'abord : un compte déconnecté ne doit laisser aucune intention derrière lui.
	if e := s.mayBuy(shop, a, sandbox, payType); e != nil {
		return Answer{}, e
	}
	creds, e := s.creds(ctx, a, "")
	if e != nil {
		return Answer{}, e
	}

	id, e := s.intend(shop, a, mod, ref, sent, print, amount, cur, shopOrder, sandbox, payType)
	if e != nil {
		return Answer{}, e
	}
	if id == 0 { // Une demande identique est passée juste avant.
		if ans, e, done := s.known(shop, mod, ref, print); done {
			return ans, e
		}
		return Answer{}, later("internal", "Erreur interne du relais.", 30*time.Second)
	}
	// À partir d'ici, la boutique peut se déconnecter : l'achat va au bout et son résultat est gardé.
	bg := context.WithoutCancel(ctx)
	traceOf(ctx).belongs(id, a.ID)
	defer func() {
		s.mu.Lock()
		delete(s.flying, id)
		s.mu.Unlock()
	}()
	return s.buy(bg, shop, a, mod, creds, req, id)
}

// known répond pour une référence déjà enregistrée. done=false : aucun obstacle à un achat.
func (s *Service) known(shop *Shop, mod supplier.Supplier, ref, print string) (Answer, *Error, bool) {
	o, err := loadOrder(s.DB, "shop_id = ? AND supplier = ? AND reference = ?", shop.ID, mod.ID(), ref)
	if err != nil {
		return Answer{}, s.internal(err), true
	}
	if o == nil || o.State == Refused {
		return Answer{}, nil, false
	}
	if o.fingerprint != print && !o.Imported {
		s.Alert("conflit:"+itoa(o.ID)+":"+print[:12], "La boutique « "+shop.Name+" » a renvoyé la référence "+ref+" avec un contenu différent. Rien n'a été commandé en plus : vérifiez la commande.")
		return Answer{}, fail(409, "reference_conflict", "Cette référence a déjà servi à une commande au contenu différent. Rien n'a été envoyé au fournisseur."), true
	}
	switch o.State {
	case Prepared, Sent:
		return Answer{}, &Error{Status: 409, Code: "order_in_progress", Message: "Cette commande est déjà en cours d'envoi.", RetryAfter: 10}, true
	case Uncertain:
		return Answer{}, uncertain(o), true
	}
	body := []byte(o.result)
	if len(body) == 0 {
		body = mod.Result(o.Numbers, o.SentReference, o.SupplierStatus)
	}
	return Answer{Status: 200, Body: rename(body, o.SentReference, o.Reference), OrderState: o.State, Sandbox: o.Sandbox, Cached: true}, nil, true
}

func uncertain(o *Order) *Error {
	if o.State == Sent || o.State == Prepared {
		return &Error{Status: 409, Code: "order_in_progress", Message: "Cette commande est en cours d'envoi.", RetryAfter: 10}
	}
	return &Error{Status: 409, Code: "order_uncertain", Message: "Résultat inconnu : la commande a peut-être été créée chez le fournisseur. Ne la repassez pas ; vérifiez-la dans l'administration du relais.", RetryAfter: 900}
}

// mayBuy vérifie les interrupteurs. Appelé avant l'intention, puis juste avant chaque envoi.
func (s *Service) mayBuy(shop *Shop, a *Account, sandbox bool, payType int) *Error {
	h, err := s.Shop(shop.ID)
	if err != nil || h == nil {
		return s.internal(errors.Join(err, errors.New("boutique illisible")))
	}
	b, err := s.Account(a.ID)
	if err != nil || b == nil {
		return s.internal(errors.Join(err, errors.New("compte illisible")))
	}
	switch {
	case store.Setting(s.DB, StopKey) != "":
		return fail(403, "purchases_stopped", "Arrêt d'urgence : tous les achats sont bloqués dans le relais.")
	case b.Stopped:
		return fail(403, "purchases_stopped", "Arrêt d'urgence : les achats du compte « "+b.Name+" » sont bloqués dans le relais.")
	case !h.Purchases:
		return fail(403, "purchases_disabled", "Les achats ne sont pas activés pour cette boutique dans le relais.")
	case payType == 2 && !h.AllowBalance:
		return payForbidden
	case a.Supplier == supplier.CJ && !sandbox && !h.RealMode:
		return fail(403, "purchases_disabled", "Le mode réel vient d'être coupé pour cette boutique : la commande n'est pas partie.")
	case b.DeletedAt > 0 || b.Disabled:
		return fail(403, "account_disabled", "Le compte « "+b.Name+" » est désactivé dans le relais.")
	case b.SuspendedAt > 0:
		return suspended(b)
	}
	return nil
}

var payForbidden = fail(403, "paytype_forbidden", "Le débit du solde CJ (payType 2) n'est pas autorisé pour cette boutique dans le relais.")

// letters réduit un nom de champ à ses lettres : « pay_type » et « payType » ne doivent pas
// pouvoir désigner deux valeurs différentes.
func letters(s string) string {
	return strings.Map(func(r rune) rune {
		if r = unicode.ToLower(r); r < 'a' || r > 'z' {
			return -1
		}
		return r
	}, s)
}

// prepare applique les règles propres à CJ : paiement par le solde et mode d'essai.
func (s *Service) prepare(shop *Shop, mod supplier.Supplier, r supplier.Request) (supplier.Request, bool, int, *Error) {
	if mod.ID() != supplier.CJ {
		return r, false, 0, nil
	}
	for k := range r.Params {
		for _, want := range []string{"payType", "isSandbox", "orderNumber"} {
			if k != want && letters(k) == strings.ToLower(want) {
				return r, false, 0, fail(400, "bad_request", "Champ mal orthographié : "+want+".")
			}
		}
	}
	pay := 3
	switch v := supplier.Str(r.Params["payType"]); {
	case v == "3", v == "" && (r.Params["payType"] == nil || r.Params["payType"] == ""):
	case v == "2":
		pay = 2
	default:
		return r, false, 0, fail(403, "paytype_forbidden", "payType doit valoir 3 (créer sans payer) ou 2 (débiter le solde).")
	}
	if pay == 2 && !shop.AllowBalance {
		return r, false, 0, payForbidden
	}
	sandbox := !shop.RealMode
	switch v := supplier.Str(r.Params["isSandbox"]); v {
	case "", "0", "false":
	default:
		sandbox = true
	}
	r.Params = supplier.Copy(r.Params)
	r.Params["payType"] = pay
	r.Params["isSandbox"] = 0
	if sandbox {
		r.Params["isSandbox"] = 1
	}
	return r, sandbox, pay, nil
}

type refusal struct{ e *Error }

func (r refusal) Error() string { return r.e.Error() }

// intend écrit l'intention d'achat, plafonds vérifiés dans la même transaction.
// Elle renvoie 0 si une autre demande a pris la référence entre-temps.
func (s *Service) intend(shop *Shop, a *Account, mod supplier.Supplier, ref, sent, print string, amount int64, cur, shopOrder string, sandbox bool, payType int) (id int64, e *Error) {
	now, day := s.Now().Unix(), s.Day()
	var capText string
	err := s.DB.Tx(func(tx *sql.Tx) error {
		o, err := loadOrder(tx, "shop_id = ? AND supplier = ? AND reference = ?", shop.ID, mod.ID(), ref)
		if err != nil {
			return err
		}
		if o != nil && o.State != Refused {
			id = 0
			return nil
		}
		if shopOrder != "" {
			var other string
			err := scanErr(tx.QueryRow("SELECT reference FROM orders WHERE shop_id = ? AND supplier = ? AND shop_order = ? AND reference <> ? AND state IN ('preparee','envoyee','incertaine')",
				shop.ID, mod.ID(), shopOrder, ref).Scan(&other))
			if err != nil {
				return err
			}
			if other != "" {
				return refusal{&Error{Status: 409, Code: "order_uncertain", Message: "Un autre envoi de la commande " + shopOrder + " (référence " + other + ") est en cours ou a un résultat inconnu. Attendez, ou réglez-le dans l'administration du relais.", RetryAfter: 900}}
			}
		}
		if !sandbox {
			for _, c := range []struct {
				scope, col, who string
				id              int64
			}{{"shop", "shop_id", "la boutique « " + shop.Name + " »", shop.ID}, {"account", "account_id", "le compte « " + a.Name + " »", a.ID}} {
				text, err := capReached(tx, c.scope, c.col, c.id, day, cur, amount)
				if err != nil {
					return err
				}
				if text != "" {
					capText = "Plafond du jour atteint pour " + c.who + " : " + text
					return refusal{fail(403, "cap_reached", capText)}
				}
			}
		}
		if o != nil {
			id = o.ID
			_, err = tx.Exec(`UPDATE orders SET account_id=?, sent_reference=?, fingerprint=?, state='preparee', attempts=attempts+1, amount=?, currency=?, shop_order=?, sandbox=?, pay_type=?,
				result='', code='', note='', supplier_status='', tracking='', final=0, day=?, lookups=0, lookup_at=0, updated_at=? WHERE id=?`,
				a.ID, sent, print, amount, cur, shopOrder, sandbox, payType, day, now, id)
			return err
		}
		res, err := tx.Exec(`INSERT INTO orders(shop_id, supplier, reference, sent_reference, account_id, fingerprint, state, attempts, amount, currency, shop_order, sandbox, pay_type, day, created_at, updated_at)
			VALUES(?,?,?,?,?,?,'preparee',1,?,?,?,?,?,?,?,?)`, shop.ID, mod.ID(), ref, sent, a.ID, print, amount, cur, shopOrder, sandbox, payType, day, now, now)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	var r refusal
	if errors.As(err, &r) {
		if capText != "" {
			s.Alert("plafond:"+itoa(shop.ID)+":"+itoa(a.ID)+":"+day, capText+" Un achat a été refusé.")
		}
		return 0, r.e
	}
	if err != nil {
		return 0, s.internal(err)
	}
	if id > 0 {
		s.mu.Lock()
		s.flying[id] = true
		s.mu.Unlock()
	}
	return id, nil
}

// capReached dit pourquoi un achat dépasserait un plafond (” : il passe).
func capReached(q store.Q, scope, col string, id int64, day, cur string, amount int64) (string, error) {
	caps, err := loadCaps(q, scope, id)
	if err != nil || len(caps) == 0 {
		return "", err
	}
	var n, sum int64
	where := " FROM orders WHERE " + col + " = ? AND day = ? AND state <> 'refusee' AND sandbox = 0 AND imported = 0"
	if err := q.QueryRow("SELECT count(*)"+where, id, day).Scan(&n); err != nil {
		return "", err
	}
	if limit, ok := caps[""]; ok && n+1 > limit {
		return itoa(limit) + " achat(s) par jour.", nil
	}
	money := len(caps)
	if _, ok := caps[""]; ok {
		money--
	}
	limit, ok := caps[cur]
	if !ok {
		if money > 0 { // Des devises différentes ne s'additionnent pas : sans plafond dans cette devise, on refuse.
			return "aucun plafond n'est défini en " + cur + ".", nil
		}
		return "", nil
	}
	if err := q.QueryRow("SELECT COALESCE(sum(amount), 0)"+where+" AND currency = ?", id, day, cur).Scan(&sum); err != nil {
		return "", err
	}
	if sum+amount > limit {
		return Money(limit) + " " + cur + " par jour.", nil
	}
	return "", nil
}

func loadCaps(q store.Q, scope string, id int64) (map[string]int64, error) {
	rows, err := q.Query("SELECT currency, max FROM caps WHERE scope = ? AND scope_id = ?", scope, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var c string
		var m int64
		if err := rows.Scan(&c, &m); err != nil {
			return nil, err
		}
		out[c] = m
	}
	return out, rows.Err()
}

// Money écrit un montant en centimes.
func Money(cents int64) string {
	s := itoa(cents)
	for len(s) < 3 {
		s = "0" + s
	}
	return s[:len(s)-2] + "," + s[len(s)-2:]
}

func (s *Service) setState(o *Order, state, code, note string) error {
	code = supplier.SafeCode(code)
	res, err := s.DB.Exec("UPDATE orders SET state=?, code=?, note=?, updated_at=? WHERE id=? AND state=? AND attempts=?", state, code, note, s.Now().Unix(), o.ID, o.State, o.Attempts)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, errMoved)
	}
	o.State, o.Code, o.Note = state, code, note
	return nil
}

// errMoved : la commande a changé depuis sa lecture (webhook, décision à la main, nouvel essai).
// Ce qu'on allait écrire est périmé et ne doit rien écraser.
var errMoved = errors.New("la commande a changé entre-temps")

// replayable : le fournisseur a dit clairement « trop d'appels », avec un code connu. Lui seul
// garantit que la demande n'a pas été traitée.
func replayable(r supplier.Reply) bool {
	if r.Kind != supplier.Limited {
		return false
	}
	code, _, _ := strings.Cut(strings.ToLower(r.Code), ".")
	return r.Status == 429 || code == "apicalllimit" || code == "1600200" || code == "429"
}

// buy envoie l'achat. Seul un refus « trop d'appels » autorise un nouvel envoi automatique.
func (s *Service) buy(ctx context.Context, shop *Shop, a *Account, mod supplier.Supplier, c supplier.Creds, req supplier.Request, id int64) (Answer, *Error) {
	var r supplier.Reply
	o, err := s.Order(id)
	if err != nil || o == nil {
		return Answer{}, s.internal(errors.Join(err, errors.New("achat illisible")))
	}
	for try := 0; ; try++ {
		var e *Error
		r, e = s.send(ctx, a, shop.ID, queue.Purchase, s.Timing.PurchaseWait, s.Timing.PurchaseTimeout, req.Op, func() *Error {
			s.mu.Lock()
			stopping := s.draining
			s.mu.Unlock()
			if stopping { // Encore dans la file à l'arrêt : il ne part pas, la boutique le redemandera.
				return later("stopping", "Le relais redémarre : la commande n'est pas partie.", 30*time.Second)
			}
			if e := s.mayBuy(shop, a, o.Sandbox, o.PayType); e != nil { // L'arrêt d'urgence vaut aussi pour un achat qui attendait son tour.
				return e
			}
			// L'état « envoyée » est écrit avant le premier octet : après un arrêt brutal, on saura que l'appel a pu partir.
			if err := s.setState(o, Sent, "", ""); err != nil {
				return s.internal(err)
			}
			return nil
		}, func(ctx context.Context) supplier.Reply { return mod.Call(ctx, c, req) })
		if e != nil { // Rien n'est parti.
			if err := s.setState(o, Refused, e.Code, "Non envoyée : "+e.Message); err != nil {
				return Answer{}, s.internal(err)
			}
			return Answer{}, e
		}
		if !replayable(r) || try >= len(s.Timing.LimitDelays) {
			break
		}
		if err := s.setState(o, Prepared, r.Code, ""); err != nil {
			return Answer{}, s.internal(err)
		}
		d := s.Timing.LimitDelays[try]
		s.queueOf(a).Block(d)
		_ = sleep(ctx, d+s.jitter())
	}
	if r.Kind == supplier.Limited && a.Supplier == supplier.AliExpress {
		s.pause(a) // Les lectures s'arrêtent, pour laisser la place aux achats.
	}
	if r.Kind == supplier.BadToken { // Pas de nouvel envoi automatique ; le jeton est prêt pour le prochain.
		if _, e := s.creds(ctx, a, c.AccessToken); e != nil {
			s.Log.Warn("jeton refusé pendant un achat", "compte", a.ID, "code", e.Code)
		}
	}
	return s.conclude(ctx, shop, mod, req, r, o)
}

// conclude écrit le résultat d'un achat et prépare la réponse.
func (s *Service) conclude(ctx context.Context, shop *Shop, mod supplier.Supplier, req supplier.Request, r supplier.Reply, o *Order) (Answer, *Error) {
	id := o.ID
	v := mod.Verdict(req, r)
	sent := mod.Reference(req)
	if v.Outcome == supplier.Created || v.Outcome == supplier.Paid {
		// CJ peut répondre « succès » avec une AUTRE commande : la référence rendue doit être la nôtre.
		if info, _ := mod.ReadOrder(r.Body); len(info.Echo) > 0 && !contains(info.Echo, sent) {
			v = supplier.Verdict{Code: v.Code, Note: "Le fournisseur a répondu avec une autre référence que celle envoyée."}
		}
	}
	switch v.Outcome {
	case supplier.Created, supplier.Paid:
		state := Created
		if v.Outcome == supplier.Paid {
			state = Paid
		}
		e := s.adopt(o, v.Numbers, state, v.Status, v.Code, v.Note, mod.Reduce(r.Body))
		for _, d := range s.Timing.SaveDelays { // La commande existe : son numéro ne doit pas se perdre si la base est occupée.
			if e == nil || e.Code != "internal" {
				break
			}
			_ = sleep(ctx, d)
			e = s.adopt(o, v.Numbers, state, v.Status, v.Code, v.Note, mod.Reduce(r.Body))
		}
		if e != nil {
			if e.Code == "internal" {
				s.Log.Error("commande créée chez le fournisseur, mais pas enregistrée : notez son numéro", "commande", id, "numeros", strings.Join(v.Numbers, " "))
			}
			return Answer{}, e
		}
		if v.Note != "" {
			s.Alert("note:"+itoa(id), "Commande "+o.Reference+" de « "+shop.Name+" » : "+v.Note)
		}
		return Answer{Status: r.Status, Body: rename(r.Body, sent, o.Reference), OrderState: state, Sandbox: o.Sandbox}, nil
	case supplier.Rejected:
		if err := s.setState(o, Refused, v.Code, v.Note); err != nil {
			return Answer{}, s.internal(err)
		}
		return s.refused(r, sent, o)
	}
	// Résultat inconnu. Chez CJ, la référence préfixée permet de chercher la commande tout de suite.
	if err := s.setState(o, Uncertain, v.Code, v.Note); err != nil {
		return Answer{}, s.internal(err)
	}
	if !v.NoLookup && s.canLookup(o) {
		switch s.lookup(ctx, o) {
		case found:
			return s.settled(shop, mod, r, sent, o)
		case absent:
			if v.RejectIfAbsent {
				err := s.setState(o, Refused, v.Code, "Refusée par le fournisseur ; aucune commande trouvée.")
				if errors.Is(err, errMoved) { // Confirmée ou réglée à la main pendant la recherche.
					return s.settled(shop, mod, r, sent, o)
				}
				if err != nil {
					return Answer{}, s.internal(err)
				}
				return s.refused(r, sent, o)
			}
		}
	}
	s.alertUncertain(shop, o)
	return Answer{}, uncertain(o)
}

// settled rend l'état actuel d'une commande qu'un autre chemin a réglée pendant l'achat.
func (s *Service) settled(shop *Shop, mod supplier.Supplier, r supplier.Reply, sent string, o *Order) (Answer, *Error) {
	if ans, e, done := s.known(shop, mod, o.Reference, o.fingerprint); done {
		ans.Cached = false
		return ans, e
	}
	return s.refused(r, sent, o)
}

func (s *Service) refused(r supplier.Reply, sent string, o *Order) (Answer, *Error) {
	if r.Kind == supplier.NotSent {
		return Answer{}, later("supplier_unreachable", "Connexion au fournisseur impossible : la commande n'est pas partie.", time.Minute)
	}
	ans := Answer{Status: r.Status, Body: rename(r.Body, sent, o.Reference), OrderState: Refused, Sandbox: o.Sandbox}
	if r.Kind == supplier.Limited || r.Kind == supplier.NoPoints || r.Kind == supplier.BadToken {
		ans.RetryAfter = 60
	}
	return ans, nil
}

func (s *Service) alertUncertain(shop *Shop, o *Order) {
	name := "?"
	if shop != nil {
		name = shop.Name
	}
	note := o.Note
	if note == "" {
		note = "La réponse du fournisseur n'est pas arrivée."
	}
	s.Alert("incertaine:"+itoa(o.ID)+":"+itoa(int64(o.Attempts)), "Commande incertaine : "+o.Reference+" de « "+name+" » ("+o.Supplier+"). "+note+" Vérifiez chez le fournisseur, puis indiquez « créée » ou « non créée » dans le relais.")
}

var errTaken = errors.New("numéro déjà attribué")

// adopt rattache des numéros à une commande. Un numéro déjà attribué à une autre commande est
// refusé : c'est le signe que le fournisseur a renvoyé une ancienne commande.
func (s *Service) adopt(o *Order, numbers []string, state, status, code, note string, result []byte) *Error {
	var other string
	err := s.DB.Tx(func(tx *sql.Tx) error {
		for _, n := range numbers {
			var owner int64
			if err := scanErr(tx.QueryRow("SELECT order_id FROM order_numbers WHERE supplier = ? AND number = ?", o.Supplier, n).Scan(&owner)); err != nil {
				return err
			}
			if owner == o.ID {
				continue
			}
			if owner != 0 {
				other = n
				return errTaken
			}
			if _, err := tx.Exec("INSERT INTO order_numbers(supplier, number, order_id) VALUES(?,?,?)", o.Supplier, n, o.ID); err != nil {
				return err
			}
		}
		res, err := tx.Exec("UPDATE orders SET state=?, supplier_status=?, code=?, note=?, result=?, updated_at=? WHERE id=? AND state=? AND attempts=?",
			state, supplier.SafeCode(status), supplier.SafeCode(code), note, string(result), s.Now().Unix(), o.ID, o.State, o.Attempts)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return errors.Join(err, errMoved)
		}
		return nil
	})
	if errors.Is(err, errTaken) {
		err = s.setState(o, Uncertain, "numero_deja_attribue", "Le fournisseur a rendu le numéro "+other+", déjà attribué à une autre commande.")
		if err != nil && !errors.Is(err, errMoved) {
			return s.internal(err)
		}
		if err != nil {
			return changed
		}
		shop, _ := s.Shop(o.ShopID)
		s.alertUncertain(shop, o)
		return fail(409, "number_already_used", "Le fournisseur a répondu avec une commande déjà attribuée à une autre référence. La commande est à vérifier dans le relais.")
	}
	if errors.Is(err, errMoved) {
		return changed
	}
	if err != nil {
		return s.internal(err)
	}
	o.State = state
	return nil
}

var changed = &Error{Status: 409, Code: "order_in_progress", Message: "Cette commande vient de changer d'état : relisez-la.", RetryAfter: 10}

type lookupResult int

const (
	unsure lookupResult = iota
	found
	absent
)

// canLookup : seule la référence préfixée de CJ permet une recherche, et pas plus d'une fois toutes les 20 s.
func (s *Service) canLookup(o *Order) bool {
	return o.Supplier == supplier.CJ && o.Code != "1603003" && o.Code != "numero_deja_attribue" && s.Now().Unix()-o.LookupAt >= 20
}

// lookup cherche une commande incertaine chez CJ par sa référence, et l'adopte si elle existe.
func (s *Service) lookup(ctx context.Context, o *Order) lookupResult {
	mod := s.suppliers[o.Supplier]
	if _, err := s.DB.Exec("UPDATE orders SET lookups = lookups+1, lookup_at = ? WHERE id = ?", s.Now().Unix(), o.ID); err != nil {
		return unsure
	}
	a, err := s.Account(o.AccountID)
	if err != nil || a == nil || a.DeletedAt > 0 {
		return unsure
	}
	c, e := s.creds(ctx, a, "")
	if e != nil {
		return unsure
	}
	req := mod.WithOrderNumber(supplier.Request{Op: "GET shopping/order/getOrderDetail", Verb: "GET", Path: "shopping/order/getOrderDetail"}, o.SentReference)
	r, e := s.send(ctx, a, o.ShopID, queue.Purchase, s.Timing.ReadWait, s.Timing.ReadTimeout, req.Op, nil, func(ctx context.Context) supplier.Reply {
		return mod.Call(ctx, c, req)
	})
	if e != nil {
		return unsure
	}
	if r.Kind != supplier.OK && r.Kind != supplier.Refused {
		return unsure
	}
	info, ok := mod.ReadOrder(r.Body)
	if r.Kind == supplier.Refused && r.Code != "1600300" && r.Code != "1603100" {
		return unsure // Seuls ces codes veulent dire « commande introuvable ».
	}
	if r.Kind == supplier.Refused || !ok || info.Number == "" {
		return absent
	}
	if !contains(info.Echo, o.SentReference) {
		_ = s.setState(o, Uncertain, o.Code, "CJ a rendu la commande "+supplier.SafeCode(info.Number)+" sans confirmer la référence : vérifiez-la à la main.")
		return unsure
	}
	state := Created
	if info.Paid {
		state = Paid
	}
	if e := s.adopt(o, []string{info.Number}, state, info.Status, o.Code, "Retrouvée chez CJ après une réponse perdue.", nil); e == changed {
		return found // Réglée par un autre chemin pendant la recherche : l'appelant relit la commande.
	} else if e != nil {
		return unsure
	}
	s.learn(o, info)
	s.closeAlerts("incertaine:" + itoa(o.ID) + ":")
	return found
}

// recoverOrders remet de l'ordre après un arrêt : une intention jamais envoyée est refusée (elle peut
// être retentée), un appel qui était en cours devient incertain.
func (s *Service) recoverOrders() error {
	now := s.Now().Unix()
	if _, err := s.DB.Exec("UPDATE orders SET state='refusee', code='non_envoyee', note='Non envoyée : le relais s''est arrêté avant.', updated_at=? WHERE state='preparee'", now); err != nil {
		return err
	}
	_, err := s.DB.Exec("UPDATE orders SET state='incertaine', code='arret', note='Le relais s''est arrêté pendant l''appel.', updated_at=? WHERE state='envoyee'", now)
	return err
}

// Resolve règle à la main une commande incertaine : « créée, n° … » ou « non créée ».
func (s *Service) Resolve(id int64, numbers []string) error {
	o, err := s.Order(id)
	if err != nil {
		return err
	}
	if o == nil || o.State != Uncertain {
		return errors.New("cette commande n'est plus incertaine")
	}
	if len(numbers) == 0 {
		res, err := s.DB.Exec("UPDATE orders SET state=?, note='Déclarée « non créée » à la main.', updated_at=? WHERE id=? AND state=?", Refused, s.Now().Unix(), id, Uncertain)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errors.New("cette commande n'est plus incertaine")
		}
		s.closeAlerts("incertaine:" + itoa(id) + ":")
		return nil
	}
	for _, n := range numbers {
		if !numberRe.MatchString(n) {
			return errors.New("numéro de commande invalide")
		}
	}
	if e := s.adopt(o, numbers, Created, "", o.Code, "Numéro indiqué à la main.", nil); e != nil {
		return errors.New(e.Message)
	}
	s.closeAlerts("incertaine:" + itoa(id) + ":")
	return nil
}

// Import enregistre une commande passée avant le relais, pour garder son suivi.
func (s *Service) Import(shopID, accountID int64, ref, number string) error {
	ref, number = strings.TrimSpace(ref), strings.TrimSpace(number)
	if !referenceRe.MatchString(ref) || len(ref) > 100 {
		return errors.New("référence invalide : " + supplier.SafeCode(ref))
	}
	if !numberRe.MatchString(number) {
		return errors.New("numéro fournisseur invalide : " + supplier.SafeCode(number))
	}
	a, err := s.Account(accountID)
	if err != nil {
		return err
	}
	if a == nil || a.DeletedAt > 0 {
		return errors.New("compte fournisseur inconnu")
	}
	now, day := s.Now().Unix(), s.Day() // Day lit la base : jamais pendant une transaction.
	return s.DB.Tx(func(tx *sql.Tx) error {
		o, err := loadOrder(tx, "shop_id = ? AND supplier = ? AND reference = ?", shopID, a.Supplier, ref)
		if err != nil {
			return err
		}
		var owner int64
		if err := scanErr(tx.QueryRow("SELECT order_id FROM order_numbers WHERE supplier = ? AND number = ?", a.Supplier, number).Scan(&owner)); err != nil {
			return err
		}
		if owner != 0 && (o == nil || owner != o.ID) {
			return errors.New("le numéro " + number + " est déjà attribué à une autre commande")
		}
		id := int64(0)
		if o != nil {
			if !o.Imported {
				return errors.New("la référence " + ref + " existe déjà dans le relais")
			}
			id = o.ID
		} else {
			res, err := tx.Exec(`INSERT INTO orders(shop_id, supplier, reference, sent_reference, account_id, state, imported, day, created_at, updated_at) VALUES(?,?,?,?,?,'creee',1,?,?,?)`,
				shopID, a.Supplier, ref, ref, a.ID, day, now, now)
			if err != nil {
				return err
			}
			if id, err = res.LastInsertId(); err != nil {
				return err
			}
		}
		_, err = tx.Exec("INSERT OR IGNORE INTO order_numbers(supplier, number, order_id) VALUES(?,?,?)", a.Supplier, number, id)
		return err
	})
}
