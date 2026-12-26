package cloudflare

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	fakes "github.com/flocom/supplyharbor/internal/fake"
)

var (
	aud1 = strings.Repeat("a1", 32)
	aud2 = strings.Repeat("b2", 32)
)

func TestGate(t *testing.T) {
	cf := fakes.NewAccess()
	defer cf.Close()
	now := time.Now()
	g := &Gate{Base: cf.URL, Now: func() time.Time { return now }}
	ctx, a := context.Background(), Access{Team: fakes.Team, AUD: aud1}
	const me = "Moi@Exemple.fr"
	ok := func(what, token string) {
		t.Helper()
		if email, err := g.Check(ctx, a, token); err != nil || email != "moi@exemple.fr" {
			t.Fatalf("%s : %q %v", what, email, err)
		}
	}
	no := func(what, token string) {
		t.Helper()
		if email, err := g.Check(ctx, a, token); err == nil || email != "" {
			t.Fatalf("%s accepté (%q)", what, email)
		}
	}
	set := func(k string, v any) func(h, b map[string]any) { return func(_, b map[string]any) { b[k] = v } }
	good := cf.Sign(aud1, me, nil)
	ok("preuve valable", good)
	ok("audience seule", cf.Sign(aud1, me, set("aud", aud1)))

	no("absence", "")
	no("texte", "a.b.c")
	no("autre application", cf.Sign(aud2, me, nil))
	no("autre équipe", cf.Sign(aud1, me, set("iss", "https://autre.cloudflareaccess.com")))
	no("expirée", cf.Sign(aud1, me, set("exp", now.Unix()-1)))
	no("sans fin", cf.Sign(aud1, me, set("exp", nil)))
	no("future", cf.Sign(aud1, me, set("nbf", now.Unix()+600)))
	no("jeton de service", cf.Sign(aud1, "", nil))
	for _, alg := range []string{"none", "HS256", ""} {
		no("algorithme "+alg, cf.Sign(aud1, me, func(h, _ map[string]any) { h["alg"] = alg }))
	}
	p, q := strings.Split(good, "."), strings.Split(cf.Sign(aud1, "pirate@exemple.fr", nil), ".")
	no("contenu échangé", p[0]+"."+q[1]+"."+p[2])
	no("sans signature", p[0]+"."+p[1]+".")
	other := fakes.NewAccess() // Même nom de clé, autre clé.
	defer other.Close()
	no("autre signataire", other.Sign(aud1, me, nil))

	// Une clé neuve est lue toute seule, mais un nom inconnu ne fait pas lire les clés à chaque fois.
	cf.Rotate()
	now = now.Add(time.Minute)
	ok("clé neuve", cf.Sign(aud1, me, nil))
	no("ancienne clé retirée", good)
	n := cf.Reads()
	for range 20 {
		no("clé inconnue", cf.Sign(aud1, me, func(h, _ map[string]any) { h["kid"] = "inventee" }))
	}
	if cf.Reads() > n+1 {
		t.Fatalf("%d lectures des clés", cf.Reads()-n)
	}

	// Une panne des clés est supportée un moment, pas toujours.
	cf.Down(true)
	long := set("exp", now.Unix()+7*24*3600)
	now = now.Add(7 * time.Hour)
	ok("clés gardées", cf.Sign(aud1, me, long))
	now = now.Add(24 * time.Hour)
	no("clés trop vieilles", cf.Sign(aud1, me, long))
}

// accessAPI imite la partie Access de l'API.
type accessAPI struct {
	t     *testing.T
	org   any
	orgIs [2]int // statut et code d'une erreur
	idps  []any
	apps  []any
	posts []map[string]any
	other int // écritures interdites
}

func (f *accessAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(v any) {
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": v, "result_info": map[string]any{"total_pages": 1}})
	}
	switch {
	case r.Method == "GET" && r.URL.Path == "/accounts/a1/access/organizations":
		if f.orgIs[0] != 0 {
			w.WriteHeader(f.orgIs[0])
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []any{map[string]any{"code": f.orgIs[1]}}})
			return
		}
		reply(f.org)
	case r.Method == "GET" && r.URL.Path == "/accounts/a1/access/identity_providers":
		reply(f.idps)
	case r.Method == "GET" && r.URL.Path == "/accounts/a1/access/apps":
		reply(f.apps)
	case r.Method == "POST" && r.URL.Path == "/accounts/a1/access/apps":
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		f.posts = append(f.posts, in)
		reply(map[string]any{"aud": aud1})
	default:
		f.other++
		w.WriteHeader(404)
	}
}

