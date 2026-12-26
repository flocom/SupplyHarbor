package web

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html/template"
	"io/fs"
	"time"

	"github.com/flocom/supplyharbor/internal/relay"
)

// icons sont les dessins de l'interface, tracés sur une grille de 24.
var icons = map[string]string{
	"accueil":   `<path d="M4 11 12 4l8 7v8a1 1 0 0 1-1 1h-4v-6H9v6H5a1 1 0 0 1-1-1z"/>`,
	"commandes": `<path d="M4 8l8-4 8 4v8l-8 4-8-4zM4 8l8 4 8-4M12 12v8"/>`,
	"webhooks":  `<path d="M4 6h16v12H4zM4 7l8 6 8-6"/>`,
	"activite":  `<path d="M3 13h4l3-8 4 14 3-6h4"/>`,
	"comptes":   `<path d="M9 7V3M15 7V3M6 7h12v4a6 6 0 0 1-12 0zM12 17v4"/>`,
	"boutiques": `<path d="M5 10v10h14V10M3 9l2-5h14l2 5a3 3 0 0 1-6 0 3 3 0 0 1-6 0 3 3 0 0 1-6 0zM10 20v-5h4v5"/>`,
	"reglages":  `<path d="M4 7h9M17 7h3M4 17h3M11 17h9"/><circle cx="15" cy="7" r="2"/><circle cx="9" cy="17" r="2"/>`,
	"menu":      `<path d="M4 7h16M4 12h16M4 17h16"/>`,
	"sortir":    `<path d="M14 4h5v16h-5M10 8l-4 4 4 4M6 12h9"/>`,
	"ok":        `<path d="M5 12.5l4.5 4.5L19 7.5"/>`,
	"alerte":    `<path d="M12 4l9 16H3zM12 10v4M12 17v.5"/>`,
	"stop":      `<path d="M8.5 3h7L21 8.5v7L15.5 21h-7L3 15.5v-7zM9 12h6"/>`,
	"suite":     `<path d="M9 6l6 6-6 6"/>`,
	"retour":    `<path d="M15 6l-6 6 6 6"/>`,
	"plus":      `<path d="M12 5v14M5 12h14"/>`,
}

func icon(name string) template.HTML {
	return template.HTML(`<svg class="icon" viewBox="0 0 24 24" aria-hidden="true">` + icons[name] + `</svg>`) //nolint:gosec // dessins ci-dessus, jamais une saisie
}

// asset rend l'adresse d'un fichier de l'interface. Son empreinte change avec le contenu : après
// une mise à jour, le navigateur ne garde pas l'ancien style une heure.
func asset(name string) (string, error) {
	data, err := fs.ReadFile(files, "ui/"+name)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(data)
	return staticPath + name + "?v=" + hex.EncodeToString(h[:6]), nil
}

// thousands écrit 12345 ainsi : 12 345. Les pages lui donnent des int et des int64.
func thousands(n any) string {
	t := fmt.Sprint(n)
	for i := len(t) - 3; i > 0 && t[i-1] != '-'; i -= 3 {
		t = t[:i] + "\u202f" + t[i:]
	}
	return t
}

// chart est l'histogramme des appels, un jour par colonne.
type chart struct {
	Bars         []chartBar
	Calls, Saved int64
	Top          int64 // valeur de la ligne du haut
}

// chartBar : positions de 0 (haut) à 100 (bas).
type chartBar struct {
	Day, Short             string
	Calls, Saved           int64
	CallsY, CallsH         int64
	SavedY, SavedH         int64
	Picked, Labelled, Data bool
}

// Rate est la part des demandes servies sans appeler le fournisseur, en pour cent.
func (c chart) Rate() int64 {
	if c.Calls+c.Saved == 0 {
		return 0
	}
	return c.Saved * 100 / (c.Calls + c.Saved)
}

const chartDays = 14

// newChart place les jours, y compris ceux sans appel.
func newChart(rows []relay.CallRow, today time.Time, picked string) chart {
	by := map[string]relay.CallRow{}
	c := chart{}
	high := int64(1)
	for _, r := range rows {
		by[r.Day] = r
		high = max(high, r.N+r.Saved)
	}
	c.Top = roundUp(high)
	for i := chartDays - 1; i >= 0; i-- {
		d := today.AddDate(0, 0, -i)
		r, ok := by[d.Format("2006-01-02")]
		b := chartBar{Day: d.Format("2006-01-02"), Short: d.Format("02/01"), Calls: r.N, Saved: r.Saved, Data: ok, Labelled: i%3 == 0}
		b.Picked = b.Day == picked
		b.CallsH, b.SavedH = r.N*100/c.Top, r.Saved*100/c.Top
		if r.N > 0 {
			b.CallsH = max(b.CallsH, 1)
		}
		b.CallsY = 100 - b.CallsH
		b.SavedY = max(b.CallsY-b.SavedH, 0)
		c.Calls += r.N
		c.Saved += r.Saved
		c.Bars = append(c.Bars, b)
	}
	return c
}

// roundUp monte jusqu'à un nombre rond : 10, 12, 15, 20… 100, 120…
func roundUp(n int64) int64 {
	for p := int64(1); ; p *= 10 {
		for _, k := range []int64{10, 12, 15, 20, 25, 30, 40, 50, 60, 80} {
			if k*p >= n {
				return k * p
			}
		}
	}
}
