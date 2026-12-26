package web

import (
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/flocom/supplyharbor/internal/aliexpress"
	"github.com/flocom/supplyharbor/internal/relay"
	"github.com/flocom/supplyharbor/internal/supplier"
)

func relayError(w http.ResponseWriter, e *relay.Error) {
	var after any
	if e.RetryAfter > 0 {
		after = e.RetryAfter
		w.Header().Set("Retry-After", strconv.Itoa(e.RetryAfter))
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(e.Status)
	_, _ = w.Write(supplier.Encode(map[string]any{"relay_error": map[string]any{"code": e.Code, "message": e.Message, "retry_after": after}}))
}

func bad(message string) *relay.Error {
	return &relay.Error{Status: 400, Code: "bad_request", Message: message}
}

// shop lit et vérifie une demande signée.
func (s *Server) shop(w http.ResponseWriter, r *http.Request) (*relay.Shop, []byte, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		relayError(w, &relay.Error{Status: 413, Code: "too_large", Message: "Demande trop grande (1 Mo au plus) ou interrompue."})
		return nil, nil, false
	}
	h := r.Header
	shop, e := s.Relay.Authenticate(h.Get(relay.HeaderShop), h.Get(relay.HeaderTimestamp), h.Get(relay.HeaderNonce), h.Get(relay.HeaderSignature), r.Method, r.URL.RequestURI(), body)
	if e != nil {
		relayError(w, e)
		return nil, nil, false
	}
	return shop, body, true
}

// object lit un objet JSON. PHP écrit [] pour un tableau vide : c'est accepté.
func object(v any) (map[string]any, bool) {
	switch x := v.(type) {
	case nil:
		return map[string]any{}, true
	case map[string]any:
		return x, true
	case []any:
		return map[string]any{}, len(x) == 0
	}
	return nil, false
}

// common lit fresh, priority et meta.
func common(doc map[string]any) (relay.Input, *relay.Error) {
	in := relay.Input{Priority: supplier.Str(doc["priority"])}
	switch supplier.Str(doc["fresh"]) {
	case "", "false", "0":
	case "true", "1":
		in.Fresh = true
	default:
		return in, bad("fresh doit valoir true ou false.")
	}
	meta, ok := object(doc["meta"])
	if !ok {
		return in, bad("meta doit être un objet.")
	}
	in.Meta = relay.Meta{Total: supplier.Str(meta["expected_total"]), Currency: supplier.Str(meta["currency"]), Order: supplier.Str(meta["order"])}
	return in, nil
}

func (s *Server) callAliExpress(w http.ResponseWriter, r *http.Request) {
	shop, body, ok := s.shop(w, r)
	if !ok {
		return
	}
	doc, ok := supplier.Decode(body)
	if !ok {
		relayError(w, bad("Le corps doit être un objet JSON."))
		return
	}
	in, e := common(doc)
	if e != nil {
		relayError(w, e)
		return
	}
	params, ok := object(doc["params"])
	if !ok {
		relayError(w, bad("params doit être un objet."))
		return
	}
	for k := range params {
		if aliexpress.Reserved(k) {
			relayError(w, bad("Paramètre réservé au relais : "+supplier.SafeCode(k)+"."))
			return
		}
	}
	in.Request = supplier.Request{Op: supplier.Str(doc["method"]), Params: params}
	s.answer(w, r, shop, supplier.AliExpress, in)
}

func (s *Server) callCJ(w http.ResponseWriter, r *http.Request) {
	shop, body, ok := s.shop(w, r)
	if !ok {
		return
	}
	doc, ok := supplier.Decode(body)
	if !ok {
		relayError(w, bad("Le corps doit être un objet JSON."))
		return
	}
	in, e := common(doc)
	if e != nil {
		relayError(w, e)
		return
	}
	query, ok1 := object(doc["query"])
	params, ok2 := object(doc["body"])
	if !ok1 || !ok2 {
		relayError(w, bad("query et body doivent être des objets."))
		return
	}
	q := make(map[string]string, len(query))
	for k, v := range query {
		switch v.(type) {
		case map[string]any, []any:
			relayError(w, bad("query ne contient que des valeurs simples."))
			return
		}
		q[k] = supplier.Str(v)
	}
	verb, path := strings.ToUpper(supplier.Str(doc["verb"])), strings.Trim(supplier.Str(doc["path"]), "/")
	in.Request = supplier.Request{Op: verb + " " + path, Verb: verb, Path: path}
	if verb == http.MethodGet {
		in.Request.Query = q
	} else {
		in.Request.Params = params
	}
	s.answer(w, r, shop, supplier.CJ, in)
}

func (s *Server) answer(w http.ResponseWriter, r *http.Request, shop *relay.Shop, sup string, in relay.Input) {
	ans, e := s.Relay.Call(r.Context(), shop, sup, in)
	if e != nil {
		relayError(w, e)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	if ans.RetryAfter > 0 {
		h.Set("Retry-After", strconv.Itoa(ans.RetryAfter))
	}
	if ans.OrderState != "" {
		h.Set("X-SH-Order-State", ans.OrderState)
		h.Set("X-SH-Sandbox", strconv.FormatBool(ans.Sandbox))
	}
	if ans.Cached {
		h.Set("X-SH-Cached", "true")
	}
	if ans.Stale {
		h.Set("X-SH-Stale", "true")
	}
	if ans.Status < 200 || ans.Status > 599 {
		ans.Status = http.StatusOK
	}
	w.WriteHeader(ans.Status)
	_, _ = w.Write(ans.Body)
}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	shop, _, ok := s.shop(w, r)
	if !ok {
		return
	}
	v, e := s.Relay.StatusFor(shop)
	if e != nil {
		relayError(w, e)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(supplier.Encode(v))
}
