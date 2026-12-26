// Package update installe les nouvelles versions du relais sans toucher à Docker : le programme est
// téléchargé dans /data, vérifié, puis lancé à la place de celui de l'image au redémarrage suivant.
package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	dirName   = "mises-a-jour"
	stateFile = "etat.json"
	// Guard est posé pour le programme choisi : il ne doit pas choisir à son tour.
	Guard     = "SUPPLYHARBOR_LANCE"
	maxStarts = 3        // démarrages laissés à une nouvelle version avant de revenir à l'ancienne
	maxSize   = 80 << 20 // octets
)

// state est gardé dans un fichier, pas dans la base : il doit rester lisible quand elle ne l'est plus.
type state struct {
	Active string            `json:"active"` // version en service ; vide : celle de l'image
	Trial  string            `json:"essai"`  // version téléchargée qui n'a pas encore démarré
	Starts int               `json:"demarrages"`
	Sums   map[string]string `json:"empreintes"`
	Bad    []string          `json:"ratees"` // versions qui n'ont pas démarré : jamais reprises
}

// Release décrit la version publiée (fichier version.json de la publication GitHub).
type Release struct {
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
}

// Dir est le dossier des mises à jour.
type Dir struct {
	data string
}

// In ouvre le dossier des mises à jour de /data.
func In(data string) Dir { return Dir{data} }

func (d Dir) path(name string) string { return filepath.Join(d.data, dirName, name) }
func (d Dir) bin(version string) string {
	return d.path("supplyharbor-" + version)
}

// Copy est la copie de la base faite juste avant de changer de version.
func (d Dir) Copy() string { return d.path("avant.db") }

func (d Dir) load() state {
	var s state
	raw, err := os.ReadFile(d.path(stateFile))
	if err != nil || json.Unmarshal(raw, &s) != nil {
		s = state{}
	}
	if s.Sums == nil {
		s.Sums = map[string]string{}
	}
	return s
}

func (d Dir) save(s state) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(d.path(""), 0o700); err != nil {
		return err
	}
	tmp := d.path(stateFile + ".tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	err = errors.Join(err, f.Sync(), f.Close())
	if err != nil {
		return err
	}
	return os.Rename(tmp, d.path(stateFile))
}

var versionRe = regexp.MustCompile(`^\d{1,5}\.\d{1,5}\.\d{1,5}$`)

// Newer dit si la version a est plus récente que b. Une version illisible ne l'est jamais.
func Newer(a, b string) bool {
	if !versionRe.MatchString(a) || !versionRe.MatchString(b) {
		return false
	}
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := range x {
		m, _ := strconv.Atoi(x[i])
		n, _ := strconv.Atoi(y[i])
		if m != n {
			return m > n
		}
	}
	return false
}

func sum(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Choose rend le programme à lancer à la place de celui de l'image (” : rester sur l'image).
// server : c'est un vrai démarrage ; il compte pour une version à l'essai. undo remet la copie de
// la base quand cette version n'a jamais réussi à démarrer.
func (d Dir) Choose(image string, server bool, undo func(copy string) error) (string, error) {
	s := d.load()
	if s.Trial != "" && !Newer(s.Trial, image) { // L'image a été reconstruite entre-temps.
		s.Trial, s.Starts = "", 0
		if server {
			_ = d.save(s)
		}
	}
	if s.Trial != "" && server {
		if s.Starts >= maxStarts || sum(d.bin(s.Trial)) != s.Sums[s.Trial] {
			// Rien n'a été servi par cette version : la copie est donc encore à jour.
			if s.Starts > 0 {
				if err := undo(d.Copy()); err != nil {
					return "", fmt.Errorf("retour à la version précédente : %w", err)
				}
			}
			s.Bad = append(s.Bad, s.Trial)
			s.Trial, s.Starts = "", 0
		} else {
			s.Starts++
		}
		if err := d.save(s); err != nil { // Sans compteur, une version cassée tournerait en rond.
			return "", err
		}
	}
	v := s.Trial
	if v == "" {
		v = s.Active
	}
	if v == "" || !Newer(v, image) {
		return "", nil
	}
	if server && sum(d.bin(v)) != s.Sums[v] {
		return "", errors.New("la version " + v + " est abîmée dans /data : démarrage avec celle de l'image")
	}
	return d.bin(v), nil
}

