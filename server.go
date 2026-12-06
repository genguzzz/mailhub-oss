package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

type Server struct {
	cfg         *Config
	store       *Store
	ns          *NodeSeek
	imap        *IMAPWatcher
	eg          *Egress
	activeWaits atomic.Int32
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	enc.Encode(v)
}

func parseSince(v string, def time.Time) time.Time {
	if v == "" {
		return def
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n > 1e12 {
			return time.UnixMilli(n)
		}
		return time.Now().Add(-time.Duration(n) * time.Second) // seconds ago
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t
	}
	return def
}

func brief(m *Message) *Message {
	if m == nil {
		return nil
	}
	c := *m
	if r := []rune(c.Text); len(r) > 1500 {
		c.Text = string(r[:1500])
	}
	return &c
}

func filterFrom(q url.Values) Filter {
	lim, _ := strconv.Atoi(q.Get("limit"))
	return Filter{To: q.Get("to"), From: q.Get("from"), Q: q.Get("q"), Provider: q.Get("provider"), Limit: lim}
}

// WaitFor returns the newest stored match since `since`, or blocks until one arrives or timeout.
func (s *Server) WaitFor(ctx context.Context, f Filter, timeout time.Duration) (*Message, error) {
	ch, unsub := s.store.Subscribe() // subscribe first so nothing slips between query and wait
	defer unsub()
	f.Limit = 1
	if l, err := s.store.Query(f); err != nil || len(l) > 0 {
		if len(l) > 0 {
			return l[0], nil
		}
		return nil, err
	}
	if timeout <= 0 {
		return nil, nil
	}
	s.activeWaits.Add(1)
	defer s.activeWaits.Add(-1)
	s.ns.Kick()
	t := time.NewTimer(timeout)
	defer t.Stop()
	for {
		select {
		case m := <-ch:
			if f.Match(m) {
				return m, nil
			}
		case <-t.C:
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

var (
	reMbID     = regexp.MustCompile(`^/api/nodeseek/mailboxes/(\d+)$`)
	reHoldID   = regexp.MustCompile(`^/api/nodeseek/holds/(\d+)/restore$`)
	reMailRead = regexp.MustCompile(`^/api/nodeseek/mails/(\d+)/read$`)
)

func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			writeJSON(w, 200, map[string]bool{"ok": true})
			return
		}
		if s.cfg.Token != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.cfg.Token)) != 1 {
			writeJSON(w, 401, map[string]string{"error": "unauthorized"})
			return
		}
		if err := s.route(w, r); err != nil {
			var ae *APIError
			if errors.As(err, &ae) {
				code := ae.Status
				if code < 400 || code > 599 {
					code = 502
				}
				writeJSON(w, code, map[string]string{"error": ae.Code, "message": ae.Message})
				return
			}
			log.Printf("WARN http %s %s: %v", r.Method, r.URL.Path, err)
			writeJSON(w, 500, map[string]string{"error": "internal", "message": err.Error()})
		}
	})
}

func readBody(r *http.Request) map[string]any {
	var b map[string]any
	json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<16)).Decode(&b)
	if b == nil {
		b = map[string]any{}
	}
	return b
}

