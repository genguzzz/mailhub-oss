package core

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jhillyerd/enmime"
)

// seed stores four messages: three to me@gmail.com (one via the +shop alias) and one to a NodeSeek box.
func seed(t *testing.T) (*Store, time.Time) {
	t.Helper()
	st, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	for i, m := range []Message{
		{Provider: "imap", Mailbox: "Me@gmail.com", From: "a@shop.com", Subject: "one"},
		{Provider: "imap", Mailbox: "me@gmail.com", Rcpt: "Me+shop@gmail.com", From: "noreply@mail.shop.com", Subject: "two", Code: "123456"},
		{Provider: "imap", Mailbox: "me@gmail.com", From: "x@notshop.com", Subject: "three"},
		{Provider: "nodeseek", Mailbox: "box1@nodeseek.org", From: "b@other.io", Subject: "four"},
	} {
		m.UID, m.ReceivedAt = "u"+string(rune('a'+i)), base.Add(time.Duration(i)*time.Minute)
		if ok, err := st.Save(&m); err != nil || !ok {
			t.Fatalf("save %d: %v %v", i, ok, err)
		}
	}
	return st, base
}

func subjects(l []*Message) string {
	var s []string
	for _, m := range l {
		s = append(s, m.Subject)
	}
	return strings.Join(s, ",")
}