// Confirm est appelé quand la version a démarré. Elle rend vrai après une mise à jour.
func (d Dir) Confirm(version string) bool {
	s := d.load()
	if s.Trial == "" || s.Trial != version {
		return false
	}
	s.Active, s.Trial, s.Starts = version, "", 0
	s.Sums = map[string]string{version: s.Sums[version]}
	if d.save(s) != nil {
		return false
	}
	files, _ := filepath.Glob(d.bin("*"))
	for _, f := range files {
		if f != d.bin(version) {
			_ = os.Remove(f)
		}
	}
	_ = os.Remove(d.Copy())
	return true
}

// Failed est la dernière version qui n'a pas démarré (” : aucune).
func (d Dir) Failed() string {
	if s := d.load(); len(s.Bad) > 0 {
		return s.Bad[len(s.Bad)-1]
	}
	return ""
}

// Prepare met une version à l'essai : elle sera lancée au prochain démarrage.
func (d Dir) Prepare(r Release) error {
	s := d.load()
	s.Trial, s.Starts, s.Sums[r.Version] = r.Version, 0, r.SHA256
	return d.save(s)
}

// Source est l'endroit où les versions sont publiées.
type Source struct {
	Base string // dossier de la dernière publication
	HTTP *http.Client
}

func (s Source) get(ctx context.Context, name string) (io.ReadCloser, error) {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(s.Base, "/")+"/"+name, nil)
	if err != nil {
		return nil, err
	}
	r.Header.Set("User-Agent", "SupplyHarbor")
	c := s.HTTP
	if c == nil {
		c = http.DefaultClient
	}
	res, err := c.Do(r)
	if err != nil {
		return nil, errors.New("GitHub ne répond pas")
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, errors.New("GitHub répond HTTP " + strconv.Itoa(res.StatusCode))
	}
	return res.Body, nil
}

// Latest lit la dernière version publiée.
func (s Source) Latest(ctx context.Context) (Release, error) {
	var r Release
	b, err := s.get(ctx, "version.json")
	if err != nil {
		return r, err
	}
	defer b.Close()
	if json.NewDecoder(io.LimitReader(b, 4096)).Decode(&r) != nil || !versionRe.MatchString(r.Version) || len(r.SHA256) != 64 {
		return Release{}, errors.New("la version publiée est illisible")
	}
	return r, nil
}

// Wanted dit s'il faut installer cette version.
func (d Dir) Wanted(r Release, running string) bool {
	return Newer(r.Version, running) && !slices.Contains(d.load().Bad, r.Version)
}

// Download télécharge et vérifie une version, sans la mettre en service.
func (d Dir) Download(ctx context.Context, src Source, r Release) error {
	if err := os.MkdirAll(d.path(""), 0o700); err != nil {
		return err
	}
	tmp := d.path("telechargement")
	defer os.Remove(tmp)
	b, err := src.get(ctx, "supplyharbor-linux-arm64")
	if err != nil {
		return err
	}
	defer b.Close()
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o700)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(b, maxSize+1))
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return errors.New("téléchargement interrompu")
	}
	if n > maxSize || hex.EncodeToString(h.Sum(nil)) != r.SHA256 {
		return errors.New("le fichier téléchargé ne correspond pas à son empreinte")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, tmp, "version")
	c.Env = append(os.Environ(), Guard+"=1")
	out, err := c.Output()
	if err != nil || strings.TrimSpace(string(out)) != r.Version {
		return errors.New("la version téléchargée ne fonctionne pas sur ce serveur")
	}
	return os.Rename(tmp, d.bin(r.Version))
}
