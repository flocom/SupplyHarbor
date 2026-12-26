package app

import (
	"bytes"
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/flocom/supplyharbor/internal/relay"
	"github.com/flocom/supplyharbor/internal/store"
	"github.com/flocom/supplyharbor/internal/vault"
	"github.com/flocom/supplyharbor/internal/web"
)

const usage = `Commandes de SupplyHarbor :
  serveur               fait tourner le relais (par défaut)
  sante                 dit si le relais répond
  nouveau-code          affiche un code à usage unique (installation, ou accès de secours)
  adresse https://…     remplace l'adresse publique, si l'ancienne est perdue
  restaurer [fichier]   liste les sauvegardes, ou en restaure une (« - » : lue sur l'entrée)
  restaurer-cle         remet la clé d'une sauvegarde faite avant la 1.4.0, lue sur l'entrée
  version               affiche la version
`

// Main exécute une commande et rend le code de sortie.
func Main(o Options, args []string, in io.Reader, out io.Writer) int {
	cmd, rest := "serveur", []string(nil)
	if len(args) > 0 {
		cmd, rest = args[0], args[1:]
	}
	syscall.Umask(0o077) // Tout fichier créé dans /data n'est lisible que par le relais.
	var err error
	switch cmd {
	case "serveur":
		err = serve(o)
	case "sante":
		err = health(o)
	case "nouveau-code":
		err = printCode(o, out)
	case "adresse":
		err = setAddress(o, rest, out)
	case "restaurer":
		err = restore(o, rest, in, out)
	case "restaurer-cle":
		err = restoreKey(o, in, out)
	case "version":
		fmt.Fprintln(out, Version)
	case "aide", "help", "--help", "-h":
		fmt.Fprint(out, usage)
	default:
		err = errors.New("commande inconnue : " + cmd + "\n\n" + usage)
	}
	if err != nil {
		fmt.Fprintln(out, "ERREUR : "+err.Error())
		return 1
	}
	return 0
}

