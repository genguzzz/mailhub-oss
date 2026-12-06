package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"golang.org/x/net/proxy"
)

// Egress: every outbound connection is dialed through the SOCKS5 proxy. No direct fallback.
// MAILHUB_PROXY=direct is an explicit opt-in to dial without a proxy (e.g. a container whose
// network already exits where you want); it is never chosen automatically.
type Egress struct {
	dialer proxy.ContextDialer
	HTTP   *http.Client
}

func NewEgress(proxyURL string) (*Egress, error) {
	if proxyURL == "direct" {
		d := &net.Dialer{Timeout: 15 * time.Second}
		tr := &http.Transport{DialContext: d.DialContext, TLSHandshakeTimeout: 15 * time.Second,
			MaxIdleConns: 4, IdleConnTimeout: 90 * time.Second, ForceAttemptHTTP2: true}
		return &Egress{dialer: d, HTTP: &http.Client{Transport: tr, Timeout: 30 * time.Second}}, nil
	}
	u, err := url.Parse(proxyURL)
	if err != nil || (u.Scheme != "socks5" && u.Scheme != "socks5h") {
		return nil, fmt.Errorf("MAILHUB_PROXY must be socks5://host:port or direct, got %q", proxyURL)
	}
	var auth *proxy.Auth
	if u.User != nil {
		pw, _ := u.User.Password()
		auth = &proxy.Auth{User: u.User.Username(), Password: pw}
	}
	d, err := proxy.SOCKS5("tcp", u.Host, auth, &net.Dialer{Timeout: 15 * time.Second})
	if err != nil {
		return nil, err
	}
	cd := d.(proxy.ContextDialer)
	tr := &http.Transport{
		Proxy:               nil,
		DialContext:         cd.DialContext, // hostname resolved by the proxy
		TLSHandshakeTimeout: 15 * time.Second,
		MaxIdleConns:        4,
		IdleConnTimeout:     90 * time.Second,
		ForceAttemptHTTP2:   true,
	}
	return &Egress{dialer: cd, HTTP: &http.Client{Transport: tr, Timeout: 30 * time.Second}}, nil
}

func (e *Egress) Dial(ctx context.Context, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return e.dialer.DialContext(ctx, "tcp", addr)
}

func (e *Egress) IP(ctx context.Context) (string, error) {
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://api.ipify.org", nil)
	r, err := e.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	b := make([]byte, 64)
	n, _ := r.Body.Read(b)
	return string(b[:n]), nil
}
