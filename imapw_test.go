package main

import (
	"strings"
	"testing"

	"github.com/jhillyerd/enmime"
)

func TestExtractRecipients(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		mailbox string
		want    string
	}{
		{
			name:    "direct gmail",
			raw:     "From: no-reply@x.com\r\nTo: Me <me@gmail.com>\r\nDelivered-To: me@gmail.com\r\nSubject: Hi\r\n\r\nbody",
			mailbox: "me@gmail.com",
			want:    "me@gmail.com",
		},
		{
			name:    "icloud forwarded to gmail",
			raw:     "From: no-reply@x.com\r\nTo: Alice <Alice@iCloud.com>\r\nDelivered-To: me@gmail.com\r\nSubject: Code\r\n\r\n123456",
			mailbox: "Me@Gmail.com",
			want:    "alice@icloud.com",
		},
		{
			name:    "icloud hide my email forwarded to gmail",
			raw:     "From: no-reply@x.com\r\nTo: happy.otter.0x@icloud.com\r\nDelivered-To: me@gmail.com\r\nSubject: Code\r\n\r\n123456",
			mailbox: "me@gmail.com",
			want:    "happy.otter.0x@icloud.com",
		},
		{
			name:    "gmail plus alias",
			raw:     "From: no-reply@github.com\r\nTo: me+github@gmail.com\r\nDelivered-To: me+github@gmail.com\r\nSubject: Code\r\n\r\n123456",
			mailbox: "me@gmail.com",
			want:    "me+github@gmail.com",
		},
		{
			name:    "bcc with stacked delivered-to",
			raw:     "From: no-reply@x.com\r\nTo: undisclosed-recipients:;\r\nDelivered-To: me@gmail.com\r\nDelivered-To: alice@icloud.com\r\nSubject: Code\r\n\r\n123456",
			mailbox: "me@gmail.com",
			want:    "alice@icloud.com",
		},
		{
			name:    "original-recipient rfc3464",
			raw:     "From: no-reply@x.com\r\nOriginal-Recipient: rfc822;alice@icloud.com\r\nDelivered-To: me@gmail.com\r\nSubject: Code\r\n\r\n123456",
			mailbox: "me@gmail.com",
			want:    "alice@icloud.com",
		},
		{
			name:    "gmail x-forwarded-for space separated",
			raw:     "From: no-reply@x.com\r\nX-Forwarded-For: orig@example.com me@gmail.com\r\nDelivered-To: me@gmail.com\r\nSubject: Code\r\n\r\n123456",
			mailbox: "me@gmail.com",
			want:    "orig@example.com",
		},
		{
			name:    "ignore ip address in x-forwarded-for",
			raw:     "From: no-reply@x.com\r\nX-Forwarded-For: 203.0.113.10\r\nDelivered-To: me@gmail.com\r\nSubject: Code\r\n\r\n123456",
			mailbox: "me@gmail.com",
			want:    "me@gmail.com",
		},
		{
			name:    "rfc2047 display name",
			raw:     "From: no-reply@x.com\r\nTo: =?UTF-8?B?5byg5LiJ?= <alice@icloud.com>\r\nDelivered-To: me@gmail.com\r\nSubject: Code\r\n\r\n123456",
			mailbox: "me@gmail.com",
			want:    "alice@icloud.com",
		},
		{
			name:    "many to recipients do not crowd out x-original-to",
			raw:     "From: no-reply@x.com\r\nTo: u1@a.com, u2@a.com, u3@a.com, u4@a.com, u5@a.com, u6@a.com\r\nX-Original-To: alice@icloud.com\r\nDelivered-To: me@gmail.com\r\nSubject: Hi\r\n\r\nbody",
			mailbox: "me@gmail.com",
			want:    "u1@a.com, u2@a.com, u3@a.com, u4@a.com, u5@a.com, alice@icloud.com",
		},
		{
			name:    "missing recipient headers fallback to mailbox",
			raw:     "From: no-reply@x.com\r\nSubject: Hi\r\n\r\nbody",
			mailbox: "Me@Gmail.com",
			want:    "me@gmail.com",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env, err := enmime.ReadEnvelope(strings.NewReader(c.raw))
			if err != nil {
				t.Fatalf("ReadEnvelope: %v", err)
			}
			if got := extractRecipients(env, c.mailbox); got != c.want {
				t.Fatalf("extractRecipients() = %q, want %q", got, c.want)
			}
		})
	}
}

func TestFmtMsgForwarded(t *testing.T) {
	direct := fmtMsg(map[string]any{
		"receivedAt": "2026-12-09T05:00:00Z",
		"mailbox":    "me@gmail.com",
		"to":         "me@gmail.com",
		"from":       "a@b.com",
		"subject":    "Hi",
		"uid":        "imap:1",
	})
	if strings.Contains(direct, "(via ") {
		t.Fatalf("direct mail should not show via: %s", direct)
	}
	fwd := fmtMsg(map[string]any{
		"receivedAt": "2026-12-09T05:00:00Z",
		"mailbox":    "me@gmail.com",
		"to":         "alice@icloud.com",
		"from":       "a@b.com",
		"subject":    "Code",
		"code":       "123456",
		"uid":        "imap:2",
	})
	if !strings.Contains(fwd, "alice@icloud.com (via me@gmail.com)") {
		t.Fatalf("forwarded mail should show original recipient: %s", fwd)
	}
}
