package web

import (
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/flocom/supplyharbor/internal/aliexpress"
	"github.com/flocom/supplyharbor/internal/cj"
	"github.com/flocom/supplyharbor/internal/relay"
	"github.com/flocom/supplyharbor/internal/supplier"
)

const activityPath = "/admin/activite"

// noted écrit une action de l'administrateur dans le journal, rattachée à ce qu'elle a changé.
func (s *Server) noted(r *http.Request, to, text string) {
	e := relay.Event{Kind: relay.KindAdmin, Text: text}
	id, _ := pathID(r)
	where := r.URL.Path
	if id == 0 { // Un ajout : son numéro est dans l'adresse de la page suivante.
		where = to
		id, _ = strconv.ParseInt(path.Base(to), 10, 64)
	}
	switch {
	case strings.HasPrefix(where, "/admin/boutiques/"):
		e.Shop = id
	case strings.HasPrefix(where, "/admin/comptes/"):
		e.Account = id
	case strings.HasPrefix(where, "/admin/commandes/"):
		e.Order = id
	}
	s.Relay.Record(e)
}

// opNames nomme les opérations des fournisseurs, avec leur dessin.
var opNames = map[string]struct{ Text, Icon string }{
	aliexpress.OpProduct:  {"Fiche produit", "produit"},
	aliexpress.OpFreight:  {"Frais de port", "camion"},
	aliexpress.OpSearch:   {"Recherche de produits", "loupe"},
	aliexpress.OpImage:    {"Recherche par image", "loupe"},
	aliexpress.OpCreate:   {"Achat", "commandes"},
	aliexpress.OpOrder:    {"Suivi de commande", "suivi"},
	aliexpress.OpTracking: {"Suivi de colis", "camion"},
	"/auth/token/create":  {"Connexion du compte", "comptes"},
	"/auth/token/refresh": {"Accès renouvelé", "comptes"},

	"GET product/listV2":                {"Recherche de produits", "loupe"},
	"GET product/query":                 {"Fiche produit", "produit"},
	"GET product/getCategory":           {"Catégories", "produit"},
	"GET product/variant/query":         {"Variantes d'un produit", "produit"},
	"GET product/variant/queryByVid":    {"Variante", "produit"},
	"GET product/stock/queryByVid":      {"Stock", "produit"},
	"POST product/addToMyProduct":       {"Ajout à « Mes produits »", "plus"},
	"POST logistic/freightCalculate":    {"Frais de port", "camion"},
	"POST logistic/freightCalculateTip": {"Frais de port détaillés", "camion"},
	"POST webhook/set":                  {"Enregistrement des webhooks", "webhooks"},
	"POST " + cj.PathToken:              {"Nouveau jeton d'accès", "comptes"},
	"POST " + cj.PathRefresh:            {"Accès renouvelé", "comptes"},
	cj.OpCreate:                         {"Achat", "commandes"},
	cj.OpOrder:                          {"Suivi de commande", "suivi"},
	cj.OpBalance:                        {"Solde du compte", "comptes"},
	cj.OpSettings:                       {"Réglages du compte", "reglages"},
}

func opName(op string) string {
	if n, ok := opNames[op]; ok {
		return n.Text
	}
	if op == "" {
		return "Opération interdite"
	}
	return op
}

// results explique comment une demande a été servie.
var results = map[string]struct {
	Tag  label
	Text string
}{
	relay.ResultOK:     {label{"Fournisseur", ""}, "Réponse du fournisseur."},
	relay.ResultCache:  {label{"Relais", "ok"}, "Le relais avait déjà la réponse : aucun appel n'est parti."},
	relay.ResultShared: {label{"Relais", "ok"}, "La même demande était déjà en cours : une seule réponse a servi à toutes."},
	relay.ResultStale:  {label{"Secours", "warn"}, "Le fournisseur ne répondait pas : le relais a rendu sa dernière réponse connue."},
	relay.ResultRepeat: {label{"Déjà passée", "ok"}, "Cet achat était déjà fait : rien n'a été commandé en plus."},
}

