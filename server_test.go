package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fake NodeSeek API
type fakeNS struct {
	mails   []nsMail
	created []string
	hits429 atomic.Int32
	calls   atomic.Int32
	mu      chan struct{}
}

func (f *fakeNS) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer sk_live_test" {
			w.WriteHeader(401)
			return
		}
		if f.hits429.Load() > 0 {
			f.hits429.Add(-1)
			w.WriteHeader(429)
			fmt.Fprint(w, `{"error":{"code":"AUTH_RATE_LIMITED","message":"slow down"}}`)
			return
		}
		w.Header().Set("X-Ratelimit-Remaining", "50")
		<-f.mu
		defer func() { f.mu <- struct{}{} }()
		p := r.URL.Path
		switch {
		case p == "/mailboxes" && r.Method == "GET":
			fmt.Fprint(w, `{"data":[{"id":1,"address":"a01@nodeseek.org","status":1,"createdAt":"2026-12-01T00:00:00Z"}]}`)
		case p == "/mailboxes/check":
			avail := r.URL.Query().Get("address") != "taken@nodeseek.org"
			fmt.Fprintf(w, `{"data":{"available":%v}}`, avail)
		case p == "/mailboxes" && r.Method == "POST":
			var b map[string]string
			json.NewDecoder(r.Body).Decode(&b)
			f.created = append(f.created, b["address"])
			w.WriteHeader(201)
			fmt.Fprintf(w, `{"data":{"id":2,"address":%q}}`, b["address"])
		case p == "/mails":
			json.NewEncoder(w).Encode(map[string]any{"data": f.mails})
		case p == "/mails/unread":
			fmt.Fprint(w, `{"data":[],"page":{"hasMore":false,"nextCursor":""}}`)
		case strings.HasPrefix(p, "/mails/"):
			for _, m := range f.mails {
				if fmt.Sprintf("/mails/%d", m.ID) == p {
					json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"mail": m}})
					return
				}
			}
			w.WriteHeader(404)
			fmt.Fprint(w, `{"error":{"code":"not_found","message":"x"}}`)
		default:
			w.WriteHeader(404)
			fmt.Fprint(w, `{"error":{"code":"not_found","message":"x"}}`)
		}
	})
}

func setup(t *testing.T) (*Server, *fakeNS, *httptest.Server) {
	t.Helper()
	f := &fakeNS{mu: make(chan struct{}, 1)}
	f.mu <- struct{}{}
	api := httptest.NewServer(f.handler(t))
	t.Cleanup(api.Close)
	cfg := &Config{Token: "tok"}
	cfg.NS.APIKey, cfg.NS.Base, cfg.NS.Domain, cfg.NS.PollSeconds, cfg.NS.MailboxRefreshSecs = "sk_live_test", api.URL, "nodeseek.org", 1, 300
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	eg, _ := NewEgress("socks5://127.0.0.1:1") // unused in tests except /api/status
	ns := NewNodeSeek(cfg, eg, st)
	ns.http, ns.minGap, ns.backoff = api.Client(), 0, 10*time.Millisecond
	s := &Server{cfg: cfg, store: st, ns: ns, imap: NewIMAPWatcher(eg, st), eg: eg}
	h := httptest.NewServer(s.Handler())
	t.Cleanup(h.Close)
	return s, f, h
}

func req(t *testing.T, h *httptest.Server, method, path, body string) (int, map[string]any) {
	t.Helper()
	r, _ := http.NewRequest(method, h.URL+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer tok")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var j map[string]any
	json.NewDecoder(resp.Body).Decode(&j)
	return resp.StatusCode, j
}

func TestAuth(t *testing.T) {
	_, _, h := setup(t)
	resp, _ := http.Get(h.URL + "/api/mailboxes")
	if resp.StatusCode != 401 {
		t.Fatalf("want 401, got %d", resp.StatusCode)
	}
	resp, _ = http.Get(h.URL + "/health")
	if resp.StatusCode != 200 {
		t.Fatalf("health %d", resp.StatusCode)
	}
}

func TestPollAndQuery(t *testing.T) {
	s, f, h := setup(t)
	f.mails = []nsMail{{ID: 10, ToAddress: "A01@nodeseek.org", FromAddress: "no-reply@x.com", FromName: "X", Subject: "Your code",
		BodyText: "Your verification code is 482913.", ReceivedAt: time.Now().UTC().Format(time.RFC3339)}}
	f.hits429.Store(1) // first call rate-limited, must be retried transparently
	n, err := s.ns.Poll(context.Background(), []string{"inbox"}, 0, 20, true)
	if err != nil || n != 1 {
		t.Fatalf("poll n=%d err=%v", n, err)
	}
	if n, _ := s.ns.Poll(context.Background(), []string{"inbox"}, 0, 20, false); n != 0 {
		t.Fatalf("second poll should add nothing, got %d", n)
	}
	code, j := req(t, h, "GET", "/api/code?to=a01&since=600", "")
	if code != 200 || j["code"] != "482913" {
		t.Fatalf("code endpoint: %d %v", code, j)
	}
	_, j = req(t, h, "GET", "/api/messages?from=x.com", "")
	if l := j["data"].([]any); len(l) != 1 {
		t.Fatalf("messages: %v", j)
	}
	if _, err := s.ns.RefreshMailboxes(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, j = req(t, h, "GET", "/api/mailboxes", "")
	b := j["data"].([]any)[0].(map[string]any)
	if b["address"] != "a01@nodeseek.org" || b["messages"].(float64) != 1 {
		t.Fatalf("mailboxes: %v", b)
	}
}

func TestWaitLongPoll(t *testing.T) {
	s, _, h := setup(t)
	go func() {
		time.Sleep(300 * time.Millisecond)
		s.store.Save(&Message{UID: "imap:g:INBOX:1:<x>", Provider: "imap", Account: "g", Mailbox: "me@gmail.com", From: "a@b.c",
			Subject: "Login code", Text: "Your login code is 739-201", Code: ExtractCode("Login code", "Your login code is 739-201"), ReceivedAt: time.Now()})
	}()
	start := time.Now()
	code, j := req(t, h, "GET", "/api/wait?to=me@gmail&timeout=5&since=1", "")
	if code != 200 || j["code"] != "739201" {
		t.Fatalf("wait: %d %v", code, j)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("wait took %s", d)
	}
	code, _ = req(t, h, "GET", "/api/wait?to=nobody&timeout=1", "")
	if code != 404 {
		t.Fatalf("timeout wait should 404, got %d", code)
	}
}

func TestCreateMailbox(t *testing.T) {
	_, f, h := setup(t)
	code, j := req(t, h, "POST", "/api/nodeseek/mailboxes", `{"address":"Foo01"}`)
	if code != 201 || len(f.created) != 1 || f.created[0] != "foo01@nodeseek.org" {
		t.Fatalf("create: %d %v %v", code, j, f.created)
	}
	code, _ = req(t, h, "POST", "/api/nodeseek/mailboxes", `{"address":"taken"}`)
	if code != 409 {
		t.Fatalf("taken should 409, got %d", code)
	}
	code, j = req(t, h, "POST", "/api/nodeseek/check", `{"address":"bar"}`)
	if code != 200 || j["available"] != true || j["address"] != "bar@nodeseek.org" {
		t.Fatalf("check: %d %v", code, j)
	}
}
