package main

import "testing"

func TestExtractCode(t *testing.T) {
	cases := []struct{ subj, text, want string }{
		{"Your confirmation code:", "Your confirmation code: **** 1584 ****", "1584"},
		{"验证码", "您的验证码为 482913，10分钟内有效。订单号 20261206", "482913"},
		{"Sign in", "Your login code is 739-201", "739201"},
		{"欢迎注册", "感谢您注册 2026 年 价格 $58.80 订单 #79401", ""},
		{"GitHub", "Verification code\n\nAB12CD", "AB12CD"},
		{"Hi", "Order 12345678 shipped on 2026-12-05", ""},
		{"Confirm your email — Blossom Host", "Your verification code is 919059. Or click https://x.com/verify?token=abc", "919059"},
		{"New login", "someone logged in from IP 203.0.113.7 on 06.12.2026", ""},
	}
	for _, c := range cases {
		if got := ExtractCode(c.subj, c.text); got != c.want {
			t.Errorf("ExtractCode(%q,%q)=%q want %q", c.subj, c.text, got, c.want)
		}
	}
}

func TestExtractLinksAndStrip(t *testing.T) {
	l := ExtractLinks("go https://a.com/verify?token=1&amp;x=2 and https://a.com/home", "")
	if len(l) != 1 || l[0] != "https://a.com/verify?token=1&x=2" {
		t.Fatalf("links=%v", l)
	}
	if s := StripHTML("<style>x{}</style><p>Hi&nbsp;<b>there</b></p><br>code"); s != "Hi there\ncode" {
		t.Fatalf("strip=%q", s)
	}
}
