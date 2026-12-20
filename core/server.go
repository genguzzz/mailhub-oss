package core

import (
	"context"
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

// Server is the mail HTTP API (/api/status, mailboxes, messages, wait, code, sync, nodeseek/*) plus the
// background loops that keep the store filled. It does no authentication: callers wrap Route with their own.
type Server struct {
	Cfg   *Config
	Store *Store
	NS    *NodeSeek
	IMAP  *IMAPWatcher
	Eg    *Egress

	activeWaits atomic.Int32
}

func NewServer(cfg *Config, st *Store, ns *NodeSeek, iw *IMAPWatcher, eg *Egress) *Server {
	return &Server{Cfg: cfg, Store: st, NS: ns, IMAP: iw, Eg: eg}
}

// ActiveWaits is the number of WaitFor calls currently blocked.
func (s *Server) ActiveWaits() int32 { return s.activeWaits.Load() }

// WriteJSON writes v as indented JSON with the given status code.
func WriteJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	enc.Encode(v)
}

// ParseSince parses a time parameter: epoch milliseconds (> 1e12), seconds ago, or RFC 3339. Empty or invalid
// input returns def.
func ParseSince(v string, def time.Time) time.Time {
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

// Brief returns a copy of m with Text cut to 1500 characters (list views).
func Brief(m *Message) *Message {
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
	return Filter{To: q.Get("to"), From: q.Get("from"), Q: q.Get("q"), Provider: q.Get("provider"), Mailbox: q.Get("mailbox"), Limit: lim}
}

// WaitFor returns the newest stored match since f.Since, or blocks until one arrives or timeout (nil, nil).
// While it blocks, NodeSeek is polled fast.
func (s *Server) WaitFor(ctx context.Context, f Filter, timeout time.Duration) (*Message, error) {
	ch, unsub := s.Store.Subscribe() // subscribe first so nothing slips between query and wait
	defer unsub()
	f.Limit = 1
	if l, err := s.Store.Query(f); err != nil || len(l) > 0 {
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
	s.NS.Kick()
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

// Start launches the background loops and returns: NodeSeek polling, IMAP IDLE watchers, hourly retention
// purge, fast NodeSeek polling while a wait is pending, and a log line + Bark push for every new mail.
// Everything stops when ctx is done.
func (s *Server) Start(ctx context.Context) {
	ch, unsub := s.Store.Subscribe()
	go func() {
		defer unsub()
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-ch:
				c := ""
				if m.Code != "" {
					c = " | code=" + m.Code
				}
				log.Printf("new mail [%s] %s <- %s | %s%s", m.Provider, m.Mailbox, m.From, m.Subject, c)
				go notifyBark(s.Cfg, m)
			}
		}
	}()
	every(ctx, time.Hour, func() {
		if n := s.Store.Purge(s.Cfg.RetentionDays); n > 0 {
			log.Printf("purged %d old mails", n)
		}
	})
	go s.NS.Run(ctx, func() bool { return s.activeWaits.Load() > 0 })
	go s.IMAP.Run(ctx, s.Cfg.IMAP)
	// while a wait is pending, poll NodeSeek every 4s
	every(ctx, 4*time.Second, func() {
		if s.activeWaits.Load() > 0 {
			s.NS.Kick()
		}
	})
}

// every runs f every d until ctx is done.
func every(ctx context.Context, d time.Duration, f func()) {
	go func() {
		t := time.NewTicker(d)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				f()
			}
		}
	}()
}

func notifyBark(cfg *Config, m *Message) {
	if cfg.BarkURL == "" || m.Code == "" {
		return
	}
	body := m.Mailbox + " · " + firstNonEmpty(m.FromName, m.From) + " · " + m.Subject
	if r := []rune(body); len(r) > 200 {
		body = string(r[:200])
	}
	u := strings.TrimRight(cfg.BarkURL, "/") + "/" + url.PathEscape(m.Code) + "/" + url.PathEscape(body) +
		"?group=mailhub&autoCopy=1&copy=" + url.QueryEscape(m.Code)
	c := &http.Client{Timeout: 10 * time.Second}
	if r, err := c.Get(u); err != nil {
		log.Printf("WARN bark: %v", err)
	} else {
		r.Body.Close()
	}
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}

var (
	reMbID     = regexp.MustCompile(`^/api/nodeseek/mailboxes/(\d+)$`)
	reHoldID   = regexp.MustCompile(`^/api/nodeseek/holds/(\d+)/restore$`)
	reMailRead = regexp.MustCompile(`^/api/nodeseek/mails/(\d+)/read$`)
)

// WriteErr writes err returned by Route: an *APIError keeps its status (502 when outside 4xx/5xx), anything
// else is logged and becomes a 500.
func (s *Server) WriteErr(w http.ResponseWriter, r *http.Request, err error) {
	var ae *APIError
	if errors.As(err, &ae) {
		code := ae.Status
		if code < 400 || code > 599 {
			code = 502
		}
		WriteJSON(w, code, map[string]string{"error": ae.Code, "message": ae.Message})
		return
	}
	log.Printf("WARN http %s %s: %v", r.Method, r.URL.Path, err)
	WriteJSON(w, 500, map[string]string{"error": "internal", "message": err.Error()})
}

func readBody(r *http.Request) map[string]any {
	var b map[string]any
	json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<16)).Decode(&b)
	if b == nil {
		b = map[string]any{}
	}
	return b
}

