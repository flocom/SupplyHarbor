// Package cloudflare crée le tunnel définitif et la protection de l'administration avec l'API de
// Cloudflare, puis vérifie l'identité de l'administrateur. Le jeton d'API est
// donné à chaque appel : il n'est jamais gardé, ni écrit dans une erreur.
package cloudflare

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Base est l'adresse de l'API officielle.
const Base = "https://api.cloudflare.com/client/v4"

// TokenURL ouvre la page de création du jeton, droits déjà cochés :
// Cloudflare Tunnel (modifier), DNS (modifier), Zone (lire), Access (applications : modifier ; équipe : lire).
const TokenURL = "https://dash.cloudflare.com/profile/api-tokens?permissionGroupKeys=" +
	"%5B%7B%22key%22%3A%22argotunnel%22%2C%22type%22%3A%22edit%22%7D%2C" +
	"%7B%22key%22%3A%22dns%22%2C%22type%22%3A%22edit%22%7D%2C" +
	"%7B%22key%22%3A%22zone%22%2C%22type%22%3A%22read%22%7D%2C" +
	"%7B%22key%22%3A%22access%22%2C%22type%22%3A%22edit%22%7D%2C" +
	"%7B%22key%22%3A%22access_acct%22%2C%22type%22%3A%22read%22%7D%5D" +
	"&accountId=%2A&zoneId=all&name=SupplyHarbor"

// Droits à cocher, tels que Cloudflare les nomme.
const (
	rightTunnel = "Compte > Cloudflare Tunnel > Modifier"
	rightDNS    = "Zone > DNS > Modifier"
	rightZone   = "Zone > Zone > Lire"
)

const tunnelSuffix = ".cfargotunnel.com"

// Zone est un domaine du compte Cloudflare.
type Zone struct{ ID, Name, AccountID, AccountName string }

// Tunnel est un tunnel prêt à démarrer.
type Tunnel struct{ ID, AccountID, Token, Host string }

// TakenError : un enregistrement DNS existe déjà pour ce nom. Il n'est jamais modifié.
type TakenError struct{ Host, Type string }

func (e *TakenError) Error() string {
	t := ""
	if e.Type != "" {
		t = " (type " + e.Type + ")"
	}
	return "« " + e.Host + " » est déjà utilisé dans votre DNS Cloudflare" + t + ". Rien n'a été modifié : choisissez un autre sous-domaine."
}

// Client parle à l'API.
type Client struct {
	base string
	http *http.Client
}

