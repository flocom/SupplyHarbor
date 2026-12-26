package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func open(t *testing.T, path string) *DB {
	t.Helper()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestOpenAndMigrate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dossier avec espace?#%", File)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	db := open(t, path)
	if i, err := os.Stat(path); err != nil || i.Mode().Perm() != 0o600 {
		t.Fatal(i, err)
	}
	for q, want := range map[string]string{"PRAGMA journal_mode": "wal", "PRAGMA synchronous": "2", "PRAGMA foreign_keys": "1"} {
		var got string
		if err := db.QueryRow(q).Scan(&got); err != nil || got != want {
			t.Errorf("%s : %s, %v", q, got, err)
		}
	}
	if err := SetSetting(db, "a", "1"); err != nil {
		t.Fatal(err)
	}
	if err := SetSetting(db, "a", "2"); err != nil || Setting(db, "a") != "2" {
		t.Fatal(err)
	}
	boom := errors.New("boum")
	if err := db.Tx(func(tx *sql.Tx) error { _ = SetSetting(tx, "a", "3"); return boom }); !errors.Is(err, boom) || Setting(db, "a") != "2" {
		t.Error("transaction ratée mais écrite")
	}
	db.Close()
	db = open(t, path) // Rouvrir ne rejoue pas les migrations et garde les données.
	if Setting(db, "a") != "2" {
		t.Error("donnée perdue")
	}
	if err := SetSetting(db, "a", ""); err != nil || Setting(db, "a") != "" {
		t.Error("effacement")
	}
	if _, err := db.Exec("PRAGMA user_version = 999"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := Open(path); err == nil {
		t.Error("base d'une version plus récente ouverte")
	}
}

// Une base de la version 1.0 garde ses données après la mise à jour.
func TestUpgradeFromFirstVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), File)
	all := migrations
	migrations = all[:1]
	db, err := Open(path)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	if err := SetSetting(db, "adresse", "https://a.fr"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db = open(t, path)
	var n int
	if err := db.QueryRow("SELECT count(*) FROM saved").Scan(&n); err != nil || Setting(db, "adresse") != "https://a.fr" {
		t.Fatal(err)
	}
}

// La sauvegarde du jour et celle demandée à la main peuvent tomber au même moment.
func TestBackupsAtTheSameTime(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), File))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	out, errs := t.TempDir(), make(chan error, 8)
	for range cap(errs) {
		go func() {
			_, err := db.Backup(context.Background(), out, "cle-de-test", time.Now(), 7)
			errs <- err
		}()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Error(err)
		}
	}
}

func TestBackup(t *testing.T) {
	dir := t.TempDir()
	db := open(t, filepath.Join(dir, File))
	out := filepath.Join(dir, "sauvegardes")
	day := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for i := range 10 {
		if err := SetSetting(db, "jour", day.AddDate(0, 0, i).Format("02")); err != nil {
			t.Fatal(err)
		}
		for range 2 { // Deux fois le même jour : remplacée.
			if _, err := db.Backup(context.Background(), out, "cle-de-test", day.AddDate(0, 0, i), 7); err != nil {
				t.Fatal(err)
			}
		}
	}
	list, err := Backups(out)
	if err != nil || len(list) != 7 || list[0] != "supplyharbor-2026-01-10.db" || list[6] != "supplyharbor-2026-01-04.db" {
		t.Fatal(list, err)
	}
	entries, _ := os.ReadDir(out)
	if len(entries) != 7 {
		t.Errorf("%d fichiers", len(entries))
	}
	copied := open(t, filepath.Join(out, list[0]))
	if Setting(copied, "jour") != "10" {
		t.Error("contenu de la sauvegarde")
	}
}
