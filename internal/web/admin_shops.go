package web

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/flocom/supplyharbor/internal/relay"
	"github.com/flocom/supplyharbor/internal/supplier"
)

type shopsData struct {
	*names
	Shops  []*relay.Shop
	AE, CJ []*relay.Account
}

type shopData struct {
	Shop    *relay.Shop
	AE, CJ  []*relay.Account
	Caps    capView
	Imports []importRow
	Done    int
}

type importRow struct{ Line, Problem string }

func (s *Server) shopRoutes(on func(string, http.HandlerFunc)) {
	const list, one = "/admin/boutiques", "/admin/boutiques/{id}"
	on("GET /admin/boutiques", s.shops)
	on("GET /admin/boutiques/{id}", func(w http.ResponseWriter, r *http.Request) { s.shopPage(w, r, nil, 0) })
	on("POST /admin/boutiques", s.do(list, func(r *http.Request, _ int64) (string, string, error) {
		id, err := s.Relay.AddShop(r.PostFormValue("code"), r.PostFormValue("name"), r.PostFormValue("address"), formID(r, "ae"), formID(r, "cj"))
		return list + "/" + strconv.FormatInt(id, 10), "Boutique ajoutée. Créez maintenant son code de liaison.", err
	}))
	on("POST /admin/boutiques/{id}", s.do(one, func(r *http.Request, id int64) (string, string, error) {
		return "", "Boutique enregistrée.", s.Relay.UpdateShop(id, r.PostFormValue("name"), r.PostFormValue("address"), formID(r, "ae"), formID(r, "cj"))
	}))
	on("POST /admin/boutiques/{id}/modes", s.do(one, func(r *http.Request, id int64) (string, string, error) {
		return "", "Achats enregistrés.", s.Relay.SetShopModes(id, checked(r, "purchases"), checked(r, "real"), checked(r, "balance"))
	}))
	on("POST /admin/boutiques/{id}/plafonds", s.do(one, s.saveCaps(relay.CapShop)))
	on("POST /admin/boutiques/{id}/liaison", s.newLink)
	on("POST /admin/boutiques/{id}/revoquer", s.do(one, func(_ *http.Request, id int64) (string, string, error) {
		return "", "Liaison révoquée : la boutique ne peut plus utiliser le relais.", s.Relay.RevokeLink(id)
	}))
	on("POST /admin/boutiques/{id}/import", s.importOrders)
}

func (s *Server) bothAccounts() (ae, cj []*relay.Account, err error) {
	if ae, err = s.Relay.Accounts(supplier.AliExpress); err == nil {
		cj, err = s.Relay.Accounts(supplier.CJ)
	}
	return ae, cj, err
}

func (s *Server) shops(w http.ResponseWriter, r *http.Request) {
	d := shopsData{names: s.names()}
	var err error
	if d.Shops, err = s.Relay.Shops(); err == nil {
		d.AE, d.CJ, err = s.bothAccounts()
	}
	if err != nil {
		s.broken(w, r, err)
		return
	}
	s.page(w, r, "boutiques", View{Title: "Boutiques", Nav: "boutiques", Data: d})
}

func (s *Server) shopPage(w http.ResponseWriter, r *http.Request, imports []importRow, done int) {
	id, _ := pathID(r)
	h, err := s.Relay.Shop(id)
	if err != nil {
		s.broken(w, r, err)
		return
	}
	if h == nil {
		s.missing(w, r)
		return
	}
	d := shopData{Shop: h, Imports: imports, Done: done}
	if d.AE, d.CJ, err = s.bothAccounts(); err == nil {
		d.Caps, err = s.capView(relay.CapShop, id, "/admin/boutiques/"+strconv.FormatInt(id, 10)+"/plafonds", s.session(r).csrf)
	}
	if err != nil {
		s.broken(w, r, err)
		return
	}
	s.page(w, r, "boutique", View{Title: h.Name, Nav: "boutiques", Data: d})
}

type linkData struct {
	Shop *relay.Shop
	Code string
}

// newLink montre le code de liaison dans la réponse même : il n'est gardé nulle part en clair.
func (s *Server) newLink(w http.ResponseWriter, r *http.Request) {
	id, _ := pathID(r)
	h, err := s.Relay.Shop(id)
	if err != nil {
		s.broken(w, r, err)
		return
	}
	if h == nil {
		s.missing(w, r)
		return
	}
	code, err := s.Relay.NewLink(id)
	if err != nil {
		s.flash(r, "!"+sentence(err.Error()))
		http.Redirect(w, r, "/admin/boutiques/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
		return
	}
	s.noted(r, "", "Nouveau code de liaison créé.")
	s.page(w, r, "liaison", View{Title: "Code de liaison de « " + h.Name + " »", Nav: "boutiques", Data: linkData{h, code}})
}

const maxImport = 2000

// importOrders lit « référence;numéro fournisseur », une commande par ligne.
func (s *Server) importOrders(w http.ResponseWriter, r *http.Request) {
	id, _ := pathID(r)
	account := formID(r, "account")
	done, n := 0, 0
	rows := []importRow{}
	for _, line := range strings.Split(r.PostFormValue("lines"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if n++; n > maxImport {
			rows = append(rows, importRow{"…", "Au plus " + strconv.Itoa(maxImport) + " lignes à la fois : importez la suite séparément."})
			break
		}
		parts := strings.FieldsFunc(line, func(c rune) bool { return c == ';' || c == '\t' })
		err := errors.New("il faut « référence;numéro »")
		if len(parts) == 2 {
			err = s.Relay.Import(id, account, parts[0], parts[1])
		}
		if err != nil {
			show := []rune(line)
			rows = append(rows, importRow{string(show[:min(len(show), 80)]), sentence(err.Error())})
			continue
		}
		done++
	}
	if n == 0 {
		s.flash(r, "!Collez au moins une ligne « référence;numéro ».")
		http.Redirect(w, r, "/admin/boutiques/"+strconv.FormatInt(id, 10), http.StatusSeeOther)
		return
	}
	if done > 0 {
		s.noted(r, "", strconv.Itoa(done)+" commande(s) importée(s).")
	}
	s.shopPage(w, r, rows, done)
}
