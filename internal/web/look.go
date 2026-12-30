package web

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html/template"
	"io/fs"
	"strconv"
	"strings"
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
	"produit":   `<path d="M12 3h8v8l-9.5 9.5a1.5 1.5 0 0 1-2 0l-6-6a1.5 1.5 0 0 1 0-2zM16 8v.01"/>`,
	"camion":    `<path d="M3 6h11v10H3zM14 9h4l3 4v3h-7"/><circle cx="7" cy="17.5" r="2"/><circle cx="17" cy="17.5" r="2"/>`,
	"loupe":     `<circle cx="11" cy="11" r="6.5"/><path d="M16 16l4.5 4.5"/>`,
	"suivi":     `<path d="M12 21s7-6.2 7-11.5a7 7 0 0 0-14 0C5 14.8 12 21 12 21z"/><circle cx="12" cy="9.5" r="2.5"/>`,
	"admin":     `<circle cx="12" cy="8" r="4"/><path d="M4.5 20.5a7.5 7.5 0 0 1 15 0"/>`,
	"pause":     `<circle cx="12" cy="12" r="8.5"/><path d="M10 9v6M14 9v6"/>`,
	"horloge":   `<circle cx="12" cy="12" r="8.5"/><path d="M12 7.5V12l3 2"/>`,
	"eclair":    `<path d="M13 3 5 13.5h6L10.5 21 19 10.5h-6z"/>`,
	"filtre":    `<path d="M4 6h16M7 12h10M10 18h4"/>`,
	"fermer":    `<path d="M7 7l10 10M17 7 7 17"/>`,
	"autres":    `<path d="M5 12v.01M12 12v.01M19 12v.01"/>`,
	"tunnel":    `<path d="M4 20v-8a8 8 0 0 1 16 0v8M8.5 20v-8a3.5 3.5 0 0 1 7 0v8M2 20h20"/>`,
}

func icon(name string) template.HTML {
	return template.HTML(`<svg class="icon" viewBox="0 0 24 24" aria-hidden="true">` + icons[name] + `</svg>`) //nolint:gosec // dessins ci-dessus, jamais une saisie
}

