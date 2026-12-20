package core

import (
	"fmt"
	"testing"
	"time"
)

func TestMessagesMailboxBefore(t *testing.T) {
	s, _, h := setup(t)
	base := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
	for i, m := range []Message{
		{Mailbox: "me@gmail.com", Subject: "old"},
		{Mailbox: "me@gmail.com", Rcpt: "me+a@gmail.com", Subject: "alias"},
		{Mailbox: "other@gmail.com", Subject: "other"},
	} {
		m.UID, m.Provider, m.From, m.ReceivedAt = fmt.Sprint("m", i), "imap", "x@y.z", base.Add(time.Duration(i)*time.Minute)
		s.Store.Save(&m)
	}
	count := func(path string) int {
		code, j := req(t, h, "GET", path, "")
		if code != 200 {
			t.Fatalf("%s: %d %v", path, code, j)
		}
		return len(j["data"].([]any))
	}
	if n := count("/api/messages?mailbox=ME@gmail.com"); n != 2 {
		t.Errorf("mailbox: %d", n)
	}
	if n := count("/api/messages?mailbox=me%2Ba@gmail.com"); n != 1 {
		t.Errorf("mailbox alias: %d", n)
	}
	if n := count(fmt.Sprintf("/api/messages?mailbox=me@gmail.com&before=%d", base.Add(time.Minute).UnixMilli())); n != 1 {
		t.Errorf("before ms: %d", n)
	}
	if n := count("/api/messages?before=" + base.Add(90*time.Second).Format(time.RFC3339)); n != 2 {
		t.Errorf("before ISO: %d", n)
	}
	if code, _ := req(t, h, "GET", "/api/nope", ""); code != 404 {
		t.Errorf("unknown route: %d", code)
	}
}
