// Package supplier décrit ce que le relais attend d'un fournisseur. Ajouter un fournisseur,
// c'est écrire un module qui respecte l'interface Supplier.
package supplier

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

// Identifiants des fournisseurs.
const (
	AliExpress = "aliexpress"
	CJ         = "cj"
)

// Class dit à quoi sert un appel.
type Class int

// Classes d'appel.
const (
	Purchase Class = iota // passe une commande
	Tracking              // lit une commande
	Freight               // frais de port
	Product               // fiche, stock, catégorie, réglage, solde
	Search                // recherche
	Action                // écriture sans achat
)

// Request est une demande déjà décodée.
type Request struct {
	Op     string            // nom affiché : méthode AliExpress, ou verbe et chemin CJ
	Verb   string            // CJ
	Path   string            // CJ
	Query  map[string]string // CJ, GET
	Params map[string]any    // paramètres AliExpress, ou corps JSON CJ
}

// Spec est la règle d'une opération autorisée.
type Spec struct {
	Class Class
	// TTL : durée pendant laquelle une bonne réponse ressert à toutes les boutiques du compte
	// (0 : jamais gardée). Ni commande, ni solde, ni erreur.
	TTL time.Duration
	// Stale : au-delà de TTL, durée pendant laquelle elle peut encore dépanner si le fournisseur
	// bloque ou ne répond pas.
	Stale time.Duration
}

// Creds sont les secrets d'un appel.
type Creds struct {
	AppKey      string
	AppSecret   string
	AccessToken string
}

// Kind est la nature d'une réponse.
type Kind int

// Natures de réponse.
const (
	OK         Kind = iota
	Refused         // refus clair du fournisseur
	Limited         // trop d'appels : la demande n'a pas été traitée
	NoPoints        // quota de points épuisé (CJ) : pas traitée non plus
	BadToken        // jeton refusé
	Suspended       // accès API suspendu (CJ 1600014)
	IPLimit         // trop de comptes sur cette adresse IP (CJ)
	Temporary       // erreur du fournisseur (5xx, service indisponible) : résultat inconnu
	Unreadable      // réponse illisible : résultat inconnu
	Cut             // coupure pendant l'appel : résultat inconnu
	NotSent         // aucune connexion établie : rien n'est parti
)

// Points est le quota CJ lu dans une réponse.
type Points struct{ Remaining, Total int }

// Reply est la réponse d'un seul appel.
type Reply struct {
	Kind   Kind
	Status int
	Body   []byte
	Code   string // code du fournisseur, sans texte libre
	Points *Points
}

// Outcome est le résultat d'un achat.
type Outcome int

// Résultats possibles d'un achat.
const (
	Uncertain Outcome = iota
	Created           // créée, pas (encore) payée
	Paid
	Rejected
)

// Verdict interprète la réponse à un achat.
type Verdict struct {
	Outcome Outcome
	Numbers []string
	Status  string // état chez le fournisseur
	Code    string
	Note    string // explication en français, sans donnée client
	// RejectIfAbsent : si la recherche ne trouve aucune commande, c'est un refus sûr.
	RejectIfAbsent bool
	// NoLookup : une recherche n'apprendrait rien de sûr, il faut une personne.
	NoLookup bool
}

// OrderInfo est ce que le relais retient d'une commande lue.
type OrderInfo struct {
	Number   string
	Status   string
	Tracking string
	Paid     bool
	Final    bool
	Echo     []string // références que le fournisseur associe à la commande
}

