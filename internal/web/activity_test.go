package web

import (
	"strconv"
	"strings"
	"testing"

	"github.com/flocom/supplyharbor/internal/aliexpress"
	"github.com/flocom/supplyharbor/internal/cj"
	"github.com/flocom/supplyharbor/internal/relay"
)

// Chaque opération autorisée et chaque erreur du relais s'affichent en français.
func TestEveryCodeHasWords(t *testing.T) {
	ae, c := aliexpress.New("", nil), cj.New("")
	for op, n := range opNames {
		_, a := ae.Lookup(op)
		_, b := c.Lookup(op)
		if icons[n.Icon] == "" || !a && !b && !strings.Contains(op, "auth") && op != "POST webhook/set" {
			t.Errorf("%s : %+v", op, n)
		}
	}
	for _, code := range []string{"limite:ApiCallLimit", "refus:1602002", "panne:502", "busy", "cap_reached", "client_gone"} {
		if text, advice := explain(code); text == "" || advice == "" || strings.Contains(text, "renvoyé une erreur") {
			t.Errorf("%s : %q %q", code, text, advice)
		}
	}
	if text, _ := explain("inconnu"); text == "" {
		t.Error("code inconnu sans phrase")
	}
}

// Des lectures identiques et proches ne font qu'une ligne ; la page suivante reprend juste après.
func TestActivityGroups(t *testing.T) {
	b := newAdmin(t)
	b.enter(adminAUD, me)
	at := b.s.Now().Unix() / groupSpan * groupSpan
	for i := range 200 {
		b.s.Relay.Record(relay.Event{At: at - 2, Kind: relay.KindRead, Op: aliexpress.OpProduct, Item: "10050" + strconv.Itoa(i), Result: relay.ResultOK, Level: "ok", MS: 5, Tries: 1})
	}
	for i := range eventRows {
		b.s.Relay.Record(relay.Event{At: at - 1, Kind: relay.KindAdmin, Text: "Action " + strconv.Itoa(i) + "."})
	}
	list, err := b.s.Relay.Journal(relay.Filter{Limit: eventPage})
	if err != nil {
		t.Fatal(err)
	}
	rows, used := b.s.names().eventRows(list, eventRows+1)
	if len(rows) != eventRows+1 || used != len(list) || rows[eventRows].Count() != 200 || rows[0].Day == "" || rows[1].Day != "" {
		t.Fatalf("%d lignes, %d événements", len(rows), used)
	}
	code, body := b.get("/admin/activite")
	b.want(code, body, 200, "Action 59.", "Action 0.", "avant=")
	if strings.Contains(body, "Fiche produit") {
		t.Error("plus de lignes que prévu")
	}
	_, next, _ := strings.Cut(body, "avant=")
	next, _, _ = strings.Cut(next, `"`)
	code, body = b.get("/admin/activite?avant=" + next)
	b.want(code, body, 200, "Fiche produit", "200")
	if strings.Contains(body, "Action ") || strings.Contains(body, "data-live") {
		t.Error("page suivante : lignes répétées, ou rafraîchie")
	}
	for _, q := range []string{"?avant=x", "?avant=1-", "?jour=2026-99-99", "?boutique=-4&compte=zz", "?vue=nimporte", "?jour=1999-01-01&vue=chiffres"} {
		if code, _ = b.get("/admin/activite" + q); code != 200 {
			t.Errorf("%s : %d", q, code)
		}
	}
}
