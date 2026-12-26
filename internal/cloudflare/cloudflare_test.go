package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const secret = "jeton-tres-secret-123456"

type fake struct {
	t        *testing.T
	mu       sync.Mutex
	log      []string
	dns      []record
	tunnels  map[string]bool
	ingress  []string
	tokenIn  bool              // jeton du tunnel donné à la création
	fail     map[string][2]int // "METHODE motif" → statut HTTP, code Cloudflare
	n        int
	putCount int
}

func start(t *testing.T) (*fake, *Client) {
	f := &fake{t: t, tunnels: map[string]bool{}, tokenIn: true, fail: map[string][2]int{}}
	s := httptest.NewServer(f)
	t.Cleanup(s.Close)
	return f, New(s.URL)
}

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, r.Method+" "+r.URL.Path)
	reply := func(status int, result any, pages int, codes ...int) {
		errs := []map[string]any{}
		for _, c := range codes {
			errs = append(errs, map[string]any{"code": c, "message": "refus pour " + r.Header.Get("Authorization")})
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": status < 300, "errors": errs, "result": result, "result_info": map[string]any{"total_pages": pages}})
	}
	if r.Header.Get("Authorization") != "Bearer "+secret {
		reply(400, nil, 0, 6003)
		return
	}
	for k, v := range f.fail {
		m, p, _ := strings.Cut(k, " ")
		if m == r.Method && strings.Contains(r.URL.Path, p) {
			reply(v[0], nil, 0, v[1])
			return
		}
	}
	var in struct {
		Name, Type, Content string
		Proxied             bool
		ConfigSrc           string `json:"config_src"`
		Config              struct {
			Ingress []struct{ Hostname, Service string }
		}
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	path := r.URL.Path
	id := path[strings.LastIndex(path, "/")+1:]
	switch {
	case path == "/zones":
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		z := func(i int, status string) map[string]any {
			return map[string]any{"id": fmt.Sprint("z", i), "name": fmt.Sprintf("Site%d.fr", i), "status": status, "account": map[string]any{"id": "a1", "name": "Moi"}}
		}
		reply(200, [][]map[string]any{{z(1, "active"), z(2, "pending")}, {z(3, "active")}}[page-1], 2)
	case strings.HasSuffix(path, "/dns_records") && r.Method == "GET":
		out := []record{}
		for _, d := range f.dns {
			if d.Name == r.URL.Query().Get("name.exact") {
				out = append(out, d)
			}
		}
		reply(200, out, 1)
	case strings.HasSuffix(path, "/dns_records") && r.Method == "POST":
		if !in.Proxied {
			f.t.Error("enregistrement non protégé par Cloudflare")
		}
		f.dns = append(f.dns, record{ID: "d9", Name: in.Name, Type: in.Type, Content: in.Content})
		reply(200, map[string]any{"id": "d9"}, 0)
	case strings.HasSuffix(path, "/cfd_tunnel") && r.Method == "POST":
		if in.ConfigSrc != "cloudflare" || !strings.HasPrefix(in.Name, "supplyharbor-") {
			f.t.Errorf("tunnel mal demandé : %+v", in)
		}
		f.n++
		tid := fmt.Sprint("t", f.n)
		f.tunnels[tid] = true
		res := map[string]any{"id": tid}
		if f.tokenIn {
			res["token"] = "run-" + tid
		}
		reply(200, res, 0)
	case strings.HasSuffix(path, "/token"):
		reply(200, "run-lu", 0)
	case strings.HasSuffix(path, "/configurations") && r.Method == "PUT":
		f.putCount++
		f.ingress = nil
		for _, i := range in.Config.Ingress {
			f.ingress = append(f.ingress, i.Hostname+">"+i.Service)
		}
		reply(200, map[string]any{}, 0)
	case r.Method == "DELETE" && strings.Contains(path, "/cfd_tunnel/"):
		delete(f.tunnels, id)
		reply(200, map[string]any{}, 0)
	case r.Method == "DELETE" && strings.Contains(path, "/dns_records/"):
		for i, d := range f.dns {
			if d.ID == id {
				f.dns = append(f.dns[:i], f.dns[i+1:]...)
				break
			}
		}
		reply(200, map[string]any{}, 0)
	default:
		f.t.Errorf("appel inattendu : %s %s", r.Method, path)
		reply(404, nil, 0, 7003)
	}
}

func (f *fake) wrote() []string {
	var out []string
	for _, l := range f.log {
		if !strings.HasPrefix(l, "GET ") {
			out = append(out, l)
		}
	}
	return out
}

var zone = Zone{ID: "z1", Name: "site1.fr", AccountID: "a1"}

const (
	host    = "supply.site1.fr"
	service = "http://127.0.0.1:8787"
)

func create(c *Client, h string, old *Tunnel) (Tunnel, error) {
	return c.Create(context.Background(), secret, zone, h, service, old)
}

func TestZones(t *testing.T) {
	_, c := start(t)
	z, err := c.Zones(context.Background(), " "+secret+"\n")
	if err != nil || len(z) != 2 || z[0].Name != "site1.fr" || z[1].ID != "z3" || z[0].AccountID != "a1" {
		t.Fatalf("%v %v", z, err)
	}
}

func TestCreate(t *testing.T) {
	for _, inline := range []bool{true, false} {
		f, c := start(t)
		f.tokenIn = inline
		got, err := create(c, "Supply.Site1.fr.", nil)
		if err != nil {
			t.Fatal(err)
		}
		if got.ID != "t1" || got.AccountID != "a1" || got.Host != host || !strings.HasPrefix(got.Token, "run-") {
			t.Fatalf("%+v", got)
		}
		if strings.Join(f.ingress, " ") != host+">"+service+" >http_status:404" {
			t.Fatal(f.ingress)
		}
		if len(f.dns) != 1 || f.dns[0].Content != "t1.cfargotunnel.com" || f.dns[0].Type != "CNAME" {
			t.Fatalf("%+v", f.dns)
		}
	}
}

func TestDNSTaken(t *testing.T) {
	// Vu avant : rien n'est créé.
	for _, typ := range []string{"A", "TXT", "CNAME"} {
		f, c := start(t)
		f.dns = []record{{ID: "d1", Name: host, Type: typ, Content: "ailleurs.example"}}
		_, err := create(c, host, nil)
		var taken *TakenError
		if !errors.As(err, &taken) || taken.Host != host || taken.Type != typ {
			t.Fatal(err)
		}
		if w := f.wrote(); len(w) != 0 {
			t.Fatal("écriture inattendue", w)
		}
	}
	// Apparu entre la lecture et la création : tunnel neuf retiré, enregistrement intact.
	for _, code := range []int{81053, 81057, 81058} {
		f, c := start(t)
		f.fail["POST /dns_records"] = [2]int{400, code}
		_, err := create(c, host, nil)
		var taken *TakenError
		if !errors.As(err, &taken) {
			t.Fatal(err)
		}
		if len(f.tunnels) != 0 {
			t.Fatal("tunnel laissé derrière")
		}
	}
}

func TestCleanup(t *testing.T) {
	for _, k := range []string{"PUT /configurations", "POST /dns_records"} {
		f, c := start(t)
		f.dns = []record{{ID: "d1", Name: "www.site1.fr", Type: "A", Content: "192.0.2.1"}}
		f.fail[k] = [2]int{500, 1}
		if _, err := create(c, host, nil); err == nil {
			t.Fatal("erreur attendue")
		}
		if f.n != 1 || len(f.tunnels) != 0 || len(f.dns) != 1 {
			t.Fatalf("%s : %v %v", k, f.tunnels, f.dns)
		}
	}
}

func TestReuse(t *testing.T) {
	f, c := start(t)
	f.tunnels["vieux"] = true
	old := &Tunnel{ID: "vieux", AccountID: "a1", Token: "run-vieux", Host: "ancien.site1.fr"}
	got, err := create(c, host, old)
	if err != nil || got.ID != "vieux" || got.Token != "run-vieux" || got.Host != host || f.n != 0 {
		t.Fatalf("%+v %v", got, err)
	}
	want := "ancien.site1.fr>" + service + " " + host + ">" + service + " >http_status:404"
	if strings.Join(f.ingress, " ") != want {
		t.Fatal(f.ingress)
	}
	// Rejouer : le CNAME pointe déjà vers ce tunnel, il est accepté sans être recréé.
	if _, err := create(c, host, old); err != nil || len(f.dns) != 1 {
		t.Fatal(err, f.dns)
	}
	// Un échec ne supprime jamais l'ancien tunnel.
	f.fail["POST /dns_records"] = [2]int{500, 1}
	if _, err := create(c, "autre.site1.fr", old); err == nil || !f.tunnels["vieux"] {
		t.Fatal("ancien tunnel perdu")
	}
	// Autre compte : tunnel neuf.
	delete(f.fail, "POST /dns_records")
	got, err = create(c, "troisieme.site1.fr", &Tunnel{ID: "x", AccountID: "a2", Host: "y.fr"})
	if err != nil || got.ID != "t1" {
		t.Fatalf("%+v %v", got, err)
	}
	// Ancien tunnel supprimé chez Cloudflare : tunnel neuf.
	f2, c2 := start(t)
	f2.fail["PUT /cfd_tunnel/disparu/"] = [2]int{404, 1003}
	got, err = create(c2, host, &Tunnel{ID: "disparu", AccountID: "a1", Token: "x", Host: "ancien.site1.fr"})
	if err != nil || got.ID != "t1" {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestErrorsAreClearAndSafe(t *testing.T) {
	for k, right := range map[string]string{"GET /zones": rightZone, "GET /dns_records": rightDNS, "POST /cfd_tunnel": rightTunnel, "PUT /configurations": rightTunnel, "POST /dns_records": rightDNS} {
		f, c := start(t)
		f.fail[k] = [2]int{403, 10000}
		var err error
		if k == "GET /zones" {
			_, err = c.Zones(context.Background(), secret)
		} else {
			_, err = create(c, host, nil)
		}
		if err == nil || !strings.HasSuffix(err.Error(), "ici : "+right+".") {
			t.Fatalf("%s : %v", k, err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatal("jeton dans l'erreur")
		}
	}
	_, c := start(t)
	for _, tok := range []string{"mauvais-jeton-000", "court", "avec espace 12345"} {
		_, err := c.Zones(context.Background(), tok)
		if err == nil || strings.Contains(err.Error(), tok) {
			t.Fatal(err)
		}
	}
	dead := New("http://127.0.0.1:1")
	if _, err := dead.Zones(context.Background(), secret); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatal(err)
	}
}

func TestBadHost(t *testing.T) {
	f, c := start(t)
	for _, h := range []string{"", "autre.fr", "xsite1.fr", "-a.site1.fr", "a b.site1.fr", "*.site1.fr", "é.site1.fr", "a..site1.fr"} {
		if _, err := create(c, h, nil); err == nil {
			t.Errorf("%q accepté", h)
		}
	}
	if len(f.log) != 0 {
		t.Fatal("appels inutiles", f.log)
	}
}

func TestTokenURL(t *testing.T) {
	u, err := url.Parse(TokenURL)
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Query().Get("permissionGroupKeys"); got != `[{"key":"argotunnel","type":"edit"},{"key":"dns","type":"edit"},{"key":"zone","type":"read"},{"key":"access","type":"edit"},{"key":"access_acct","type":"read"}]` {
		t.Fatal(got)
	}
	if u.Query().Get("accountId") != "*" || u.Query().Get("name") != "SupplyHarbor" {
		t.Fatal(u.RawQuery)
	}
}