// New crée un client. base vaut Base, sauf dans les tests.
func New(base string) *Client {
	return &Client{base: strings.TrimRight(base, "/"), http: &http.Client{
		Timeout: 30 * time.Second,
		// Une redirection enverrait le jeton ailleurs.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

type apiError struct {
	status int
	codes  []int
	msg    string
}

func (e *apiError) Error() string { return e.msg }

func (e *apiError) has(codes ...int) bool {
	for _, a := range e.codes {
		for _, b := range codes {
			if a == b {
				return true
			}
		}
	}
	return false
}

type envelope struct {
	Success bool `json:"success"`
	Errors  []struct {
		Code int `json:"code"`
	} `json:"errors"`
	Result     json.RawMessage `json:"result"`
	ResultInfo struct {
		TotalPages int `json:"total_pages"`
	} `json:"result_info"`
}

// call fait un appel. what décrit l'action, right le droit nécessaire.
func (c *Client) call(ctx context.Context, token, method, path string, in, out any, what, right string) (envelope, error) {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return envelope{}, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return envelope{}, &apiError{msg: "Demande à Cloudflare impossible (" + what + ")."}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "SupplyHarbor")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return envelope{}, &apiError{msg: "Cloudflare ne répond pas (" + what + "). Vérifiez la connexion du serveur, puis réessayez."}
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return envelope{}, &apiError{status: res.StatusCode, msg: "Réponse de Cloudflare interrompue (" + what + "). Réessayez."}
	}
	var env envelope
	jsonErr := json.Unmarshal(data, &env)
	if jsonErr == nil && env.Success && res.StatusCode < 300 {
		if out != nil {
			if err := json.Unmarshal(env.Result, out); err != nil {
				return env, &apiError{status: res.StatusCode, msg: "Réponse de Cloudflare inattendue (" + what + ")."}
			}
		}
		return env, nil
	}
	e := &apiError{status: res.StatusCode}
	for _, x := range env.Errors {
		e.codes = append(e.codes, x.Code)
	}
	code := "HTTP " + strconv.Itoa(res.StatusCode)
	if len(e.codes) > 0 {
		code = "code " + strconv.Itoa(e.codes[0])
	}
	// Le texte de Cloudflare n'est pas repris : il pourrait citer la demande.
	switch {
	case e.has(6003, 6111, 9106, 9109, 1000) && res.StatusCode != http.StatusForbidden:
		e.msg = "Jeton Cloudflare refusé (" + what + ", " + code + ") : il est mal copié, expiré ou supprimé. Créez-en un nouveau."
	case res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden || e.has(10000):
		e.msg = "Cloudflare refuse cette action (" + what + ", " + code + "). Le jeton doit avoir ces droits : " +
			rightTunnel + " ; " + rightDNS + " ; " + rightZone + " ; " + rightAccess + " ; " + rightOrg + ". Celui qui manque ici : " + right + "."
	case res.StatusCode == http.StatusTooManyRequests:
		e.msg = "Trop de demandes à Cloudflare : attendez quelques minutes, puis réessayez."
	case res.StatusCode >= 500:
		e.msg = "Cloudflare est momentanément indisponible (" + what + ", " + code + "). Réessayez dans quelques minutes."
	default:
		e.msg = "Cloudflare a refusé la demande (" + what + ", " + code + ")."
	}
	return env, e
}

var tokenShape = regexp.MustCompile(`^[A-Za-z0-9_-]{8,256}$`)

func checkToken(token string) error {
	if !tokenShape.MatchString(token) {
		return errors.New("Ce jeton Cloudflare n'a pas la bonne forme : copiez-le en entier, sans espace.") //nolint:staticcheck // phrase affichée telle quelle
	}
	return nil
}

// Zones liste les domaines actifs que le jeton peut voir.
func (c *Client) Zones(ctx context.Context, token string) ([]Zone, error) {
	token = strings.TrimSpace(token)
	if err := checkToken(token); err != nil {
		return nil, err
	}
	var out []Zone
	for page := 1; page <= 100; page++ {
		var rows []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Status  string `json:"status"`
			Account struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"account"`
		}
		env, err := c.call(ctx, token, "GET", "/zones?status=active&per_page=50&order=name&page="+strconv.Itoa(page), nil, &rows, "liste des domaines", rightZone)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if r.Status == "active" && r.ID != "" && r.Account.ID != "" {
				out = append(out, Zone{ID: r.ID, Name: strings.ToLower(r.Name), AccountID: r.Account.ID, AccountName: r.Account.Name})
			}
		}
		if len(rows) == 0 || page >= env.ResultInfo.TotalPages {
			break
		}
	}
	if len(out) == 0 {
		return nil, errors.New("Aucun domaine actif n'est visible avec ce jeton. Vérifiez le droit " + rightZone + " et que le jeton porte bien sur votre domaine.") //nolint:staticcheck // idem
	}
	return out, nil
}

var label = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func cleanHost(host, zone string) (string, error) {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	zone = strings.ToLower(strings.TrimSpace(zone))
	if zone == "" || (host != zone && !strings.HasSuffix(host, "."+zone)) {
		return "", fmt.Errorf("L'adresse choisie ne fait pas partie du domaine « %s ».", zone) //nolint:staticcheck // idem
	}
	ok := len(host) <= 253
	for _, l := range strings.Split(host, ".") {
		ok = ok && label.MatchString(l)
	}
	if !ok {
		return "", errors.New("Adresse invalide : lettres sans accent, chiffres et tirets seulement.") //nolint:staticcheck // idem
	}
	return host, nil
}

type record struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type"`
	Content string `json:"content"`
}

func (c *Client) records(ctx context.Context, token string, z Zone, host string) ([]record, error) {
	var rows []record
	_, err := c.call(ctx, token, "GET", "/zones/"+url.PathEscape(z.ID)+"/dns_records?per_page=100&name.exact="+url.QueryEscape(host), nil, &rows, "lecture du DNS", rightDNS)
	if err != nil {
		return nil, err
	}
	out := rows[:0]
	for _, r := range rows {
		if strings.EqualFold(strings.TrimSuffix(r.Name, "."), host) {
			out = append(out, r)
		}
	}
	return out, nil
}

func pointsTo(r record, tunnelID string) bool {
	return tunnelID != "" && r.Type == "CNAME" && strings.EqualFold(strings.TrimSuffix(r.Content, "."), tunnelID+tunnelSuffix)
}

// Create crée le tunnel, sa route et l'enregistrement DNS. Un enregistrement existant n'est
// jamais modifié : la réponse est alors une *TakenError. old est un tunnel déjà créé par le
// relais : dans le même compte, il est réutilisé et garde son ancien nom.
func (c *Client) Create(ctx context.Context, token string, z Zone, host, service string, old *Tunnel) (Tunnel, error) {
	token = strings.TrimSpace(token)
	if err := checkToken(token); err != nil {
		return Tunnel{}, err
	}
	host, err := cleanHost(host, z.Name)
	if err != nil {
		return Tunnel{}, err
	}
	if old != nil && (old.ID == "" || old.AccountID != z.AccountID) {
		old = nil
	}
	rows, err := c.records(ctx, token, z, host)
	if err != nil {
		return Tunnel{}, err
	}
	dnsReady := false
	for _, r := range rows {
		if old == nil || !pointsTo(r, old.ID) {
			return Tunnel{}, &TakenError{Host: host, Type: r.Type}
		}
		dnsReady = true
	}

	if old != nil {
		t := Tunnel{ID: old.ID, AccountID: old.AccountID, Token: old.Token, Host: host}
		err := c.configure(ctx, token, t, service, old.Host, host)
		var ae *apiError
		switch {
		case err == nil:
			if t.Token == "" {
				if t.Token, err = c.token(ctx, token, t); err != nil {
					return Tunnel{}, err
				}
			}
			if !dnsReady {
				if err := c.point(ctx, token, z, t); err != nil {
					return Tunnel{}, err
				}
			}
			return t, nil
		case errors.As(err, &ae) && ae.status == http.StatusNotFound && !dnsReady:
			// L'ancien tunnel a été supprimé chez Cloudflare : on en crée un neuf.
		default:
			return Tunnel{}, err
		}
	}

	t, err := c.newTunnel(ctx, token, z, host)
	if err != nil {
		return Tunnel{}, err
	}
	if err = c.configure(ctx, token, t, service, host); err == nil {
		err = c.point(ctx, token, z, t)
	}
	if err != nil {
		c.cleanup(ctx, token, z, t)
		return Tunnel{}, err
	}
	return t, nil
}

func tunnelPath(t Tunnel) string {
	return "/accounts/" + url.PathEscape(t.AccountID) + "/cfd_tunnel/" + url.PathEscape(t.ID)
}

func (c *Client) newTunnel(ctx context.Context, token string, z Zone, host string) (Tunnel, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return Tunnel{}, err
	}
	var res struct {
		ID    string `json:"id"`
		Token string `json:"token"`
	}
	_, err := c.call(ctx, token, "POST", "/accounts/"+url.PathEscape(z.AccountID)+"/cfd_tunnel",
		map[string]any{"name": "supplyharbor-" + hex.EncodeToString(b), "config_src": "cloudflare"}, &res, "création du tunnel", rightTunnel)
	if err != nil {
		return Tunnel{}, err
	}
	t := Tunnel{ID: res.ID, AccountID: z.AccountID, Token: res.Token, Host: host}
	if t.ID == "" {
		return Tunnel{}, errors.New("Cloudflare n'a pas donné l'identifiant du tunnel.") //nolint:staticcheck // idem
	}
	if t.Token == "" {
		if t.Token, err = c.token(ctx, token, t); err != nil {
			c.cleanup(ctx, token, z, t)
			return Tunnel{}, err
		}
	}
	return t, nil
}

func (c *Client) token(ctx context.Context, token string, t Tunnel) (string, error) {
	var s string
	_, err := c.call(ctx, token, "GET", tunnelPath(t)+"/token", nil, &s, "lecture du jeton du tunnel", rightTunnel)
	if err == nil && s == "" {
		err = errors.New("Cloudflare n'a pas donné le jeton du tunnel.") //nolint:staticcheck // idem
	}
	return s, err
}

func (c *Client) configure(ctx context.Context, token string, t Tunnel, service string, hosts ...string) error {
	var ingress []map[string]string
	seen := map[string]bool{"": true}
	for _, h := range hosts {
		if !seen[h] {
			seen[h] = true
			ingress = append(ingress, map[string]string{"hostname": h, "service": service})
		}
	}
	ingress = append(ingress, map[string]string{"service": "http_status:404"})
	_, err := c.call(ctx, token, "PUT", tunnelPath(t)+"/configurations",
		map[string]any{"config": map[string]any{"ingress": ingress}}, nil, "route du tunnel", rightTunnel)
	return err
}

// point crée l'enregistrement DNS, sans jamais remplacer.
func (c *Client) point(ctx context.Context, token string, z Zone, t Tunnel) error {
	_, err := c.call(ctx, token, "POST", "/zones/"+url.PathEscape(z.ID)+"/dns_records", map[string]any{
		"type": "CNAME", "name": t.Host, "content": t.ID + tunnelSuffix, "proxied": true, "ttl": 1,
		"comment": "Créé par SupplyHarbor",
	}, nil, "création de l'enregistrement DNS", rightDNS)
	var ae *apiError
	if errors.As(err, &ae) && ae.has(81053, 81057, 81058) {
		return &TakenError{Host: t.Host}
	}
	return err
}

// cleanup retire, au mieux, ce que Create vient de créer et rien d'autre.
func (c *Client) cleanup(ctx context.Context, token string, z Zone, t Tunnel) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	// Une coupure a pu cacher une création réussie : seul un enregistrement vers CE tunnel est retiré.
	if rows, err := c.records(ctx, token, z, t.Host); err == nil {
		for _, r := range rows {
			if r.ID != "" && pointsTo(r, t.ID) {
				_, _ = c.call(ctx, token, "DELETE", "/zones/"+url.PathEscape(z.ID)+"/dns_records/"+url.PathEscape(r.ID), nil, nil, "nettoyage du DNS", rightDNS)
			}
		}
	}
	_, _ = c.call(ctx, token, "DELETE", tunnelPath(t), nil, nil, "nettoyage du tunnel", rightTunnel)
}
