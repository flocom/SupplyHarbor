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

	"github.com/flocom/supplyharbor/internal/vault"
	"github.com/flocom/supplyharbor/internal/web"
)

// Verify demande une preuve à l'adresse publique, en passant par Internet. Le nom est cherché chez
// des résolveurs publics : celui du serveur a pu retenir que ce nom n'existait pas encore.
func (a *App) Verify(ctx context.Context, address string) error {
	return a.verify(ctx, address, a.o.VerifyFor)
}

func (a *App) verify(ctx context.Context, address string, budget time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return errors.New("adresse invalide")
	}
	var problem error
	for {
		try, stop := context.WithTimeout(ctx, 12*time.Second)
		err := a.verifyOnce(try, u.Hostname())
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

func (a *App) verifyOnce(ctx context.Context, host string) error {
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
	n := vault.Token(18)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+web.ProofPath+"?n="+n, nil)
	if err != nil {
		return errors.New("adresse invalide")
	}
	req.Header.Set("User-Agent", "SupplyHarbor")
	res, err := c.Do(req)
	if err != nil {
		return errors.New("l'adresse ne répond pas encore depuis Internet. Vérifiez que le tunnel est actif, puis réessayez")
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	switch {
	case res.StatusCode == http.StatusOK && strings.TrimSpace(string(body)) == a.web.Proof(n):
		return nil
	case res.StatusCode >= 300 && res.StatusCode < 400 || res.StatusCode == http.StatusForbidden || res.StatusCode == http.StatusUnauthorized:
		return errors.New("l'adresse est protégée ou redirigée (HTTP " + strconv.Itoa(res.StatusCode) + "). Cloudflare Access ne doit protéger que /admin")
	case res.StatusCode >= 500:
		return errors.New("Cloudflare n'arrive pas encore à joindre le relais (HTTP " + strconv.Itoa(res.StatusCode) + "). Vérifiez le tunnel et l'adresse locale, puis réessayez")
	}
	return errors.New("cette adresse mène à un autre service que ce relais. Vérifiez l'adresse locale dans le tunnel")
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
