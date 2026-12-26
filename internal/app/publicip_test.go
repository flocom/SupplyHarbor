package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestPublicIP(t *testing.T) {
	var body atomic.Value
	var hits atomic.Int32
	body.Store("")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(body.Load().(string)))
	}))
	defer srv.Close()
	for text, want := range map[string]string{
		"fl=1\nip=203.0.113.7\nts=2\n": "203.0.113.7",
		"ip=192.168.1.4\n":             "",
		"ip=2001:db8::1\n":             "",
		"ip=<script>\n":                "",
		"rien":                         "",
	} {
		body.Store(text)
		if got := readIP(context.Background(), srv.URL); got != want {
			t.Errorf("%q : %q", text, got)
		}
	}
	if readIP(context.Background(), "http://127.0.0.1:1") != "" || readIP(context.Background(), "") != "" {
		t.Error("adresse inventée")
	}
	body.Store("ip=203.0.113.7\n")
	hits.Store(0)
	a := &App{o: Options{Trace: srv.URL}}
	if a.PublicIP(context.Background()) != "203.0.113.7" || a.PublicIP(context.Background()) != "203.0.113.7" || hits.Load() != 1 {
		t.Errorf("%d demandes", hits.Load())
	}
}
