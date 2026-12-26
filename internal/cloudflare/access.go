package cloudflare

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// AdminPath est le seul chemin protégé par Cloudflare Access.
const AdminPath = "/admin"

const (
	rightAccess = "Compte > Access: Apps and Policies > Modifier"
	rightOrg    = "Compte > Access: Organizations, Identity Providers, and Groups > Lire"

	teamSuffix = ".cloudflareaccess.com"
)

// Access désigne l'application Cloudflare Access qui garde l'administration.
type Access struct {
	Team string `json:"team"` // « equipe.cloudflareaccess.com »
	AUD  string `json:"aud"`  // identifiant de l'application, unique
}

// ConflictError : une application Access existe déjà pour /admin. Elle n'est jamais modifiée.
type ConflictError struct{ Name, Path string }

func (e *ConflictError) Error() string {
	return "Une application Cloudflare Access (« " + e.Name + " ») protège déjà " + e.Path + ", avec d'autres règles. Rien n'a été modifié : supprimez-la dans Cloudflare Zero Trust, ou reliez-la vous-même avec son identifiant AUD."
}

var (
	teamShape = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.cloudflareaccess\.com$`)
	audShape  = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// NewAccess lit une équipe (nom seul ou adresse complète) et un AUD saisis à la main.
func NewAccess(team, aud string) (Access, error) {
	team = strings.ToLower(strings.TrimSpace(team))
	team, _, _ = strings.Cut(strings.TrimPrefix(team, "https://"), "/")
	if team != "" && !strings.Contains(team, ".") {
		team += teamSuffix
	}
	if !teamShape.MatchString(team) {
		return Access{}, errors.New("Nom d'équipe invalide : il ressemble à « monequipe.cloudflareaccess.com ».") //nolint:staticcheck // phrase affichée telle quelle
	}
	aud = strings.ToLower(strings.TrimSpace(aud))
	if !audShape.MatchString(aud) {
		return Access{}, errors.New("Identifiant AUD invalide : copiez-le en entier, il contient 64 caractères.") //nolint:staticcheck // idem
	}
	return Access{Team: team, AUD: aud}, nil
}

// CleanEmail vérifie l'e-mail de l'administrateur.
func CleanEmail(text string) (string, error) {
	text = strings.ToLower(strings.TrimSpace(text))
	a, err := mail.ParseAddress(text)
	if err != nil || a.Address != text || len(text) > 254 {
		return "", errors.New("Adresse e-mail invalide.") //nolint:staticcheck // idem
	}
	return text, nil
}

// ZoneOf choisit le domaine qui contient host.
func ZoneOf(zones []Zone, host string) (best Zone, ok bool) {
	for _, z := range zones {
		if (host == z.Name || strings.HasSuffix(host, "."+z.Name)) && len(z.Name) > len(best.Name) {
			best, ok = z, true
		}
	}
	return best, ok
}

type rule struct {
	Email *struct {
		Email string `json:"email"`
	} `json:"email"`
}

type policy struct {
	Decision string            `json:"decision"`
	Include  []rule            `json:"include"`
	Exclude  []json.RawMessage `json:"exclude"`
	Require  []json.RawMessage `json:"require"`
}

type accessApp struct {
	Name         string `json:"name"`
	Type         string `json:"type"`
	AUD          string `json:"aud"`
	Domain       string `json:"domain"`
	Destinations []struct {
		Type string `json:"type"`
		URI  string `json:"uri"`
	} `json:"destinations"`
	Policies []policy `json:"policies"`
}

func (a accessApp) covers(target string) bool {
	same := func(uri string) bool {
		return strings.EqualFold(strings.TrimRight(strings.TrimPrefix(uri, "https://"), "/*"), target)
	}
	for _, d := range a.Destinations {
		if same(d.URI) {
			return true
		}
	}
	return same(a.Domain)
}

// only dit si l'application laisse entrer cet e-mail et personne d'autre.
func (a accessApp) only(email string) bool {
	if a.Type != "self_hosted" || len(a.Policies) == 0 {
		return false
	}
	for _, p := range a.Policies {
		if p.Decision != "allow" || len(p.Include) == 0 || len(p.Exclude) > 0 || len(p.Require) > 0 {
			return false
		}
		for _, r := range p.Include {
			if r.Email == nil || !strings.EqualFold(r.Email.Email, email) {
				return false
			}
		}
	}
	return true
}

// Protect met /admin de cette adresse derrière Cloudflare Access, pour un seul e-mail. Une
// application existante n'est jamais modifiée ; elle est reprise si elle dit exactement la même chose.
func (c *Client) Protect(ctx context.Context, token string, z Zone, host, email string) (Access, error) {
	token = strings.TrimSpace(token)
	if err := checkToken(token); err != nil {
		return Access{}, err
	}
	host, err := cleanHost(host, z.Name)
	if err != nil {
		return Access{}, err
	}
	if email, err = CleanEmail(email); err != nil {
		return Access{}, err
	}
	base := "/accounts/" + url.PathEscape(z.AccountID) + "/access"
	noTeam := errors.New("Cloudflare Zero Trust n'est pas encore activé sur ce compte. Ouvrez « Zero Trust » dans Cloudflare, choisissez un nom d'équipe et l'offre gratuite, puis recommencez ici.") //nolint:staticcheck // idem

	var org struct {
		Domain string `json:"auth_domain"`
	}
	if _, err := c.call(ctx, token, "GET", base+"/organizations", nil, &org, "lecture de l'équipe Zero Trust", rightOrg); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && (ae.status == http.StatusNotFound || ae.has(9999)) {
			return Access{}, noTeam
		}
		return Access{}, err
	}
	team := strings.ToLower(org.Domain)
	if team == "" {
		return Access{}, noTeam
	}
	if !teamShape.MatchString(team) {
		return Access{}, errors.New("Le domaine d'équipe de ce compte Cloudflare n'est pas reconnu.") //nolint:staticcheck // idem
	}
	var idps []struct {
		ID string `json:"id"`
	}
	if _, err := c.call(ctx, token, "GET", base+"/identity_providers", nil, &idps, "lecture des modes de connexion", rightOrg); err != nil {
		return Access{}, err
	}
	if len(idps) == 0 {
		return Access{}, errors.New("Aucun mode de connexion n'existe dans Cloudflare Zero Trust. Ajoutez « One-time PIN » (code par e-mail) dans Integrations > Identity providers, puis recommencez ici.") //nolint:staticcheck // idem
	}

	target := host + AdminPath
	for page := 1; page <= 100; page++ {
		var apps []accessApp
		env, err := c.call(ctx, token, "GET", base+"/apps?per_page=100&page="+strconv.Itoa(page), nil, &apps, "lecture des applications Access", rightAccess)
		if err != nil {
			return Access{}, err
		}
		for _, a := range apps {
			if !a.covers(target) {
				continue
			}
			if a.only(email) && audShape.MatchString(a.AUD) {
				return Access{Team: team, AUD: a.AUD}, nil
			}
			return Access{}, &ConflictError{Name: a.Name, Path: target}
		}
		if len(apps) == 0 || page >= env.ResultInfo.TotalPages {
			break
		}
	}

	var made accessApp
	_, err = c.call(ctx, token, "POST", base+"/apps", map[string]any{
		"type": "self_hosted", "name": "SupplyHarbor (" + host + ")", "session_duration": "24h", "app_launcher_visible": true,
		"destinations": []any{map[string]any{"type": "public", "uri": target}},
		"policies": []any{map[string]any{
			"name": "Administrateur SupplyHarbor", "decision": "allow", "precedence": 1,
			"include": []any{map[string]any{"email": map[string]any{"email": email}}},
		}},
	}, &made, "création de l'application Access", rightAccess)
	if err != nil {
		return Access{}, err
	}
	if !audShape.MatchString(made.AUD) {
		return Access{}, errors.New("Cloudflare n'a pas donné l'identifiant de l'application Access. Recommencez.") //nolint:staticcheck // idem
	}
	return Access{Team: team, AUD: made.AUD}, nil
}

// --- Contrôle de l'identité ---

const (
	keysFresh = 6 * time.Hour    // au-delà, les clés sont relues
	keysMax   = 24 * time.Hour   // au-delà, elles ne valent plus rien
	keysRetry = 10 * time.Second // entre deux lectures ratées
	clockSlip = time.Minute
)

// Gate vérifie la signature que Cloudflare pose sur chaque demande passée par Access.
type Gate struct {
	Base string // remplace « https://equipe » dans les tests
	Now  func() time.Time

	mu    sync.Mutex
	team  string
	keys  map[string]*rsa.PublicKey
	at    time.Time
	tried time.Time
}

func (g *Gate) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

var gateHTTP = &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Load lit les clés publiques de l'équipe.
func (g *Gate) Load(ctx context.Context, team string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.load(ctx, team)
}

func (g *Gate) load(ctx context.Context, team string) error {
	g.tried = g.now()
	fail := errors.New("les clés de cette équipe Cloudflare sont introuvables. Vérifiez le nom d'équipe")
	base := g.Base
	if base == "" {
		base = "https://" + team
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/cdn-cgi/access/certs", nil)
	if err != nil {
		return fail
	}
	req.Header.Set("User-Agent", "SupplyHarbor")
	res, err := gateHTTP.Do(req)
	if err != nil {
		return fail
	}
	defer res.Body.Close()
	var set struct {
		Keys []struct {
			Kid string `json:"kid"`
			Kty string `json:"kty"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 256<<10)).Decode(&set) != nil {
		return fail
	}
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		n, err1 := base64.RawURLEncoding.DecodeString(k.N)
		e, err2 := base64.RawURLEncoding.DecodeString(k.E)
		if k.Kty != "RSA" || k.Kid == "" || err1 != nil || err2 != nil || len(e) == 0 || len(e) > 4 {
			continue
		}
		p := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		if p.N.BitLen() >= 2048 && p.E >= 3 {
			keys[k.Kid] = p
		}
	}
	if len(keys) == 0 {
		return fail
	}
	g.team, g.keys, g.at = team, keys, g.now()
	return nil
}

