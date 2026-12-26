package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/update"
	"github.com/flocom/supplyharbor/internal/web"
)

// releases publie la version 99.0.0 sur un faux GitHub.
func releases(t *testing.T) string {
	body := []byte("#!/bin/sh\necho 99.0.0\n")
	h := sha256.Sum256(body)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version.json" {
			_ = json.NewEncoder(w).Encode(update.Release{Version: "99.0.0", SHA256: hex.EncodeToString(h[:])})
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// started lance le relais et rend un canal fermé quand il s'arrête de lui-même.
func started(t *testing.T, w *world) (*App, chan struct{}, context.CancelFunc) {
	a, err := Start(w.o)
	if err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	w.target = a.main.Addr().String()
	w.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := a.Run(ctx); err != nil {
			t.Error(err)
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	return a, done, cancel
}

func TestMiseAJourAutomatique(t *testing.T) {
	w := newWorld(t)
	w.o.UpdateBase, w.o.UpdateFirst, w.o.UpdateEvery = releases(t), 5*time.Millisecond, 5*time.Millisecond
	a, done, _ := started(t, w)
	time.Sleep(50 * time.Millisecond)
	d := update.In(w.o.Dir)
	if exists(d.Copy()) {
		t.Fatal("mise à jour pendant l'installation")
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(store.SetSetting(a.db, web.KeyManualUpdate, "1"))
	must(store.SetSetting(a.db, web.KeyInstalled, "1"))
	must(store.SetSetting(a.db, "repere", "avant"))
	time.Sleep(50 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("mise à jour malgré le mode manuel")
	default:
	}
	must(store.SetSetting(a.db, web.KeyManualUpdate, ""))
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("pas de redémarrage")
	}
	image := func() string {
		p, err := d.Choose(Version, true, func(c string) error { return putBack(w.o.Dir, c) })
		must(err)
		return p
	}
	for range 3 {
		if p := image(); !strings.HasSuffix(p, "supplyharbor-99.0.0") {
			t.Fatal(p)
		}
	}
	// La nouvelle version a abîmé la base et ne démarre pas : tout revient comme avant.
	must(os.WriteFile(filepath.Join(w.o.Dir, store.File), []byte("abîmée"), 0o600))
	if p := image(); p != "" {
		t.Fatal(p)
	}
	b, _, _ := started(t, w)
	if store.Setting(b.db, "repere") != "avant" {
		t.Error("base non remise")
	}
	list, err := b.relay.Alerts(10)
	must(err)
	if len(list) != 1 || !strings.Contains(list[0].Text, "99.0.0") {
		t.Errorf("alertes : %+v", list)
	}
	if text, err := b.UpdateNow(context.Background()); err != nil || !strings.Contains(text, "Aucune") {
		t.Error("version ratée reprise : ", text, err)
	}
}

func TestMiseAJourManuelle(t *testing.T) {
	w := newWorld(t)
	w.o.UpdateBase, w.o.UpdateFirst, w.o.UpdateEvery = releases(t), time.Hour, time.Hour
	a, done, _ := started(t, w)
	text, err := a.UpdateNow(context.Background())
	if err != nil || !strings.Contains(text, "99.0.0") {
		t.Fatal(text, err)
	}
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("pas de redémarrage")
	}
	if !exists(update.In(w.o.Dir).Copy()) {
		t.Error("base non copiée")
	}
}
