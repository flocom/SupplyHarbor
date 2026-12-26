package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{{"1.0.1", "1.0.0", true}, {"1.10.0", "1.9.9", true}, {"2.0.0", "1.9.9", true}, {"1.0.0", "1.0.0", false}, {"0.9.9", "1.0.0", false}, {"", "1.0.0", false}, {"../x", "1.0.0", false}, {"1.0.1", "essai", false}} {
		if Newer(c.a, c.b) != c.want {
			t.Errorf("%s > %s", c.a, c.b)
		}
	}
}

func publish(t *testing.T, version, reports string) (Source, *Release) {
	body := []byte("#!/bin/sh\necho " + reports + "\n")
	h := sha256.Sum256(body)
	r := &Release{version, hex.EncodeToString(h[:])}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/version.json" {
			_ = json.NewEncoder(w).Encode(r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return Source{Base: srv.URL}, r
}

func install(t *testing.T, d Dir, version string) {
	t.Helper()
	src, _ := publish(t, version, version)
	r, err := src.Latest(context.Background())
	if err != nil || !d.Wanted(r, "1.0.0") {
		t.Fatal(err, "version non voulue")
	}
	if err := d.Download(context.Background(), src, r); err != nil {
		t.Fatal(err)
	}
	if err := d.Prepare(r); err != nil {
		t.Fatal(err)
	}
}

func never(t *testing.T) func(string) error {
	return func(string) error { t.Error("base remise à tort"); return nil }
}

func choose(t *testing.T, d Dir, image string, server bool, undo func(string) error) string {
	t.Helper()
	p, err := d.Choose(image, server, undo)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInstallAndConfirm(t *testing.T) {
	d := In(t.TempDir())
	if p := choose(t, d, "1.0.0", true, never(t)); p != "" {
		t.Fatal(p)
	}
	install(t, d, "1.1.0")
	if p := choose(t, d, "1.0.0", true, never(t)); p != d.bin("1.1.0") {
		t.Fatal(p)
	}
	if !d.Confirm("1.1.0") || d.Confirm("1.1.0") {
		t.Fatal("confirmation")
	}
	for range 10 { // Une fois confirmée, les redémarrages ne comptent plus.
		if p := choose(t, d, "1.0.0", true, never(t)); p != d.bin("1.1.0") {
			t.Fatal(p)
		}
	}
	install(t, d, "1.2.0")
	choose(t, d, "1.0.0", true, never(t))
	d.Confirm("1.2.0")
	if _, err := os.Stat(d.bin("1.1.0")); err == nil {
		t.Error("ancienne version gardée")
	}
	if p := choose(t, d, "1.3.0", true, never(t)); p != "" { // Image reconstruite, plus récente.
		t.Error(p)
	}
}

func TestBrokenVersionRollsBack(t *testing.T) {
	d := In(t.TempDir())
	install(t, d, "1.1.0")
	choose(t, d, "1.0.0", true, never(t))
	d.Confirm("1.1.0")
	install(t, d, "1.2.0")
	for range maxStarts {
		if p := choose(t, d, "1.0.0", true, never(t)); p != d.bin("1.2.0") {
			t.Fatal(p)
		}
		for range 5 { // Les autres commandes, dont le contrôle de santé, ne comptent pas.
			choose(t, d, "1.0.0", false, never(t))
		}
	}
	undone := 0
	undo := func(c string) error {
		if c != d.Copy() {
			t.Error(c)
		}
		undone++
		return nil
	}
	if p := choose(t, d, "1.0.0", true, undo); p != d.bin("1.1.0") || undone != 1 {
		t.Fatal(p, undone)
	}
	if d.Failed() != "1.2.0" || d.Wanted(Release{Version: "1.2.0"}, "1.1.0") || !d.Wanted(Release{Version: "1.2.1"}, "1.1.0") {
		t.Error("une version ratée ne doit pas revenir, la suivante oui")
	}
}

func TestDamagedFile(t *testing.T) {
	d := In(t.TempDir())
	install(t, d, "1.1.0")
	choose(t, d, "1.0.0", true, never(t))
	d.Confirm("1.1.0")
	if err := os.WriteFile(d.bin("1.1.0"), []byte("x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if p, err := d.Choose("1.0.0", true, never(t)); err == nil || p != "" {
		t.Error("fichier abîmé lancé")
	}
}

func TestBadDownload(t *testing.T) {
	d := In(t.TempDir())
	src, r := publish(t, "1.1.0", "1.1.0")
	r.SHA256 = hex.EncodeToString(make([]byte, 32))
	if err := d.Download(context.Background(), src, *r); err == nil {
		t.Error("mauvaise empreinte acceptée")
	}
	src, r = publish(t, "1.1.0", "9.9.9")
	if err := d.Download(context.Background(), src, *r); err == nil {
		t.Error("mauvaise version acceptée")
	}
	if _, err := os.Stat(d.bin("1.1.0")); err == nil {
		t.Error("fichier refusé, mais gardé")
	}
	r.Version = "../../x"
	if _, err := src.Latest(context.Background()); err == nil {
		t.Error("nom de version dangereux accepté")
	}
}
