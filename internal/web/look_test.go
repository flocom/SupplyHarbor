package web

import (
	"strings"
	"testing"
	"time"

	"github.com/flocom/supplyharbor/internal/relay"
)

func TestChart(t *testing.T) {
	today := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	c := newChart([]relay.CallRow{{Day: "2026-03-02", N: 30, Saved: 10}, {Day: "2026-02-27", N: 1}}, today, "2026-03-02")
	if len(c.Bars) != chartDays || c.Bars[0].Day != "2026-02-17" || c.Top != 40 || c.Calls != 31 || c.Rate() != 24 {
		t.Fatalf("%+v", c)
	}
	last := c.Bars[chartDays-1]
	if !last.Picked || last.CallsY != 25 || last.CallsH != 75 || last.SavedY != 0 || last.SavedH != 25 {
		t.Errorf("%+v", last)
	}
	if b := c.Bars[chartDays-4]; b.CallsH < 1 || b.Picked { // Un seul appel reste visible.
		t.Errorf("%+v", b)
	}
	if e := newChart(nil, today, ""); e.Rate() != 0 || e.Bars[0].Data {
		t.Errorf("%+v", e)
	}
}

func TestThousands(t *testing.T) {
	for n, want := range map[int]string{0: "0", 999: "999", 1234: "1\u202f234", 1234567: "1\u202f234\u202f567", -1234: "-1\u202f234", -123: "-123"} {
		if got := thousands(n); got != want {
			t.Errorf("%d : %q", n, got)
		}
	}
}

// Chaque fichier cité par la page existe, et chaque rubrique a son dessin.
func TestAssets(t *testing.T) {
	for _, n := range []string{"style.css", "app.js", "logo.svg"} {
		if a, err := asset(n); err != nil || !strings.HasPrefix(a, staticPath+n+"?v=") {
			t.Errorf("%s : %q %v", n, a, err)
		}
	}
	if _, err := asset("absent.css"); err == nil {
		t.Error("fichier absent accepté")
	}
	for _, sec := range sections {
		for _, x := range sec {
			if icons[x.ID] == "" {
				t.Errorf("%s sans dessin", x.ID)
			}
		}
	}
}

func TestCutable(t *testing.T) {
	if got := cutable(`<b>"a"@b.fr`); got != "&lt;b&gt;&#34;a&#34;<wbr>@b.<wbr>fr" {
		t.Error(got)
	}
}

func TestFrenchDay(t *testing.T) {
	for iso, want := range map[string]string{"2027-01-01": "Aujourd'hui, vendredi 1er janvier", "2026-12-31": "Hier, jeudi 31 décembre 2026", "2026-12-29": "Mardi 29 décembre 2026", "x": "x"} {
		if got := frenchDay(iso, "2027-01-01"); got != want {
			t.Errorf("%s : %q", iso, got)
		}
	}
}

// La courbe reste dans son cadre, sans l'heure en cours ni les heures à venir.
func TestTide(t *testing.T) {
	from := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	list := make([]relay.Hour, 24)
	for i := range list {
		list[i] = relay.Hour{At: from.Add(time.Duration(i) * time.Hour).Unix(), Asked: int64(i * 10)}
	}
	w := newTide(list, list[:23], time.UTC, from.Add(5*time.Hour+30*time.Minute))
	if len(w.Cols) != 24 || w.X != "18.75" || !w.Cols[6].Pending || w.Cols[5].Pending || strings.Contains(w.Line+w.Yesterday, "-") {
		t.Errorf("%+v", w)
	}
	if e := newTide(list, nil, time.UTC, from.Add(time.Minute)); e.X == "" || e.Yesterday != "" {
		t.Errorf("minuit : %+v", e)
	}
	if e := newTide(nil, nil, time.UTC, from); e.Line != "" || e.Area != "" {
		t.Errorf("vide : %+v", e)
	}
	if s := newShare(0, 5, 10); s.W != "0" || s.Rest != "50.00" {
		t.Errorf("%+v", s)
	}
}