// Route serves the mail API. It does no authentication. Unknown paths get a 404 written here (nil error);
// other failures are returned for WriteErr.
func (s *Server) Route(w http.ResponseWriter, r *http.Request) error {
	p, q, m := r.URL.Path, r.URL.Query(), r.Method
	ctx := r.Context()
	switch {
	case m == "GET" && p == "/api/status":
		ip, err := s.Eg.IP(ctx)
		if err != nil {
			ip = "ERROR " + err.Error()
		}
		WriteJSON(w, 200, map[string]any{
			"ok": true, "egressIp": ip, "proxy": s.Cfg.Proxy,
			"nodeseek":    map[string]any{"enabled": s.NS.Enabled(), "lastOk": s.Store.KVGet("nodeseek:lastOk"), "lastError": s.Store.KVGet("nodeseek:lastError")},
			"imap":        s.IMAP.Status(),
			"activeWaits": s.activeWaits.Load(),
		})
	case m == "GET" && p == "/api/mailboxes":
		l, err := s.Store.Mailboxes()
		if err != nil {
			return err
		}
		WriteJSON(w, 200, map[string]any{"data": l})
	case m == "GET" && p == "/api/messages":
		f := filterFrom(q)
		f.Since = ParseSince(q.Get("since"), time.Time{})
		f.HasCode = q.Get("code") == "1"
		if b := q.Get("before"); b != "" {
			f.Before = ParseSince(b, time.Time{})
		}
		l, err := s.Store.Query(f)
		if err != nil {
			return err
		}
		if q.Get("full") != "1" {
			for i := range l {
				l[i] = Brief(l[i])
			}
		}
		WriteJSON(w, 200, map[string]any{"data": l})
	case m == "GET" && strings.HasPrefix(p, "/api/messages/"):
		uid, _ := url.PathUnescape(strings.TrimPrefix(r.URL.EscapedPath(), "/api/messages/"))
		msg, err := s.Store.Get(uid)
		if err != nil {
			return err
		}
		if msg == nil {
			WriteJSON(w, 404, map[string]string{"error": "not found"})
			return nil
		}
		WriteJSON(w, 200, map[string]any{"data": msg})
	case m == "GET" && (p == "/api/wait" || p == "/api/code"):
		f := filterFrom(q)
		f.HasCode = q.Get("code") != "0"
		f.Since = ParseSince(q.Get("since"), time.Now().Add(-120*time.Second))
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
			WriteJSON(w, 404, map[string]string{"error": "no matching mail", "since": f.Since.UTC().Format(time.RFC3339)})
			return nil
		}
		WriteJSON(w, 200, map[string]any{"code": msg.Code, "links": msg.Links, "message": Brief(msg)})
	case m == "POST" && p == "/api/sync":
		s.NS.Kick()
		WriteJSON(w, 200, map[string]bool{"ok": true})
	case strings.HasPrefix(p, "/api/nodeseek"):
		return s.routeNS(w, r, p, m)
	default:
		WriteJSON(w, 404, map[string]string{"error": "not found"})
	}
	return nil
}

func (s *Server) routeNS(w http.ResponseWriter, r *http.Request, p, m string) error {
	ctx := r.Context()
	if !s.NS.Enabled() {
		WriteJSON(w, 400, map[string]string{"error": "NODESEEK_API_KEY not configured"})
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
		d, err := s.NS.Quotas(ctx)
		if err != nil {
			return err
		}
		WriteJSON(w, 200, map[string]any{"data": d})
	case m == "GET" && p == "/api/nodeseek/mailboxes":
		d, err := s.NS.ListMailboxes(ctx)
		if err != nil {
			return err
		}
		s.Store.KVSet("nodeseek:dirty", "1")
		WriteJSON(w, 200, map[string]any{"data": d})
	case m == "POST" && p == "/api/nodeseek/check":
		a, ok, err := s.NS.Check(ctx, fmt.Sprint(readBody(r)["address"]))
		if err != nil {
			return err
		}
		WriteJSON(w, 200, map[string]any{"address": a, "available": ok})
	case m == "POST" && p == "/api/nodeseek/mailboxes":
		addr, _ := readBody(r)["address"].(string)
		d, err := s.NS.Create(ctx, addr)
		if err != nil {
			return err
		}
		WriteJSON(w, 201, map[string]any{"data": d})
	case m == "DELETE" && id(reMbID) > 0:
		d, err := s.NS.Release(ctx, id(reMbID))
		if err != nil {
			return err
		}
		WriteJSON(w, 202, map[string]any{"data": d})
	case m == "GET" && p == "/api/nodeseek/holds":
		d, err := s.NS.Holds(ctx)
		if err != nil {
			return err
		}
		WriteJSON(w, 200, map[string]any{"data": d})
	case m == "POST" && id(reHoldID) > 0:
		d, err := s.NS.Restore(ctx, id(reHoldID))
		if err != nil {
			return err
		}
		WriteJSON(w, 200, map[string]any{"data": d})
	case m == "PUT" && id(reMailRead) > 0:
		read := true
		if v, ok := readBody(r)["read"].(bool); ok {
			read = v
		}
		if err := s.NS.MarkRead(ctx, id(reMailRead), read); err != nil {
			return err
		}
		WriteJSON(w, 200, map[string]bool{"ok": true})
	default:
		WriteJSON(w, 404, map[string]string{"error": "not found"})
	}
	return nil
}