// faults explique les erreurs : ce qui s'est passé, puis quoi faire.
var faults = map[string][2]string{
	// Réponses des fournisseurs (avant les « : »).
	"refus":       {"Le fournisseur a refusé la demande.", "Souvent un produit retiré ou une information manquante. Si cela se répète, vérifiez le produit dans la boutique."},
	"limite":      {"Trop d'appels d'un coup : le fournisseur a freiné.", "Rien à faire, le relais ralentit et réessaie tout seul."},
	"points":      {"Le compte CJ n'a plus assez de points.", "Les points reviennent tout seuls. Pour en avoir plus, augmentez le niveau du compte chez CJ."},
	"jeton":       {"L'accès du compte a été refusé.", "Le relais le renouvelle tout seul. Si cela continue, reconnectez le compte."},
	"suspendu":    {"CJ a suspendu l'accès API de ce compte.", "Réactivez-le sur la page API de CJ, puis dans la fiche du compte."},
	"adresse_ip":  {"CJ refuse : trop de comptes sur l'adresse IP de ce serveur.", "Activez la liste blanche d'IP des comptes CJ de niveau 2 ou plus."},
	"panne":       {"Le fournisseur était en panne.", "Rien à faire, le relais réessaie les lectures."},
	"illisible":   {"Le fournisseur a envoyé une réponse illisible.", "Rien à faire si c'est rare."},
	"coupure":     {"La connexion a été coupée avant la réponse.", "Rien à faire si c'est rare. Sinon, vérifiez l'accès Internet du serveur."},
	"non_envoye":  {"Impossible de joindre le fournisseur : rien n'est parti.", "Vérifiez l'accès Internet du serveur si cela dure."},
	"non_envoyee": {"La commande n'est pas partie.", "La boutique peut la repasser."},

	// Réponses du relais lui-même.
	"busy":                 {"Trop de demandes en attente pour ce compte.", "La boutique réessaiera. Un deuxième compte répartirait la charge."},
	"paused":               {"Lectures en pause pour ce compte.", "Elles reprennent toutes seules. Les achats et le suivi continuent."},
	"client_gone":          {"La boutique est partie avant la réponse.", "Rien à faire si c'est rare. Sinon, la boutique est peut-être trop lente."},
	"stopping":             {"Le relais redémarrait.", "La boutique réessaiera."},
	"supplier_unreachable": {"Le fournisseur ne répondait pas.", "Rien à faire, la boutique réessaiera."},
	"supplier_unreadable":  {"Le fournisseur a envoyé une réponse illisible.", "La boutique réessaiera."},
	"purchases_disabled":   {"Les achats ne sont pas autorisés pour cette boutique.", "Autorisez-les dans la fiche de la boutique."},
	"purchases_stopped":    {"Les achats sont arrêtés dans le relais.", "Reprenez-les depuis l'accueil ou la fiche du compte."},
	"cap_reached":          {"Un plafond du jour est atteint.", "Augmentez le plafond de la boutique ou du compte, ou attendez demain."},
	"paytype_forbidden":    {"La boutique voulait débiter le solde CJ sans y être autorisée.", "Autorisez-le dans la fiche de la boutique si c'est voulu."},
	"no_account":           {"Aucun compte de ce fournisseur n'est relié à la boutique.", "Choisissez un compte dans la fiche de la boutique."},
	"account_disabled":     {"Le compte est désactivé.", "Réactivez-le dans sa fiche."},
	"account_disconnected": {"Le compte n'est plus connecté.", "Reconnectez-le dans sa fiche."},
	"account_suspended":    {"CJ a suspendu l'accès API de ce compte.", "Réactivez-le sur la page API de CJ, puis dans la fiche du compte."},
	"account_missing":      {"Le compte qui a passé cette commande a été supprimé.", "Son suivi n'est plus possible par le relais."},
	"cj_ip_limit":          {"Un 4ᵉ compte CJ sur la même adresse IP a été bloqué.", "Activez la liste blanche d'IP d'un compte CJ."},
	"order_unknown":        {"Le relais ne connaît pas cette commande.", "Si elle date d'avant le relais, importez-la dans la fiche de la boutique."},
	"order_uncertain":      {"Cette commande a un résultat inconnu.", "Vérifiez-la chez le fournisseur, puis réglez-la dans « Commandes »."},
	"order_in_progress":    {"Cette commande était déjà en cours d'envoi.", "Rien à faire."},
	"reference_conflict":   {"Cette référence a déjà servi à une commande différente.", "Rien n'a été acheté en plus. Vérifiez la commande dans la boutique."},
	"number_already_used":  {"Le fournisseur a rendu un numéro déjà attribué.", "Vérifiez la commande chez le fournisseur."},
	"forbidden_operation":  {"La boutique a demandé une opération que le relais n'autorise pas.", "Rien à faire : elle a été bloquée."},
	"bad_request":          {"La demande de la boutique était incomplète.", "Mettez Encaisse à jour dans la boutique."},
	"missing_reference":    {"La demande d'achat n'avait pas de référence.", "Mettez Encaisse à jour dans la boutique."},
	"bad_reference":        {"La référence de la commande n'est pas valable.", "Vérifiez le numéro de la commande dans la boutique."},
	"missing_total":        {"Le montant attendu manquait.", "Mettez Encaisse à jour dans la boutique."},
	"internal":             {"Erreur interne du relais.", "Les journaux du conteneur donnent la raison."},
}

