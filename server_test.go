package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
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

func TestForwardedRecipientQueryAndWait(t *testing.T) {
	s, _, h := setup(t)
	if err := s.store.UpsertMailbox("imap:gmail", "imap", "gmail", "gmail", "me@gmail.com", "active", "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.Save(&Message{
		UID: "imap:gmail:INBOX:1:<1>", Provider: "imap", Account: "gmail",
		Mailbox: "me@gmail.com", To: "Alice@iCloud.com", From: "auth@service.com",
		Subject: "Your code", Text: "Your verification code is 112233", Code: "112233",
		ReceivedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	// Query by forwarded recipient address
	code, j := req(t, h, "GET", "/api/code?to=alice@icloud.com&since=600", "")
	if code != 200 || j["code"] != "112233" {
		t.Fatalf("code by forwarded to: %d %v", code, j)
	}
	msg := j["message"].(map[string]any)
	if msg["mailbox"] != "me@gmail.com" || msg["to"] != "alice@icloud.com" {
		t.Fatalf("unexpected mailbox/to: %v", msg)
	}

	// Query by IMAP mailbox address remains backwards-compatible
	code, j = req(t, h, "GET", "/api/messages?to=me@gmail.com", "")
	if code != 200 || len(j["data"].([]any)) != 1 {
		t.Fatalf("messages by mailbox: %d %v", code, j)
	}

	// Mailbox message count still attributes forwarded mail to the IMAP account
	_, j = req(t, h, "GET", "/api/mailboxes", "")
	b := j["data"].([]any)[0].(map[string]any)
	if b["address"] != "me@gmail.com" || b["messages"].(float64) != 1 {
		t.Fatalf("mailboxes count: %v", b)
	}

	// Long-poll wait distinguishes concurrent forwarded recipients on the same Gmail account
	go func() {
		time.Sleep(150 * time.Millisecond)
		s.store.Save(&Message{
			UID: "imap:gmail:INBOX:2:<2>", Provider: "imap", Account: "gmail",
			Mailbox: "me@gmail.com", To: "carol@icloud.com", From: "auth@service.com",
			Subject: "Your code", Text: "Your verification code is 999999", Code: "999999",
			ReceivedAt: time.Now(),
		})
		time.Sleep(150 * time.Millisecond)
		s.store.Save(&Message{
			UID: "imap:gmail:INBOX:3:<3>", Provider: "imap", Account: "gmail",
			Mailbox: "me@gmail.com", To: "bob@icloud.com", From: "auth@service.com",
			Subject: "Your code", Text: "Your verification code is 445566", Code: "445566",
			ReceivedAt: time.Now(),
		})
	}()
	code, j = req(t, h, "GET", "/api/wait?to=bob@icloud.com&timeout=5&since=1", "")
	if code != 200 || j["code"] != "445566" {
		t.Fatalf("wait by forwarded to: %d %v", code, j)
	}
}

func TestLegacyDBMigration(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "mailhub.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`
CREATE TABLE messages (
  uid TEXT PRIMARY KEY, provider TEXT, account TEXT, mailbox TEXT, remote_id TEXT,
  from_addr TEXT, from_name TEXT, subject TEXT, text TEXT, received_at INTEGER,
  code TEXT, links TEXT, folder TEXT, inserted_at INTEGER);
INSERT INTO messages (uid,provider,account,mailbox,from_addr,subject,text,received_at,code,folder,inserted_at)
VALUES ('imap:legacy:1','imap','gmail','legacy@gmail.com','a@b.com','Old','Code 123456',1700000000000,'123456','INBOX',1700000000000);`)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	st, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore migration: %v", err)
	}
	old, err := st.Get("imap:legacy:1")
	if err != nil || old == nil || old.Mailbox != "legacy@gmail.com" || old.To != "" {
		t.Fatalf("legacy row: %+v err=%v", old, err)
	}
	if list, err := st.Query(Filter{To: "legacy@gmail.com"}); err != nil || len(list) != 1 {
		t.Fatalf("legacy query: len=%d err=%v", len(list), err)
	}
	if _, err := st.Save(&Message{
		UID: "imap:legacy:2", Provider: "imap", Account: "gmail",
		Mailbox: "legacy@gmail.com", To: "alias@icloud.com", From: "a@b.com",
		Subject: "New", Text: "Code 654321", Code: "654321", ReceivedAt: time.Now(),
	}); err != nil {
		t.Fatalf("save after migration: %v", err)
	}
	if list, err := st.Query(Filter{To: "alias@icloud.com"}); err != nil || len(list) != 1 || list[0].Code != "654321" {
		t.Fatalf("query new to_addr after migration: %+v err=%v", list, err)
	}
}