func TestFilterMailboxDomainsBefore(t *testing.T) {
	st, base := seed(t)
	all, _ := st.Query(Filter{Limit: 100})
	cases := []struct {
		name string
		f    Filter
		want string
	}{
		{"mailbox exact", Filter{Mailbox: "ME@gmail.com"}, "three,two,one"},
		{"mailbox is not a substring match", Filter{Mailbox: "e@gmail.com"}, ""},
		{"mailbox matches rcpt", Filter{Mailbox: "me+shop@gmail.com"}, "two"},
		{"from domain and subdomain", Filter{FromDomains: []string{"Shop.com"}}, "two,one"},
		{"several domains", Filter{FromDomains: []string{"other.io", "notshop.com"}}, "four,three"},
		{"empty domain list matches nothing", Filter{FromDomains: []string{}}, ""},
		{"LIKE wildcards are literal", Filter{FromDomains: []string{"sho_.com"}}, ""},
		{"before", Filter{Before: base.Add(2 * time.Minute)}, "two,one"},
		{"since and before", Filter{Since: base.Add(time.Minute), Before: base.Add(3 * time.Minute)}, "three,two"},
		{"combined", Filter{Mailbox: "me@gmail.com", FromDomains: []string{"shop.com"}, HasCode: true}, "two"},
	}
	for _, c := range cases {
		l, err := st.Query(c.f)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := subjects(l); got != c.want {
			t.Errorf("%s: Query = %q, want %q", c.name, got, c.want)
		}
		// Match must agree with Query (WaitFor relies on both)
		var matched []*Message
		for _, m := range all {
			if c.f.Match(m) {
				matched = append(matched, m)
			}
		}
		if got := subjects(matched); got != c.want {
			t.Errorf("%s: Match = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestAddressStats(t *testing.T) {
	st, base := seed(t)
	s, err := st.AddressStats()
	if err != nil {
		t.Fatal(err)
	}
	if len(s) != 3 {
		t.Fatalf("want 3 addresses, got %v", s)
	}
	me := s["me@gmail.com"]
	if me.Messages != 3 || me.LastSubject != "three" || me.LastFrom != "x@notshop.com" || !me.LastAt.Equal(base.Add(2*time.Minute)) {
		t.Errorf("me@gmail.com: %+v", me)
	}
	if a := s["me+shop@gmail.com"]; a.Messages != 1 || a.LastSubject != "two" || !a.LastAt.Equal(base.Add(time.Minute)) {
		t.Errorf("alias: %+v", a)
	}
	if b := s["box1@nodeseek.org"]; b.Messages != 1 || b.LastFrom != "b@other.io" {
		t.Errorf("box1: %+v", b)
	}
}

func TestCountAfter(t *testing.T) {
	st, base := seed(t)
	c, err := st.CountAfter(map[string]int64{
		"ME@gmail.com":      base.Add(time.Minute).UnixMilli(), // strictly after: only "three"
		"me+shop@gmail.com": base.Add(time.Minute).UnixMilli(), // nothing newer
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"me@gmail.com": 1, "box1@nodeseek.org": 1}
	if len(c) != len(want) {
		t.Fatalf("CountAfter = %v, want %v", c, want)
	}
	for k, v := range want {
		if c[k] != v {
			t.Errorf("CountAfter[%s] = %d, want %d", k, c[k], v)
		}
	}
	c, _ = st.CountAfter(nil)
	if c["me@gmail.com"] != 3 || c["me+shop@gmail.com"] != 1 {
		t.Errorf("CountAfter(nil) = %v", c)
	}
}

func TestKVAndMailboxSeenAt(t *testing.T) {
	st, _ := seed(t)
	st.KVSet("k", "v")
	st.KVDelete("k")
	if v := st.KVGet("k"); v != "" {
		t.Fatalf("KVDelete left %q", v)
	}
	before := time.Now().UnixMilli()
	if err := st.UpsertMailbox("nodeseek:1", "nodeseek", "nodeseek", "1", "box1@nodeseek.org", "active", "", nil); err != nil {
		t.Fatal(err)
	}
	l, err := st.Mailboxes()
	if err != nil || len(l) != 1 {
		t.Fatalf("mailboxes %v %v", l, err)
	}
	if l[0].SeenAt < before || l[0].Messages != 1 {
		t.Errorf("mailbox: %+v", l[0])
	}
	if _, err := st.DB().Exec(`CREATE TABLE host_app (x INTEGER)`); err != nil {
		t.Errorf("DB(): %v", err)
	}
}

func TestAliasRcpt(t *testing.T) {
	cases := []struct{ raw, user, want string }{
		{"Delivered-To: me+shop01@gmail.com\r\nTo: Someone <other@x.com>\r\nSubject: hi\r\n\r\nb", "Me@gmail.com", "me+shop01@gmail.com"},
		{"X-Original-To: <ME+A@gmail.com>\r\nSubject: hi\r\n\r\nb", "me@gmail.com", "me+a@gmail.com"},
		{"To: a@x.com\r\nCc: Me <me+cc@gmail.com>\r\nSubject: hi\r\n\r\nb", "me@gmail.com", "me+cc@gmail.com"},
		{"To: me@gmail.com\r\nSubject: x\r\n\r\nb", "me@gmail.com", ""},
		{"To: me+x@other.com\r\nSubject: x\r\n\r\nb", "me@gmail.com", ""},
		{"To: mex+y@gmail.com\r\nSubject: x\r\n\r\nb", "me@gmail.com", ""},
	}
	for _, c := range cases {
		env, err := enmime.ReadEnvelope(strings.NewReader(c.raw))
		if err != nil {
			t.Fatal(err)
		}
		if got := aliasRcpt(env, c.user); got != c.want {
			t.Errorf("aliasRcpt(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}

func TestWaitForAlias(t *testing.T) {
	s, _, _ := setup(t)
	go func() {
		time.Sleep(200 * time.Millisecond)
		s.Store.Save(&Message{UID: "imap:g:INBOX:9:<y>", Provider: "imap", Mailbox: "me@gmail.com", Rcpt: "me+site@gmail.com",
			From: "a@site.com", Subject: "code", Code: "424242", ReceivedAt: time.Now()})
	}()
	m, err := s.WaitFor(context.Background(), Filter{Mailbox: "me+site@gmail.com", HasCode: true, Since: time.Now().Add(-time.Second)}, 3*time.Second)
	if err != nil || m == nil || m.Code != "424242" {
		t.Fatalf("WaitFor = %v, %v", m, err)
	}
	if n := s.ActiveWaits(); n != 0 {
		t.Fatalf("ActiveWaits = %d after return", n)
	}
}