// cutable permet à une adresse e-mail trop longue de passer à la ligne après un point ou avant son « @ ».
func cutable(text string) template.HTML {
	return template.HTML(strings.NewReplacer("@", "<wbr>@", ".", ".<wbr>").Replace(template.HTMLEscapeString(text))) //nolint:gosec // échappé juste avant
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

// hourChart est l'histogramme d'un jour, une heure par colonne.
type hourChart struct {
	Bars  []hourBar
	Top   int64
	Total int64
	Fails int64
}

type hourBar struct {
	Label                  string // « 14 h »
	Asked, Saved, Fail     int64
	CallsY, CallsH         int64
	SavedY, SavedH         int64
	Labelled, Now, Pending bool // heure en cours, heure pas encore venue
}

func newHours(list []relay.Hour, zone *time.Location, now time.Time) hourChart {
	c := hourChart{}
	high := int64(1)
	for _, h := range list {
		high = max(high, h.Asked)
		c.Total += h.Asked
		c.Fails += h.Fail
	}
	c.Top = roundUp(high)
	for _, h := range list {
		at := time.Unix(h.At, 0)
		b := hourBar{Label: at.In(zone).Format("15") + " h", Asked: h.Asked, Saved: h.Saved, Fail: h.Fail, Labelled: at.In(zone).Hour()%6 == 0}
		b.Pending = at.After(now)
		b.Now = !b.Pending && now.Sub(at) < time.Hour
		b.CallsH, b.SavedH = (h.Asked-h.Saved)*100/c.Top, h.Saved*100/c.Top
		if h.Asked > 0 && b.CallsH+b.SavedH == 0 {
			b.CallsH = 1
		}
		b.CallsY = 100 - b.CallsH
		b.SavedY = max(b.CallsY-b.SavedH, 0)
		c.Bars = append(c.Bars, b)
	}
	return c
}

// tide compare les demandes du jour à celles de la veille, heure par heure, en deux courbes.
type tide struct {
	Day       string
	Now, Was  relay.Totals
	Line      string // tracés dans un cadre de 100 sur 100
	Area      string
	Yesterday string
	X, Y      string // dernière heure connue
	Cols      []tideCol
}

type tideCol struct {
	Label             string
	Now, Was          int64
	Labelled, Pending bool
}

func newTide(today, before []relay.Hour, zone *time.Location, now time.Time) tide {
	t := tide{}
	high := int64(1)
	for _, h := range append(append([]relay.Hour{}, today...), before...) {
		high = max(high, h.Asked)
	}
	var a, b [][2]float64
	spot := func(i, n int, v int64) [2]float64 {
		return [2]float64{(float64(i) + .5) * 100 / float64(n), 100 - float64(v)*100/float64(high)}
	}
	hour := func(h relay.Hour) int { return time.Unix(h.At, 0).In(zone).Hour() }
	var was [24]int64 // par heure affichée : un jour de changement d'heure en compte 23 ou 25
	for i, h := range before {
		b = append(b, spot(i, len(before), h.Asked))
		was[hour(h)] += h.Asked
	}
	for i, h := range today {
		at := time.Unix(h.At, 0)
		c := tideCol{Label: at.In(zone).Format("15") + " h", Now: h.Asked, Was: was[hour(h)], Labelled: hour(h)%6 == 0, Pending: at.After(now)}
		if len(a) == 0 || now.Sub(at) >= time.Hour { // L'heure en cours, incomplète, ferait croire à une chute.
			a = append(a, spot(i, len(today), h.Asked))
		}
		t.Cols = append(t.Cols, c)
	}
	t.Line, t.Yesterday = smooth(a), smooth(b)
	if n := len(a); n > 0 {
		t.X, t.Y = short(a[n-1][0]), short(a[n-1][1])
		t.Area = t.Line + "V100H0Z"
	}
	return t
}

// share est une barre de proportion : la part du relais, puis celle du fournisseur, en pour cent.
type share struct{ W, Rest string }

func newShare(saved, calls, top int64) share {
	part := func(n int64) string {
		if n <= 0 || top <= 0 {
			return ""
		}
		return short(float64(n) * 100 / float64(top))
	}
	s := share{part(saved), part(calls)}
	if s.W == "" {
		s.W = "0"
	}
	return s
}

func short(f float64) string { return strconv.FormatFloat(f, 'f', 2, 64) }

// smooth relie des points par une courbe qui ne dépasse jamais leurs valeurs. Elle part du bord gauche.
func smooth(p [][2]float64) string {
	if len(p) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("M0 " + short(p[0][1]) + "H" + short(p[0][0]))
	slope := make([]float64, len(p))
	for i := 1; i < len(p)-1; i++ {
		l, r := p[i][1]-p[i-1][1], p[i+1][1]-p[i][1]
		if l*r > 0 {
			slope[i] = 2 * l * r / (l + r)
		}
	}
	for i := 1; i < len(p); i++ {
		third := (p[i][0] - p[i-1][0]) / 3
		b.WriteString("C" + short(p[i-1][0]+third) + " " + short(p[i-1][1]+slope[i-1]/3) + " " +
			short(p[i][0]-third) + " " + short(p[i][1]-slope[i]/3) + " " + short(p[i][0]) + " " + short(p[i][1]))
	}
	return b.String()
}

var (
	weekdays = [...]string{"dimanche", "lundi", "mardi", "mercredi", "jeudi", "vendredi", "samedi"}
	months   = [...]string{"janvier", "février", "mars", "avril", "mai", "juin", "juillet", "août", "septembre", "octobre", "novembre", "décembre"}
)

// frenchDay écrit « Aujourd'hui, mercredi 30 décembre ». L'année n'apparaît que si elle diffère.
func frenchDay(iso, today string) string {
	t, err := time.Parse("2006-01-02", iso)
	if err != nil {
		return iso
	}
	text := weekdays[t.Weekday()] + " " + strconv.Itoa(t.Day())
	if t.Day() == 1 {
		text += "er"
	}
	text += " " + months[t.Month()-1]
	now, err := time.Parse("2006-01-02", today)
	if err != nil || t.Year() != now.Year() {
		text += " " + strconv.Itoa(t.Year())
	}
	switch {
	case t.Equal(now):
		return "Aujourd'hui, " + text
	case t.Equal(now.AddDate(0, 0, -1)):
		return "Hier, " + text
	}
	return strings.ToUpper(text[:1]) + text[1:]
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