// explain traduit un code en une phrase et un conseil.
func explain(code string) (text, advice string) {
	f, ok := faults[code]
	if !ok {
		kind, _, _ := strings.Cut(code, ":")
		f, ok = faults[kind]
	}
	if ok { // Le deux-points ne passe jamais seul à la ligne.
		return strings.ReplaceAll(f[0], " :", "\u00a0:"), strings.ReplaceAll(f[1], " :", "\u00a0:")
	}
	return "Le fournisseur a renvoyé une erreur.", ""
}

type pair struct{ Name, Text string }

// eventView est une ligne du journal prête à lire.
type eventView struct {
	relay.Event
	Icon    string
	Title   string
	Text    string // explication
	Advice  string
	Tag     label
	ShopTag string // nom de la boutique (” : aucune)
	Via     string // nom du compte
	Extra   []pair
	Same    []relay.Event // demandes identiques réunies, la plus récente d'abord
	Day     string        // rempli sur la première ligne de chaque jour
}

// Count est le nombre de demandes réunies.
func (v *eventView) Count() int { return len(v.Same) }

// Major dit si la ligne compte plus qu'une lecture de routine : commande, alerte ou problème.
func (v *eventView) Major() bool {
	return v.Kind == relay.KindOrder || v.Kind == relay.KindAlert || v.Level == "bad" || v.Level == "warn"
}

// Tone est la couleur du dessin.
func (v *eventView) Tone() string {
	if v.Level == "ok" && (v.Kind == relay.KindRead || v.Kind == relay.KindTrack || v.Kind == relay.KindRelay) {
		return ""
	}
	return v.Level
}

var orderEvents = map[string]string{
	relay.Created: "créée", relay.Paid: "payée", relay.Refused: "refusée", relay.Uncertain: "incertaine",
	"colis": "numéro de suivi reçu", "etat": "nouvel état chez le fournisseur",
}

var hookEvents = map[string]string{
	relay.HookUnassigned: "Message CJ sans boutique", relay.HookDelivered: "Message CJ transmis",
	relay.HookFailed: "Message CJ non transmis", relay.HookExpired: "Message CJ effacé",
}

