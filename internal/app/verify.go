package app

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/flocom/supplyharbor/internal/cloudflare"
	"github.com/flocom/supplyharbor/internal/vault"
	"github.com/flocom/supplyharbor/internal/web"
)

// Verify vérifie l'adresse puis la protection de /admin : voir web.Host.
func (a *App) Verify(ctx context.Context, address string, access cloudflare.Access) error {
	if err := a.gate.Load(ctx, access.Team); err != nil {
		return err
	}
	return a.verify(ctx, address, &access, a.o.VerifyFor)
}

// verify demande une preuve à l'adresse publique, en passant par Internet. Le nom est cherché chez
// des résolveurs publics : celui du serveur a pu retenir que ce nom n'existait pas encore.
func (a *App) verify(ctx context.Context, address string, access *cloudflare.Access, budget time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return errors.New("adresse invalide")
	}
	var problem error
	for {
		try, stop := context.WithTimeout(ctx, 12*time.Second)
		err := a.verifyOnce(try, u.Hostname(), access)
		stop()
		if err == nil {
			return nil
		}
		if problem == nil || ctx.Err() == nil { // Un essai coupé par la fin du délai n'apprend rien.
			problem = err
		}
		select {
		case <-ctx.Done():
			return problem
		case <-time.After(a.o.VerifyEvery):
		}
	}
}

var errUnresolved = errors.New("ce nom n'est pas encore connu sur Internet. Attendez une ou deux minutes, puis réessayez")

func (a *App) verifyOnce(ctx context.Context, host string, access *cloudflare.Access) error {
	ips := a.resolve(ctx, host)
	if len(ips) == 0 {
		return errUnresolved
	}
	t := &http.Transport{
		DisableKeepAlives: true,
		TLSClientConfig:   &tls.Config{RootCAs: a.o.RootCAs, ServerName: host},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var last error
			d := net.Dialer{Timeout: 4 * time.Second}
			for _, ip := range ips {
				c, err := d.DialContext(ctx, network, net.JoinHostPort(ip, a.o.EdgePort))
				if err == nil {
					return c, nil
				}
				last = err
			}
			return nil, last
		},
	}
	c := &http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+path, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", "SupplyHarbor")
		return c.Do(req)
	}
	n := vault.Token(18)
	res, err := get(web.ProofPath + "?n=" + n)
	if err != nil {
		return errors.New("l'adresse ne répond pas encore depuis Internet. Vérifiez que le tunnel est actif, puis réessayez")
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	switch {
	case res.StatusCode == http.StatusOK && strings.TrimSpace(string(body)) == a.web.Proof(n):
		if access == nil {
			return nil
		}
	case res.StatusCode >= 300 && res.StatusCode < 400 || res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusUnauthorized:
		return errors.New("l'adresse est protégée ou redirigée (HTTP " + strconv.Itoa(res.StatusCode) + "). Cloudflare Access ne doit protéger que /admin")
	case res.StatusCode >= 500:
		return errors.New("Cloudflare n'arrive pas encore à joindre le relais (HTTP " + strconv.Itoa(res.StatusCode) + "). Vérifiez le tunnel et l'adresse locale, puis réessayez")
	default:
		return errors.New("cette adresse mène à un autre service que ce relais. Vérifiez l'adresse locale dans le tunnel")
	}

	// /admin doit renvoyer vers la connexion de cette équipe, pour cette application.
	page, err := get(cloudflare.AdminPath)
	if err != nil {
		return errors.New("l'adresse ne répond plus depuis Internet. Réessayez")
	}
	page.Body.Close()
	to, err := page.Location()
	if err != nil || !strings.HasSuffix(to.Hostname(), ".cloudflareaccess.com") {
		return errors.New("Cloudflare Access ne protège pas encore " + host + cloudflare.AdminPath + ". Cela peut prendre une minute : réessayez. Sinon, vérifiez l'adresse et le chemin « admin » dans l'application Access")
	}
	if to.Hostname() != access.Team {
		return errors.New(host + cloudflare.AdminPath + " est protégé par une autre équipe Cloudflare (" + to.Hostname() + ")")
	}
	if kid := to.Query().Get("kid"); kid != "" && kid != access.AUD {
		return errors.New(host + cloudflare.AdminPath + " est protégé par une autre application Access : vérifiez l'identifiant AUD")
	}
	return nil
}

// resolve cherche les adresses IP par DNS sur HTTPS, ou avec le résolveur du serveur si
// aucun service public ne répond.
func (a *App) resolve(ctx context.Context, host string) []string {
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	answered := false
	for _, base := range a.o.DoH {
		var out []string
		for kind, number := range map[string]int{"A": 1, "AAAA": 28} {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"?type="+kind+"&name="+url.QueryEscape(host), nil)
			if err != nil {
				continue
			}
			req.Header.Set("Accept", "application/dns-json")
			res, err := c.Do(req)
			if err != nil {
				continue
			}
			var v struct {
				Answer []struct {
					Type int    `json:"type"`
					Data string `json:"data"`
				}
			}
			err = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&v)
			res.Body.Close()
			if err != nil {
				continue
			}
			answered = true
			for _, x := range v.Answer {
				if x.Type == number && net.ParseIP(x.Data) != nil {
					if kind == "A" { // IPv4 d'abord : beaucoup de conteneurs n'ont pas d'IPv6.
						out = append([]string{x.Data}, out...)
					} else {
						out = append(out, x.Data)
					}
				}
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	if answered {
		return nil
	}
	ips, _ := net.DefaultResolver.LookupHost(ctx, host)
	return ips
}
