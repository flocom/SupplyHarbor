package app

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// publicIP retient l'adresse IP de sortie du serveur, pour ne pas la redemander à chaque page.
type publicIP struct {
	mu    sync.Mutex
	ip    string
	until time.Time
}

// PublicIP : voir web.Host. L'adresse est lue en IPv4, car CJ n'est joignable qu'ainsi.
func (a *App) PublicIP(ctx context.Context) string {
	a.ip.mu.Lock()
	defer a.ip.mu.Unlock()
	if time.Now().Before(a.ip.until) {
		return a.ip.ip
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	a.ip.ip = readIP(ctx, a.o.Trace)
	keep := 10 * time.Minute
	if a.ip.ip == "" {
		keep = 15 * time.Second
	}
	a.ip.until = time.Now().Add(keep)
	return a.ip.ip
}

// readIP lit la ligne « ip= » de la page de diagnostic de Cloudflare ("" : illisible).
func readIP(ctx context.Context, trace string) string {
	if trace == "" {
		return ""
	}
	c := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp4", addr)
		},
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, trace, nil)
	if err != nil {
		return ""
	}
	res, err := c.Do(req)
	if err != nil {
		return ""
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return ""
	}
	lines := bufio.NewScanner(io.LimitReader(res.Body, 8<<10))
	for lines.Scan() {
		if v, ok := strings.CutPrefix(lines.Text(), "ip="); ok {
			if ip, err := netip.ParseAddr(strings.TrimSpace(v)); err == nil && ip.Is4() && ip.IsGlobalUnicast() && !ip.IsPrivate() {
				return ip.String()
			}
		}
	}
	return ""
}