func (s *Server) route(w http.ResponseWriter, r *http.Request) error {
	p, q, m := r.URL.Path, r.URL.Query(), r.Method
	ctx := r.Context()
	switch {
	case m == "GET" && p == "/api/status":
		ip, err := s.eg.IP(ctx)
		if err != nil {
			ip = "ERROR " + err.Error()
		}
		writeJSON(w, 200, map[string]any{
			"ok": true, "egressIp": ip, "proxy": s.cfg.Proxy,
			"nodeseek":    map[string]any{"enabled": s.ns.Enabled(), "lastOk": s.store.KVGet("nodeseek:lastOk"), "lastError": s.store.KVGet("nodeseek:lastError")},
			"imap":        s.imap.Status(),
			"activeWaits": s.activeWaits.Load(),
		})
	case m == "GET" && p == "/api/mailboxes":
		l, err := s.store.Mailboxes()
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"data": l})
	case m == "GET" && p == "/api/messages":
		f := filterFrom(q)
		f.Since = parseSince(q.Get("since"), time.Time{})
		f.HasCode = q.Get("code") == "1"
		l, err := s.store.Query(f)
		if err != nil {
			return err
		}
		if q.Get("full") != "1" {
			for i := range l {
				l[i] = brief(l[i])
			}
		}
		writeJSON(w, 200, map[string]any{"data": l})
	case m == "GET" && strings.HasPrefix(p, "/api/messages/"):
		uid, _ := url.PathUnescape(strings.TrimPrefix(r.URL.EscapedPath(), "/api/messages/"))
		msg, err := s.store.Get(uid)
		if err != nil {
			return err
		}
		if msg == nil {
			writeJSON(w, 404, map[string]string{"error": "not found"})
			return nil
		}
		writeJSON(w, 200, map[string]any{"data": msg})
	case m == "GET" && (p == "/api/wait" || p == "/api/code"):
		f := filterFrom(q)
		f.HasCode = q.Get("code") != "0"
		f.Since = parseSince(q.Get("since"), time.Now().Add(-120*time.Second))
		timeout := time.Duration(0)
		if p == "/api/wait" {
			sec, _ := strconv.Atoi(q.Get("timeout"))
			if sec <= 0 {
				sec = 120
			}
			timeout = time.Duration(min(sec, 600)) * time.Second
		}
		msg, err := s.WaitFor(ctx, f, timeout)
		if err != nil {
			return err
		}
		if msg == nil {
			writeJSON(w, 404, map[string]string{"error": "no matching mail", "since": f.Since.UTC().Format(time.RFC3339)})
			return nil
		}
		writeJSON(w, 200, map[string]any{"code": msg.Code, "links": msg.Links, "message": brief(msg)})
	case m == "POST" && p == "/api/sync":
		s.ns.Kick()
		writeJSON(w, 200, map[string]bool{"ok": true})
	case strings.HasPrefix(p, "/api/nodeseek"):
		return s.routeNS(w, r, p, m)
	default:
		writeJSON(w, 404, map[string]string{"error": "not found"})
	}
	return nil
}

func (s *Server) routeNS(w http.ResponseWriter, r *http.Request, p, m string) error {
	ctx := r.Context()
	if !s.ns.Enabled() {
		writeJSON(w, 400, map[string]string{"error": "NODESEEK_API_KEY not configured"})
		return nil
	}
	id := func(re *regexp.Regexp) int64 {
		if mm := re.FindStringSubmatch(p); mm != nil {
			n, _ := strconv.ParseInt(mm[1], 10, 64)
			return n
		}
		return 0
	}
	switch {
	case m == "GET" && p == "/api/nodeseek/quotas":
		d, err := s.ns.Quotas(ctx)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"data": d})
	case m == "GET" && p == "/api/nodeseek/mailboxes":
		d, err := s.ns.ListMailboxes(ctx)
		if err != nil {
			return err
		}
		s.store.KVSet("nodeseek:dirty", "1")
		writeJSON(w, 200, map[string]any{"data": d})
	case m == "POST" && p == "/api/nodeseek/check":
		a, ok, err := s.ns.Check(ctx, fmt.Sprint(readBody(r)["address"]))
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"address": a, "available": ok})
	case m == "POST" && p == "/api/nodeseek/mailboxes":
		addr, _ := readBody(r)["address"].(string)
		d, err := s.ns.Create(ctx, addr)
		if err != nil {
			return err
		}
		writeJSON(w, 201, map[string]any{"data": d})
	case m == "DELETE" && id(reMbID) > 0:
		d, err := s.ns.Release(ctx, id(reMbID))
		if err != nil {
			return err
		}
		writeJSON(w, 202, map[string]any{"data": d})
	case m == "GET" && p == "/api/nodeseek/holds":
		d, err := s.ns.Holds(ctx)
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"data": d})
	case m == "POST" && id(reHoldID) > 0:
		d, err := s.ns.Restore(ctx, id(reHoldID))
		if err != nil {
			return err
		}
		writeJSON(w, 200, map[string]any{"data": d})
	case m == "PUT" && id(reMailRead) > 0:
		read := true
		if v, ok := readBody(r)["read"].(bool); ok {
			read = v
		}
		if err := s.ns.MarkRead(ctx, id(reMailRead), read); err != nil {
			return err
		}
		writeJSON(w, 200, map[string]bool{"ok": true})
	default:
		writeJSON(w, 404, map[string]string{"error": "not found"})
	}
	return nil
}
