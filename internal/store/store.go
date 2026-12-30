// Package store ouvre la base SQLite et ses migrations.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // pilote SQLite en Go pur
)

// File est le nom de la base dans /data.
const File = "supplyharbor.db"

//go:embed schema.sql
var schema string

//go:embed journal.sql
var journal string

// migrations s'ajoutent à la fin, jamais modifiées après une version publiée.
var migrations = []string{schema, `
CREATE INDEX orders_account ON orders(account_id, created_at);
-- Appels évités grâce au cache et à la fusion des lectures.
CREATE TABLE saved (
  day        TEXT NOT NULL,
  account_id INTEGER NOT NULL,
  shop_id    INTEGER NOT NULL,
  n          INTEGER NOT NULL,
  PRIMARY KEY (day, account_id, shop_id)
) WITHOUT ROWID;`, journal}

// DB est la base ouverte.
type DB struct {
	*sql.DB
	Path   string
	backup sync.Mutex // une sauvegarde à la fois : elles passent par le même fichier provisoire
}

// Q réunit *sql.DB et *sql.Tx.
type Q interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// Open ouvre la base et applique les migrations.
func Open(path string) (*DB, error) {
	// synchronous=FULL : une intention d'achat écrite doit survivre à une coupure de courant.
	q := url.Values{}
	for _, p := range []string{"journal_mode(WAL)", "synchronous(FULL)", "busy_timeout(15000)", "foreign_keys(ON)", "cache_size(-8000)"} {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate")
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	s := &DB{DB: db, Path: path}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("base de données : %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *DB) migrate() error {
	var v int
	if err := s.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		return err
	}
	if v > len(migrations) {
		return errors.New("cette base vient d'une version plus récente de SupplyHarbor")
	}
	for ; v < len(migrations); v++ {
		err := s.Tx(func(tx *sql.Tx) error {
			if _, err := tx.Exec(migrations[v]); err != nil {
				return err
			}
			_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", v+1))
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// Tx exécute fn dans une transaction d'écriture.
func (s *DB) Tx(fn func(tx *sql.Tx) error) error {
	tx, err := s.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // sans effet après Commit
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Setting lit un réglage (” s'il n'existe pas).
func Setting(q Q, key string) string {
	var v string
	if err := q.QueryRow("SELECT value FROM settings WHERE key = ?", key).Scan(&v); err != nil {
		return ""
	}
	return v
}

// SetSetting écrit un réglage (” l'efface).
func SetSetting(q Q, key, value string) error {
	if value == "" {
		_, err := q.Exec("DELETE FROM settings WHERE key = ?", key)
		return err
	}
	_, err := q.Exec("INSERT INTO settings(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", key, value)
	return err
}

// BackupKey est la clé de chiffrement, écrite dans les sauvegardes et jamais dans la base en service.
const BackupKey = "cle_secrete"

// Backup écrit une copie cohérente de la base, avec sa clé, et garde les « keep » dernières.
func (s *DB) Backup(ctx context.Context, dir, secret string, now time.Time, keep int) (string, error) {
	s.backup.Lock()
	defer s.backup.Unlock()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	name := filepath.Join(dir, "supplyharbor-"+now.Format("2006-01-02")+".db")
	tmp := name + ".tmp"
	_ = os.Remove(tmp)
	if _, err := s.ExecContext(ctx, "VACUUM INTO ?", tmp); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return "", err
	}
	if err := addKey(ctx, tmp, secret); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if err := os.Rename(tmp, name); err != nil {
		return "", err
	}
	files, err := Backups(dir)
	if err != nil {
		return "", err
	}
	for i, f := range files {
		if i >= keep {
			_ = os.Remove(filepath.Join(dir, f))
		}
	}
	return name, nil
}

func addKey(ctx context.Context, path, secret string) error {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "INSERT OR REPLACE INTO settings(key, value) VALUES(?, ?)", BackupKey, secret)
	return errors.Join(err, db.Close())
}

// Backups liste les sauvegardes, la plus récente d'abord.
func Backups(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "supplyharbor-") && strings.HasSuffix(e.Name(), ".db") {
			out = append(out, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(out)))
	return out, nil
}
