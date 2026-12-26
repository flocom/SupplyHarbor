package vault

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestKeyFile(t *testing.T) {
	dir := t.TempDir()
	if _, err := Load(dir); !errors.Is(err, ErrMissing) {
		t.Fatal("clé absente : ", err)
	}
	v, err := Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, KeyFile)
	if i, _ := os.Stat(path); i.Mode().Perm() != 0o600 {
		t.Errorf("droits %o", i.Mode().Perm())
	}
	if _, err := Create(dir); err == nil {
		t.Error("clé existante écrasée")
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	same, err := Load(dir)
	if err != nil || same.Text() != v.Text() {
		t.Fatal("relecture : ", err)
	}
	if i, _ := os.Stat(path); i.Mode().Perm() != 0o600 {
		t.Error("droits non rétablis")
	}
	for _, bad := range []string{"", "abc", strings.Repeat("z", 64), v.Text() + "00"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("clé %q acceptée", bad)
		}
	}
}

func TestSeal(t *testing.T) {
	v, err := Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	other, _ := Create(t.TempDir())
	a, b := v.Seal("access:1", "secret"), v.Seal("access:1", "secret")
	if a == b || strings.Contains(a, "secret") {
		t.Error("chiffrement prévisible")
	}
	if got, err := v.Open("access:1", a); err != nil || got != "secret" {
		t.Fatal(got, err)
	}
	if _, err := v.Open("access:2", a); err == nil {
		t.Error("secret déplacé vers un autre compte et accepté")
	}
	if _, err := other.Open("access:1", a); err == nil {
		t.Error("ouvert avec une autre clé")
	}
	for _, bad := range []string{"%%", "YWJj", a[:len(a)-8] + "AAAAAAA="} {
		if _, err := v.Open("access:1", bad); err == nil {
			t.Errorf("%q accepté", bad)
		}
	}
	if v.Seal("x", "") != "" {
		t.Error("vide")
	}
	if v.MAC("a", []byte("x")) == v.MAC("b", []byte("x")) || v.MAC("a", []byte("x")) == other.MAC("a", []byte("x")) {
		t.Error("empreintes identiques")
	}
}