func TestProtect(t *testing.T) {
	const me = "moi@exemple.fr"
	f := &accessAPI{t: t, org: map[string]any{"auth_domain": fakes.Team}, idps: []any{map[string]any{"id": "i1"}}}
	s := httptest.NewServer(f)
	defer s.Close()
	c := New(s.URL)
	do := func() (Access, error) { return c.Protect(context.Background(), secret, zone, host, " Moi@exemple.fr ") }

	f.apps = []any{map[string]any{"name": "Autre", "type": "self_hosted", "aud": aud2, "destinations": []any{map[string]any{"type": "public", "uri": "autre.site1.fr/admin"}}}}
	a, err := do()
	if err != nil || a != (Access{Team: fakes.Team, AUD: aud1}) || len(f.posts) != 1 {
		t.Fatalf("%+v %v %v", a, err, f.posts)
	}
	b, _ := json.Marshal(f.posts[0])
	for _, x := range []string{`"destinations":[{"type":"public","uri":"supply.site1.fr/admin"}]`, `"include":[{"email":{"email":"` + me + `"}}]`, `"decision":"allow"`, `"type":"self_hosted"`} {
		if !strings.Contains(string(b), x) {
			t.Fatalf("%s absent de %s", x, b)
		}
	}

	app := func(email string, more map[string]any) map[string]any {
		p := map[string]any{"decision": "allow", "include": []any{map[string]any{"email": map[string]any{"email": email}}}}
		for k, v := range more {
			p[k] = v
		}
		return map[string]any{"name": "Déjà là", "type": "self_hosted", "aud": aud2, "domain": host + "/admin", "policies": []any{p}}
	}
	// La même application, laissée par un essai interrompu, est reprise telle quelle.
	f.apps, f.posts = []any{app(me, nil)}, nil
	if a, err = do(); err != nil || a.AUD != aud2 || len(f.posts) != 0 {
		t.Fatalf("%+v %v", a, err)
	}
	// Une application plus ouverte, ou différente, n'est ni reprise ni modifiée.
	for _, x := range []map[string]any{app("autre@exemple.fr", nil), app(me, map[string]any{"decision": "bypass"}), app(me, map[string]any{"include": []any{map[string]any{"everyone": map[string]any{}}}}), app(me, map[string]any{"require": []any{map[string]any{}}})} {
		f.apps = []any{x}
		var conflict *ConflictError
		if _, err = do(); !errors.As(err, &conflict) || !strings.Contains(err.Error(), "Déjà là") {
			t.Fatal(err)
		}
	}
	f.apps, f.idps = nil, nil
	if _, err = do(); err == nil || !strings.Contains(err.Error(), "One-time PIN") {
		t.Fatal(err)
	}
	for _, x := range [][2]int{{404, 0}, {403, 9999}} {
		f.orgIs = x
		if _, err = do(); err == nil || !strings.Contains(err.Error(), "Zero Trust n'est pas encore activé") {
			t.Fatal(err)
		}
	}
	f.orgIs = [2]int{403, 10000}
	if _, err = do(); err == nil || !strings.Contains(err.Error(), rightOrg) || strings.Contains(err.Error(), secret) {
		t.Fatal(err)
	}
	if len(f.posts) != 0 || f.other != 0 {
		t.Fatalf("écritures : %v, %d autres", f.posts, f.other)
	}
	if _, err = c.Protect(context.Background(), secret, zone, host, "pas un e-mail"); err == nil {
		t.Fatal("e-mail invalide accepté")
	}
}

func TestNewAccess(t *testing.T) {
	for _, team := range []string{"equipe-essai", fakes.Team, " https://" + fakes.Team + "/cdn-cgi/x "} {
		if a, err := NewAccess(team, " "+strings.ToUpper(aud1)); err != nil || a != (Access{Team: fakes.Team, AUD: aud1}) {
			t.Errorf("%q : %+v %v", team, a, err)
		}
	}
	for _, x := range [][2]string{{"", aud1}, {"pirate.exemple.fr", aud1}, {"x.cloudflareaccess.com.pirate.fr", aud1}, {"a@b", aud1}, {"equipe", "abc"}} {
		if _, err := NewAccess(x[0], x[1]); err == nil {
			t.Errorf("%v accepté", x)
		}
	}
	z, ok := ZoneOf([]Zone{{Name: "exemple.fr"}, {Name: "sous.exemple.fr"}, {Name: "mple.fr"}}, "relais.sous.exemple.fr")
	if !ok || z.Name != "sous.exemple.fr" {
		t.Error(z, ok)
	}
	if _, ok = ZoneOf([]Zone{{Name: "mple.fr"}}, "exemple.fr"); ok {
		t.Error("domaine voisin accepté")
	}
}
