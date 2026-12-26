// Package app fait vivre le relais : dossier /data, serveurs, tunnels, installation et commandes.
package app

import (
	"crypto/hmac"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/vault"
	"github.com/flocom/supplyharbor/internal/web"
)

const (
	lockFile   = ".verrou"
	backupDir  = "sauvegardes"
	beforeName = "avant-restauration.db"
	beforeKey  = "avant-restauration-cle.txt"
	keyCheck   = "controle_cle"
)

var errRunning = errors.New("le relais tourne déjà avec ce dossier")

// takeLock réserve /data pour un seul processus. Le verrou disparaît avec lui, même après un arrêt brutal.
func takeLock(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, lockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("le dossier %s n'est pas accessible en écriture : %w", dir, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errRunning
	}
	return f, nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, os.ErrNotExist)
}

func check(v *vault.Vault) string { return v.MAC("controle", []byte("supplyharbor")) }

const (
	missingKey = "La base existe, mais sa clé de chiffrement (" + vault.KeyFile + ") a disparu de /data. Le relais ne démarre pas, car il ne pourrait plus lire vos secrets. " + bringBack
	wrongKey   = "La clé de chiffrement de /data (" + vault.KeyFile + ") n'est pas celle de cette base. " + bringBack
	bringBack  = "Restaurez une sauvegarde, elle contient la bonne clé. Cette commande les liste :\n" +
		"  docker compose stop\n  docker compose run --rm supplyharbor restaurer\n" +
		"Si vous avez gardé le fichier de clé, vous pouvez aussi le remettre sans toucher à la base :\n" +
		"  docker compose run --rm -T supplyharbor restaurer-cle < cle-secrete.txt\n  docker compose up -d"
)

// openData ouvre la clé et la base. Avec create, un dossier vide est préparé.
func openData(dir string, create bool) (*vault.Vault, *store.DB, error) {
	path := filepath.Join(dir, store.File)
	known := exists(path)
	if !known && !create {
		return nil, nil, errors.New("le relais n'a pas encore démarré une première fois : docker compose up -d --build")
	}
	v, err := vault.Load(dir)
	if errors.Is(err, vault.ErrMissing) {
		if known {
			return nil, nil, errors.New(missingKey)
		}
		v, err = vault.Create(dir)
	}
	if err != nil {
		return nil, nil, err
	}
	db, err := store.Open(path)
	if err != nil {
		return nil, nil, err
	}
	switch got := store.Setting(db, keyCheck); {
	case got == "" && store.Setting(db, web.KeyInstalled) == "":
		err = store.SetSetting(db, keyCheck, check(v))
	case !hmac.Equal([]byte(got), []byte(check(v))):
		err = errors.New(wrongKey)
	}
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	return v, db, nil
}
