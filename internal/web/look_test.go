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
