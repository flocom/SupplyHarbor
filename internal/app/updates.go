package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/update"
	"github.com/flocom/supplyharbor/internal/web"
)

// updateBase est la dernière publication GitHub.
const updateBase = "https://github.com/flocom/SupplyHarbor/releases/latest/download"

// Launch passe la main à la version la plus récente installée dans /data, pour toutes les
// commandes. Elle revient si celle de l'image convient.
func Launch(o Options, args []string, out io.Writer) {
	if os.Getenv(update.Guard) != "" {
		return
	}
	server := len(args) == 0 || args[0] == "serveur"
	path, err := update.In(o.Dir).Choose(Version, server, func(c string) error { return putBack(o.Dir, c) })
	if err == nil && path != "" {
		err = syscall.Exec(path, append([]string{"supplyharbor"}, args...), append(os.Environ(), update.Guard+"=1"))
	}
	if err != nil {
		fmt.Fprintln(out, "Mise à jour ignorée : "+err.Error())
	}
}

// putBack remet la copie de la base faite avant une mise à jour qui n'a pas démarré.
func putBack(dir, copied string) error {
	if !exists(copied) {
		return nil
	}
	path := filepath.Join(dir, store.File)
	for _, s := range []string{"-wal", "-shm"} { // Le journal appartient à la base remplacée.
		if err := os.Remove(path + s); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.Rename(copied, path)
}

func (a *App) source() update.Source {
	return update.Source{Base: a.o.UpdateBase, HTTP: &http.Client{Timeout: 5 * time.Minute}}
}

// watchUpdates cherche une nouvelle version toutes les heures, jusqu'à l'arrêt.
func (a *App) watchUpdates(ctx context.Context) {
	if a.o.UpdateBase == "" {
		return
	}
	wait := a.o.UpdateFirst
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		wait = a.o.UpdateEvery
		if !a.web.Installed() || store.Setting(a.db, web.KeyManualUpdate) != "" {
			continue
		}
		r, err := a.source().Latest(ctx)
		if err == nil && update.In(a.o.Dir).Wanted(r, Version) {
			err = a.install(ctx, r)
		}
		if err != nil && ctx.Err() == nil {
			a.log.Warn("mise à jour", "erreur", err.Error())
		}
	}
}

// install télécharge une version, puis demande un redémarrage. Les appels en cours se terminent.
func (a *App) install(ctx context.Context, r update.Release) error {
	if !a.updating.TryLock() {
		return errors.New("une mise à jour est déjà en cours")
	}
	defer a.updating.Unlock()
	if err := update.In(a.o.Dir).Download(ctx, a.source(), r); err != nil {
		return err
	}
	a.log.Info("nouvelle version prête : redémarrage", "version", r.Version)
	select {
	case a.next <- r:
	default:
	}
	return nil
}

// switchTo copie la base au repos et met la version à l'essai. Le conteneur redémarre ensuite.
func (a *App) switchTo(r update.Release) error {
	d := update.In(a.o.Dir)
	_ = os.Remove(d.Copy())
	if _, err := a.db.Exec("VACUUM INTO ?", d.Copy()); err != nil {
		return err
	}
	if err := os.Chmod(d.Copy(), 0o600); err != nil {
		return err
	}
	return d.Prepare(r)
}

// UpdateNow : voir web.Host.
func (a *App) UpdateNow(ctx context.Context) (string, error) {
	if a.o.UpdateBase == "" {
		return "", errors.New("les mises à jour sont coupées")
	}
	r, err := a.source().Latest(ctx)
	if err != nil {
		return "", err
	}
	if !update.In(a.o.Dir).Wanted(r, Version) {
		return "Aucune version plus récente à installer.", nil
	}
	a.later.Add(1)
	go func() {
		defer a.later.Done()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			select {
			case <-a.stop:
				cancel()
			case <-ctx.Done():
			}
		}()
		if err := a.install(ctx, r); err != nil {
			a.log.Warn("mise à jour", "erreur", err.Error())
			a.relay.Alert("maj:"+r.Version+":"+a.relay.Day(), "La version "+r.Version+" n'a pas pu être installée : "+err.Error()+".")
		}
	}()
	return "Version " + r.Version + " trouvée. Le relais la télécharge, puis redémarre tout seul. Rechargez la page dans une minute.", nil
}