func serve(o Options) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	a, err := Start(o)
	if err != nil {
		return err
	}
	if err := a.Run(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func health(o Options) error {
	c := &http.Client{Timeout: 4 * time.Second}
	res, err := c.Get(o.Service + "/healthz")
	if err != nil {
		return errors.New("le relais ne répond pas")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return errors.New("le relais répond HTTP " + strconv.Itoa(res.StatusCode))
	}
	return nil
}

func printCode(o Options, out io.Writer) error {
	v, db, err := openData(o.Dir, false)
	if err != nil {
		return err
	}
	defer db.Close()
	kind, life, where := web.CodeInstall, time.Hour, "Saisissez-le sur la page d'installation. Son adresse est dans « docker compose logs » ; si l'accès temporaire\nest fermé, rouvrez-le avec « docker compose restart » (un autre code sera affiché)."
	if store.Setting(db, web.KeyInstalled) != "" {
		kind, life, where = web.CodeAccess, 15*time.Minute, "Ouvrez "+store.Setting(db, web.KeyAddress)+web.RescuePath+" pour relier de nouveau l'administration à Cloudflare."
	}
	code, err := web.NewCode(db, v, kind, time.Now(), life)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Code à usage unique, valable %s : %s\n%s\n", minutes(life), code, where)
	return nil
}

var publicHost = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

func setAddress(o Options, args []string, out io.Writer) error {
	if len(args) != 1 {
		return errors.New("donnez la nouvelle adresse : docker compose exec supplyharbor supplyharbor adresse https://supply.exemple.fr")
	}
	u, err := url.Parse(strings.ToLower(strings.TrimRight(args[0], "/")))
	if err != nil || u.Scheme != "https" || !publicHost.MatchString(u.Host) || u.Path != "" || u.RawQuery != "" || u.User != nil {
		return errors.New("adresse invalide : elle ressemble à https://supply.exemple.fr")
	}
	_, db, err := openData(o.Dir, false)
	if err != nil {
		return err
	}
	defer db.Close()
	if store.Setting(db, web.KeyInstalled) == "" {
		return errors.New("terminez d'abord l'installation : l'adresse se choisit dans l'assistant")
	}
	if err := store.SetSetting(db, web.KeyAddress, "https://"+u.Host); err != nil {
		return err
	}
	if err := store.SetSetting(db, web.KeyPending, ""); err != nil {
		return err
	}
	fmt.Fprintf(out, `Le relais n'accepte plus que https://%s, tout de suite.
Cette commande ne touche ni à Cloudflare ni au DNS : votre tunnel doit déjà mener cette adresse à %s
Ensuite :
  1. remplacez l'adresse de retour dans chaque application AliExpress ;
  2. donnez un nouveau code de liaison à chaque boutique ;
  3. si l'administration est refusée, lancez « nouveau-code » puis ouvrez https://%s/acces
Les webhooks CJ sont réenregistrés tout seuls.
`, u.Host, o.Service, u.Host)
	return nil
}

const stopFirst = "arrêtez d'abord le relais, puis relancez-le après la restauration :\n  docker compose stop\n  %s\n  docker compose up -d"

var backupName = regexp.MustCompile(`^supplyharbor-\d{4}-\d{2}-\d{2}\.db$`)

// restore remplace la base par une sauvegarde. L'ancienne est gardée à côté.
func restore(o Options, args []string, in io.Reader, out io.Writer) error {
	dir := filepath.Join(o.Dir, backupDir)
	if len(args) == 0 {
		list, err := store.Backups(dir)
		if err != nil {
			return err
		}
		if len(list) == 0 {
			fmt.Fprintln(out, "Aucune sauvegarde pour l'instant.")
			return nil
		}
		fmt.Fprintln(out, "Sauvegardes, la plus récente d'abord :")
		for _, n := range list {
			fmt.Fprintln(out, "  "+n)
		}
		fmt.Fprintln(out, "Pour en restaurer une :\n  docker compose stop\n  docker compose run --rm supplyharbor restaurer "+list[0]+"\n  docker compose up -d")
		return nil
	}
	name, command := args[0], "docker compose run --rm supplyharbor restaurer "+args[0]
	if name == "-" {
		command = "docker compose run --rm -T supplyharbor restaurer - < votre-sauvegarde.db"
	} else if !backupName.MatchString(name) {
		return errors.New("nom de sauvegarde invalide : la liste s'obtient avec « restaurer » sans rien d'autre")
	}
	lock, err := takeLock(o.Dir)
	if errors.Is(err, errRunning) {
		return fmt.Errorf(stopFirst, command)
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	v, err := vault.Load(o.Dir)
	if err != nil && !errors.Is(err, vault.ErrMissing) {
		return err
	}

	src := in
	if name != "-" {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			return errors.New("cette sauvegarde n'existe pas")
		}
		defer f.Close()
		src = f
	}
	tmp := filepath.Join(o.Dir, "restauration.db")
	clean := func() {
		for _, s := range []string{"", "-wal", "-shm"} {
			_ = os.Remove(tmp + s)
		}
	}
	clean()
	defer clean()
	if err := copyTo(tmp, src); err != nil {
		return err
	}
	secret, err := prepare(tmp, v)
	if err != nil {
		return err
	}
	path := filepath.Join(o.Dir, store.File)
	kept := ""
	if exists(path) {
		if err := setAside(o.Dir); err != nil {
			return err
		}
		kept = "\nL'ancienne base est gardée dans /data/" + beforeName + "."
	}
	if v == nil || v.Text() != secret {
		if v != nil { // La base mise de côté reste lisible avec son ancienne clé.
			if err := os.Rename(filepath.Join(o.Dir, vault.KeyFile), filepath.Join(o.Dir, beforeKey)); err != nil {
				return err
			}
			kept += "\nSon ancienne clé est dans /data/" + beforeKey + "."
		}
		if err := vault.WriteKey(o.Dir, secret, true); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	fmt.Fprintln(out, "Sauvegarde restaurée."+kept+`
L'ARRÊT D'URGENCE EST POSÉ : les commandes passées depuis cette sauvegarde sont inconnues du relais.
Comparez avec AliExpress et CJ, importez ce qui manque, puis levez l'arrêt dans l'administration.
Pour relancer le relais : docker compose up -d`)
	return nil
}

func copyTo(path string, src io.Reader) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, src)
	if err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil && n == 0 {
		err = errors.New("la sauvegarde est vide")
	}
	return err
}