// describe met une ligne en français.
func (n *names) describe(e relay.Event) *eventView {
	v := &eventView{Event: e, Icon: "activite"}
	if e.Shop > 0 {
		v.ShopTag = n.Shop(e.Shop)
	}
	if e.Account > 0 {
		v.Via = n.Account(e.Account)
	}
	extra := func(name, text string) {
		if text != "" {
			v.Extra = append(v.Extra, pair{name, text})
		}
	}
	served := false
	switch e.Kind {
	case relay.KindOrder:
		v.Icon = "commandes"
		if t, ok := orderEvents[e.Op]; ok {
			v.Title = "Commande " + e.Item + " " + t
			if e.Op == "colis" || e.Op == "etat" {
				v.Title = "Commande " + e.Item + " : " + t
				v.Icon = map[string]string{"colis": "camion", "etat": "suivi"}[e.Op]
			}
			v.Text = e.Text
			if l, ok := stateLabels[e.Op]; ok {
				v.Tag = l
			}
			if e.Result != "" {
				extra("Code du fournisseur", e.Result)
			}
			return v
		}
		v.Title, served = "Achat "+e.Item+" bloqué", true
		if e.Result == relay.ResultRepeat {
			v.Title = "Commande " + e.Item + " redemandée"
		}
	case relay.KindMessage:
		v.Icon, v.Title = "webhooks", hookEvents[e.Op]
		if e.Item != "" {
			extra("Commande", e.Item)
		}
		extra("Type", e.Result)
		extra("Raison", e.Text)
		if e.Tries > 1 {
			extra("Essais", strconv.Itoa(e.Tries))
		}
		v.Tag = hooksData{}.Hook(e.Op)
		return v
	case relay.KindAlert:
		v.Icon, v.Title, v.Tag = "alerte", e.Text, label{"Alerte", "warn"}
		return v
	case relay.KindAdmin:
		v.Icon, v.Title, v.Tag = "admin", e.Text, label{"Vous", ""}
		return v
	default:
		v.Title, served = opName(e.Op), true
		if o, ok := opNames[e.Op]; ok {
			v.Icon = o.Icon
		}
		if e.Op == "pause" {
			v.Icon, v.Title, v.Tag = "pause", "Lectures en pause pendant "+e.Text, label{"Pause", "warn"}
			v.Text = "Le fournisseur a bloqué trop d'appels de suite. Les achats et le suivi continuent."
			return v
		}
	}
	if served {
		if r, ok := results[e.Result]; ok {
			v.Tag, v.Text = r.Tag, r.Text
		} else {
			v.Text, v.Advice = explain(e.Result)
			v.Tag = label{"Erreur", "bad"}
			if e.Level == "warn" {
				v.Tag = label{"Reporté", "warn"}
				if e.Kind == relay.KindOrder {
					v.Tag.Text = "Bloqué"
				}
			}
			extra("Code", e.Result)
		}
	}
	if e.Item != "" && e.Kind != relay.KindOrder {
		name := "Produit"
		if e.Kind == relay.KindTrack {
			name = "Commande"
		}
		extra(name, e.Item)
	}
	if e.Op != "" {
		extra("Opération", e.Op)
	}
	if e.Tries > 0 {
		extra("Appels au fournisseur", strconv.Itoa(e.Tries))
		if e.Net > 0 && e.Net < e.MS {
			extra("Temps chez le fournisseur", took(e.Net))
		}
	}
	if e.HTTP > 0 {
		extra("Statut HTTP", strconv.Itoa(e.HTTP))
	}
	return v
}

const groupSpan = 600 // secondes : des lectures identiques proches ne font qu'une ligne

// events prépare des lignes, la plus récente d'abord, et réunit les demandes identiques proches.
func (n *names) events(list []relay.Event) []*eventView {
	out, _ := n.eventRows(list, len(list))
	return out
}

// eventRows s'arrête après « most » lignes et dit combien d'événements y sont entrés.
func (n *names) eventRows(list []relay.Event, most int) (rows []*eventView, used int) {
	type key struct {
		slot, account, shop int64
		kind, op, result    string
	}
	var out []*eventView
	seen := map[key]*eventView{}
	day := ""
	zone := n.s.Relay.Zone()
	for i, e := range list {
		many := e.Kind == relay.KindRead || e.Kind == relay.KindTrack || e.Kind == relay.KindRelay && e.Op != "pause"
		k := key{e.At / groupSpan, e.Account, e.Shop, e.Kind, e.Op, e.Result}
		if v := seen[k]; many && v != nil {
			v.Same = append(v.Same, e)
			continue
		}
		if len(out) == most {
			return out, i
		}
		if many {
			v := n.describe(e)
			v.Same = []relay.Event{e}
			seen[k] = v
			out = append(out, v)
		} else {
			out = append(out, n.describe(e))
		}
		if d := time.Unix(e.At, 0).In(zone).Format("2006-01-02"); d != day {
			day = d
			out[len(out)-1].Day = d
		}
	}
	return out, len(list)
}

// took écrit une durée en millisecondes.
func took(ms int64) string {
	switch {
	case ms <= 0:
		return "< 1 ms"
	case ms < 1000:
		return strconv.FormatInt(ms, 10) + " ms"
	}
	return strings.Replace(strconv.FormatFloat(float64(ms)/1000, 'f', 1, 64), ".", ",", 1) + " s"
}