func (g *Gate) key(ctx context.Context, team, kid string) *rsa.PublicKey {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.team != team {
		g.team, g.keys, g.at, g.tried = team, nil, time.Time{}, time.Time{}
	}
	now := g.now()
	if (g.keys[kid] == nil || now.Sub(g.at) > keysFresh) && now.Sub(g.tried) > keysRetry {
		_ = g.load(ctx, team) // En cas d'échec, les clés déjà lues servent encore un moment.
	}
	if now.Sub(g.at) > keysMax {
		return nil
	}
	return g.keys[kid]
}

// audience est une valeur seule ou une liste.
type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var one string
	if json.Unmarshal(b, &one) == nil {
		*a = audience{one}
		return nil
	}
	return json.Unmarshal(b, (*[]string)(a))
}

// Check rend l'e-mail de la personne que Cloudflare a laissée entrer. Tout doute est un refus.
func (g *Gate) Check(ctx context.Context, a Access, token string) (string, error) {
	if token == "" {
		return "", errors.New("aucune preuve de Cloudflare")
	}
	bad := errors.New("preuve Cloudflare illisible")
	parts := strings.Split(token, ".")
	if len(parts) != 3 || len(token) > 16<<10 || a.Team == "" || a.AUD == "" {
		return "", bad
	}
	part := func(i int, v any) bool {
		b, err := base64.RawURLEncoding.DecodeString(parts[i])
		return err == nil && json.Unmarshal(b, v) == nil
	}
	var head struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !part(0, &head) || head.Alg != "RS256" || head.Kid == "" {
		return "", bad
	}
	k := g.key(ctx, a.Team, head.Kid)
	if k == nil {
		return "", errors.New("clé de signature inconnue")
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(k, crypto.SHA256, sum[:], sig) != nil {
		return "", errors.New("signature fausse")
	}
	var body struct {
		Aud   audience `json:"aud"`
		Iss   string   `json:"iss"`
		Email string   `json:"email"`
		Exp   float64  `json:"exp"`
		Nbf   float64  `json:"nbf"`
	}
	if !part(1, &body) {
		return "", bad
	}
	now := g.now()
	switch {
	case body.Iss != "https://"+a.Team:
		return "", errors.New("autre équipe Cloudflare")
	case !slices.Contains(body.Aud, a.AUD):
		return "", errors.New("autre application Cloudflare")
	case body.Exp <= float64(now.Unix()):
		return "", errors.New("connexion Cloudflare expirée")
	case body.Nbf > float64(now.Add(clockSlip).Unix()):
		return "", errors.New("preuve Cloudflare pas encore valable : vérifiez l'heure du serveur")
	case body.Email == "": // Jeton de service : ce n'est pas une personne.
		return "", errors.New("aucun e-mail dans la preuve Cloudflare")
	}
	return strings.ToLower(body.Email), nil
}
