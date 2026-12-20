package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/genguzzz/mailhub-oss/core"
)

func TestHandlerAuth(t *testing.T) {
	st, err := core.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &core.Config{Token: "tok"}
	eg, _ := core.NewEgress("direct")
	srv := core.NewServer(cfg, st, core.NewNodeSeek(cfg, eg, st), core.NewIMAPWatcher(eg, st), eg)
	h := httptest.NewServer(handler(cfg.Token, srv))
	defer h.Close()

	get := func(path, auth string) int {
		r, _ := http.NewRequest("GET", h.URL+path, nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, c := range []struct {
		path, auth string
		want       int
	}{
		{"/health", "", 200},
		{"/api/mailboxes", "", 401},
		{"/api/mailboxes", "Bearer wrong", 401},
		{"/api/mailboxes", "Bearer tok", 200},
		{"/nope", "Bearer tok", 404},
	} {
		if got := get(c.path, c.auth); got != c.want {
			t.Errorf("GET %s (%q) = %d, want %d", c.path, c.auth, got, c.want)
		}
	}
}