// prepare vérifie une sauvegarde et y pose l'arrêt d'urgence, avant qu'elle ne remplace la base. Elle
// rend sa clé : celle du fichier, ou la clé actuelle v pour une sauvegarde d'avant la 1.4.0.
func prepare(path string, v *vault.Vault) (string, error) {
	head := make([]byte, 16)
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	_, err = io.ReadFull(f, head)
	f.Close()
	if err != nil || !bytes.HasPrefix(head, []byte("SQLite format 3\x00")) {
		return "", errors.New("ce fichier n'est pas une sauvegarde de SupplyHarbor")
	}
	db, err := store.Open(path)
	if err != nil {
		return "", err
	}
	defer db.Close()
	var ok string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&ok); err != nil || ok != "ok" {
		return "", errors.New("cette sauvegarde est abîmée")
	}
	if text := store.Setting(db, store.BackupKey); text != "" {
		if v, err = vault.Parse(text); err != nil {
			return "", errors.New("cette sauvegarde est abîmée")
		}
	}
	if v == nil || !hmac.Equal([]byte(store.Setting(db, keyCheck)), []byte(check(v))) {
		return "", errors.New("cette ancienne sauvegarde ne contient pas sa clé. Remettez d'abord sa clé :\n  docker compose run --rm -T supplyharbor restaurer-cle < cle-secrete.txt")
	}
	if err := store.SetSetting(db, store.BackupKey, ""); err != nil { // Jamais dans la base en service.
		return "", err
	}
	if err := store.SetSetting(db, relay.StopKey, strconv.FormatInt(time.Now().Unix(), 10)); err != nil {
		return "", err
	}
	_, err = db.Exec("DELETE FROM sessions")
	if err == nil {
		_, err = db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	}
	return v.Text(), err
}

// setAside met la base actuelle de côté, avec son journal.
func setAside(dir string) error {
	for _, s := range []string{"-wal", "-shm", ""} {
		_ = os.Remove(filepath.Join(dir, beforeName+s))
		err := os.Rename(filepath.Join(dir, store.File+s), filepath.Join(dir, beforeName+s))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func restoreKey(o Options, in io.Reader, out io.Writer) error {
	raw, err := io.ReadAll(io.LimitReader(in, 4096))
	if err != nil {
		return err
	}
	text := strings.TrimSpace(string(raw))
	v, err := vault.Parse(text)
	if err != nil {
		return errors.New("clé illisible : envoyez le fichier cle-secrete.txt :\n  docker compose run --rm -T supplyharbor restaurer-cle < cle-secrete.txt")
	}
	lock, err := takeLock(o.Dir)
	if errors.Is(err, errRunning) {
		return fmt.Errorf(stopFirst, "docker compose run --rm -T supplyharbor restaurer-cle < cle-secrete.txt")
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	note := ""
	if exists(filepath.Join(o.Dir, store.File)) {
		db, err := store.Open(filepath.Join(o.Dir, store.File))
		if err != nil {
			return err
		}
		same := hmac.Equal([]byte(store.Setting(db, keyCheck)), []byte(check(v)))
		installed := store.Setting(db, web.KeyInstalled) != ""
		db.Close()
		if !same && installed {
			return errors.New("cette clé n'est pas celle de la base présente dans /data. Rien n'a été modifié")
		}
		if !same { // Installation neuve, jamais terminée : elle laisse la place.
			if err := setAside(o.Dir); err != nil {
				return err
			}
			note = "\nRestaurez maintenant votre sauvegarde :\n  docker compose run --rm -T supplyharbor restaurer - < votre-sauvegarde.db"
		}
	}
	if err := vault.WriteKey(o.Dir, text, true); err != nil {
		return err
	}
	if err := os.Chmod(filepath.Join(o.Dir, vault.KeyFile), 0o600); err != nil {
		return err
	}
	fmt.Fprintln(out, "Clé remise en place."+note)
	return nil
}