// --- Page ---

type pauseRow struct {
	Name  string
	Until int64
}

type opView struct {
	relay.OpRow
	Name, Icon, Supplier string
}

type errorView struct {
	relay.ErrorGroup
	Name, Text, Advice, Where string
}

// Times est le nombre d'erreurs.
func (e errorView) Times() int { return int(e.N) }

type activityData struct {
	*names
	Tab      string // journal | chiffres | erreurs
	F        relay.Filter
	Kinds    []option
	Shops    []*relay.Shop
	Accounts []*relay.Account
	Today    string
	Now, Was relay.Totals // le jour affiché et la veille
	Pauses   []pauseRow

	Events []*eventView
	More   string // adresse de la suite (” : fin)
	Paged  bool

	Days  []relay.CallRow
	Chart chart
	Hours hourChart
	Calls []relay.CallRow
	Ops   []opView
	Top   int64 // plus grande valeur des tableaux, pour leurs barres

	Errors []errorView
}

// Shown est le jour affiché.
func (d activityData) Shown() string {
	if d.F.Day != "" {
		return d.F.Day
	}
	return d.Today
}

// Picks nomme les filtres posés dans le panneau, avec l'adresse qui retire chacun.
func (d activityData) Picks() (out []pair) {
	if d.F.Shop > 0 {
		out = append(out, pair{d.names.Shop(d.F.Shop), d.Link("boutique", "")})
	}
	if d.F.Account > 0 {
		out = append(out, pair{d.names.Account(d.F.Account), d.Link("compte", "")})
	}
	if d.F.Day != "" {
		out = append(out, pair{frenchDay(d.F.Day, d.Today), d.Link("jour", "")})
	}
	if d.F.Problems {
		out = append(out, pair{"Problèmes seulement", d.Link("problemes", "")})
	}
	return out
}

// Link rend l'adresse de la page avec un filtre changé (” le retire).
func (d activityData) Link(name, value string) string {
	q := d.query()
	q.Del(name)
	if value != "" && value != "0" {
		q.Set(name, value)
	}
	if name == "vue" { // Les filtres du journal n'ont pas de sens ailleurs.
		day := q.Get("jour")
		q = url.Values{}
		if value != "journal" {
			q.Set("vue", value)
		}
		if day != "" {
			q.Set("jour", day)
		}
	}
	if len(q) == 0 {
		return activityPath
	}
	return activityPath + "?" + q.Encode()
}

func (d activityData) query() url.Values {
	q := url.Values{}
	set := func(k, v string) {
		if v != "" && v != "0" {
			q.Set(k, v)
		}
	}
	if d.Tab != "journal" {
		q.Set("vue", d.Tab)
	}
	set("type", d.F.Kind)
	set("boutique", strconv.FormatInt(d.F.Shop, 10))
	set("compte", strconv.FormatInt(d.F.Account, 10))
	set("jour", d.F.Day)
	if d.F.Problems {
		q.Set("problemes", "1")
	}
	return q
}

// Filtered dit si un filtre est posé.
func (d activityData) Filtered() bool {
	return d.F.Kind != "" || d.F.Shop > 0 || d.F.Account > 0 || d.F.Problems || d.F.Day != ""
}

const (
	eventPage = 600 // événements lus par page, avant regroupement
	eventRows = 60  // lignes affichées par page
	errorDays = 14
)

func (s *Server) activity(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	number := func(k string) int64 { n, _ := strconv.ParseInt(q.Get(k), 10, 64); return max(n, 0) }
	d := activityData{names: s.names(), Tab: q.Get("vue"), Today: s.Relay.Day()}
	d.F = relay.Filter{Shop: number("boutique"), Account: number("compte"), Problems: q.Get("problemes") == "1", Limit: eventPage}
	d.Kinds = []option{{relay.KindOrder, "Commandes"}, {relay.KindRead, "Lectures"}, {relay.KindTrack, "Suivi"}, {relay.KindMessage, "Messages CJ"}, {relay.KindAlert, "Alertes"}, {relay.KindAdmin, "Vos actions"}, {relay.KindRelay, "Relais"}}
	for _, k := range d.Kinds {
		if k.Value == q.Get("type") {
			d.F.Kind = k.Value
		}
	}
	if t, err := time.Parse("2006-01-02", q.Get("jour")); err == nil {
		d.F.Day = t.Format("2006-01-02")
	}
	if err := s.fillActivity(&d, q); err != nil {
		s.broken(w, r, err)
		return
	}
	s.page(w, r, "activite", View{Title: "Activité", Nav: "activite", Data: d})
}

