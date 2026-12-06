package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestEgressProxyValidation(t *testing.T) {
	for _, bad := range []string{"", "http://127.0.0.1:8080", "::bad"} {
		if _, err := NewEgress(bad); err == nil {
			t.Errorf("NewEgress(%q) should fail", bad)
		}
	}
	for _, ok := range []string{"socks5://127.0.0.1:10820", "socks5h://u:p@proxy:1080", "direct"} {
		if _, err := NewEgress(ok); err != nil {
			t.Errorf("NewEgress(%q): %v", ok, err)
		}
	}
}

func TestEgressDirect(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") }))
	defer ts.Close()
	eg, _ := NewEgress("direct")
	r, err := eg.HTTP.Get(ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	c, err := eg.Dial(context.Background(), ts.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}