// Supplier est un fournisseur.
type Supplier interface {
	ID() string
	// Lookup renvoie la règle d'une opération, ou false si elle est interdite.
	Lookup(op string) (Spec, bool)
	// Call fait UN appel, sans relance.
	Call(ctx context.Context, c Creds, r Request) Reply
	// Reference lit la référence d'un achat ; WithReference la remplace dans une copie.
	Reference(r Request) string
	WithReference(r Request, ref string) Request
	MaxReference() int
	// Verdict interprète la réponse à un achat.
	Verdict(r Request, p Reply) Verdict
	// OrderNumber lit le numéro demandé par une lecture de commande ; WithOrderNumber le remplace.
	OrderNumber(r Request) string
	WithOrderNumber(r Request, number string) Request
	// ReadOrder lit la réponse d'une lecture de commande.
	ReadOrder(body []byte) (OrderInfo, bool)
	// Result fabrique la réponse d'une commande déjà connue, au format du fournisseur.
	Result(numbers []string, reference, status string) []byte
	// Reduce garde d'une réponse d'achat ce qui peut être conservé (aucune donnée client).
	Reduce(body []byte) []byte
	// Cacheable dit si une réponse OK mérite d'être gardée.
	Cacheable(r Request, p Reply) bool
}

const maxBody = 8 << 20

// Client fait les appels HTTP vers un fournisseur.
type Client struct {
	Base string
	http *http.Client
}

// NewClient prépare un client. Les connexions ne sont jamais réutilisées et les redirections
// jamais suivies : la bibliothèque HTTP ne peut donc renvoyer aucune demande d'elle-même.
func NewClient(base string) *Client {
	t := &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		DisableKeepAlives:     true,
		ResponseHeaderTimeout: 0,
	}
	return &Client{Base: strings.TrimRight(base, "/"), http: &http.Client{
		Transport:     t,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Do envoie une demande et lit la réponse. Seules les coupures et les réponses démesurées
// sont classées ici ; le reste revient au module du fournisseur (Kind = OK).
func (c *Client) Do(ctx context.Context, method, url string, header map[string]string, body []byte) Reply {
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	})
	var rd io.Reader
	if body != nil {
		rd = io.NopCloser(bytes.NewReader(body)) // sans GetBody : aucun second envoi possible
	}
	req, err := http.NewRequestWithContext(ctx, method, url, rd)
	if err != nil {
		return Reply{Kind: NotSent, Code: "adresse"}
	}
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	req.Header.Set("User-Agent", "SupplyHarbor")
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := c.http.Do(req)
	if err != nil {
		if !connected.Load() {
			return Reply{Kind: NotSent, Code: "connexion"}
		}
		return Reply{Kind: Cut, Code: cutCode(err)}
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return Reply{Kind: Cut, Status: res.StatusCode, Code: cutCode(err)}
	}
	if len(data) > maxBody {
		return Reply{Kind: Unreadable, Status: res.StatusCode, Code: "trop_grand"}
	}
	return Reply{Kind: OK, Status: res.StatusCode, Body: data}
}

func cutCode(err error) string {
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return "delai"
	}
	return "coupure"
}

// Decode lit du JSON sans abîmer les grands nombres.
func Decode(data []byte) (map[string]any, bool) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	var v map[string]any
	if err := d.Decode(&v); err != nil || v == nil {
		return nil, false
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, false
	}
	return v, true
}

// Encode écrit du JSON sans échapper < > & ni l'Unicode.
func Encode(v any) []byte {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return []byte("null")
	}
	return bytes.TrimRight(b.Bytes(), "\n")
}

// Str donne le texte d'une valeur simple.
func Str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		return fmt.Sprint(x)
	case int, int64:
		return fmt.Sprint(x)
	}
	return ""
}

// Map donne un objet, y compris écrit sous forme de texte JSON.
func Map(v any) map[string]any {
	switch x := v.(type) {
	case map[string]any:
		return x
	case string:
		if m, ok := Decode([]byte(x)); ok {
			return m
		}
	}
	return nil
}

// Copy duplique le premier niveau d'un objet.
func Copy(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

var codeChars = regexp.MustCompile(`[^A-Za-z0-9_.\-]+`)

// SafeCode ne garde d'un code de fournisseur que des caractères de code : jamais une phrase
// qui pourrait contenir une donnée client. Un texte avec des espaces n'est pas un code.
func SafeCode(s string) string {
	s = strings.TrimSpace(s)
	if strings.ContainsAny(s, " \t\r\n") {
		return "texte"
	}
	s = codeChars.ReplaceAllString(s, "_")
	if len(s) > 60 {
		s = s[:60]
	}
	return s
}