func (s *Server) fillActivity(d *activityData, q url.Values) (err error) {
	day := d.F.Day
	if day == "" {
		day = d.Today
	}
	if d.Now, err = s.Relay.Totals(day, d.F.Shop, d.F.Account); err != nil {
		return err
	}
	if t, err := time.Parse("2006-01-02", day); err == nil {
		if d.Was, err = s.Relay.Totals(t.AddDate(0, 0, -1).Format("2006-01-02"), d.F.Shop, d.F.Account); err != nil {
			return err
		}
	}
	if d.Accounts, err = s.Relay.Accounts(""); err != nil {
		return err
	}
	if d.Shops, err = s.Relay.Shops(); err != nil {
		return err
	}
	d.Pauses = s.pauses(d.Accounts)
	hours, err := s.Relay.Hours(day, d.F.Shop, d.F.Account)
	if err != nil {
		return err
	}
	d.Hours = newHours(hours, s.Relay.Zone(), s.Now())
	switch d.Tab {
	case "chiffres":
		return s.fillFigures(d, day)
	case "erreurs":
		groups, err := s.Relay.ErrorGroups(errorDays)
		for _, g := range groups {
			v := errorView{ErrorGroup: g, Name: opName(g.Op)}
			v.Text, v.Advice = explain(g.Code)
			var in []string
			for _, id := range g.Shops {
				in = append(in, d.names.Shop(id))
			}
			v.Where = strings.Join(in, ", ")
			d.Errors = append(d.Errors, v)
		}
		return err
	}
	d.Tab = "journal"
	if at, id, ok := strings.Cut(q.Get("avant"), "-"); ok {
		d.F.At, _ = strconv.ParseInt(at, 10, 64)
		d.F.ID, _ = strconv.ParseInt(id, 10, 64)
		d.Paged = d.F.At > 0
	}
	list, err := s.Relay.Journal(d.F)
	if err != nil {
		return err
	}
	var used int
	d.Events, used = d.eventRows(list, eventRows)
	if used < len(list) || used == eventPage {
		last, next := list[used-1], d.query()
		next.Set("avant", strconv.FormatInt(last.At, 10)+"-"+strconv.FormatInt(last.ID, 10))
		d.More = activityPath + "?" + next.Encode()
	}
	return nil
}

func (s *Server) fillFigures(d *activityData, day string) (err error) {
	if d.Days, err = s.Relay.Calls("", chartDays); err != nil {
		return err
	}
	d.Chart = newChart(d.Days, s.Now().In(s.Relay.Zone()), day)
	if d.Calls, err = s.Relay.Calls(day, 0); err != nil {
		return err
	}
	for _, c := range d.Calls {
		d.Top = max(d.Top, c.N+c.Saved)
	}
	ops, err := s.Relay.Ops(day)
	for _, o := range ops {
		from := supplier.CJ
		if strings.HasPrefix(o.Op, "aliexpress.") || strings.HasPrefix(o.Op, "/auth/") {
			from = supplier.AliExpress
		}
		d.Ops = append(d.Ops, opView{o, opName(o.Op), opNames[o.Op].Icon, from})
		d.Top = max(d.Top, o.N+o.Saved)
	}
	return err
}

// pauses liste les lectures en pause. Une pause vaut pour toute l'application : une seule ligne.
func (s *Server) pauses(accounts []*relay.Account) (out []pauseRow) {
	seen := map[string]bool{}
	for _, a := range accounts {
		name := a.Name
		if a.AppName != "" {
			name = "Application « " + a.AppName + " »"
		}
		if t := s.Relay.PauseOf(a); !t.IsZero() && !seen[name] {
			seen[name] = true
			out = append(out, pauseRow{name, t.Unix()})
		}
	}
	return out
}
