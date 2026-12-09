package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const cliHelp = `mailhub <command>
  serve                                运行服务（systemd / Docker 用）
  health                               探测本地 /health（Docker HEALTHCHECK 用）
  version                              打印版本
  status                               服务/代理出口/各账号状态
  boxes [--json]                       所有邮箱（NodeSeek 多邮箱 + IMAP 账号）
  ls [--to x] [--from y] [--q kw] [--code] [--since 3600] [--limit 20] [--provider imap|nodeseek] [--json]
  show <uid>                           邮件详情
  code [--to x] [--from y] [--since 600]       最近一封带验证码的邮件（立即返回）
  wait [--to x] [--from y] [--timeout 120] [--since 60] [--any] [--json]
                                       阻塞等新验证码邮件，只打印验证码（--any：任意新邮件）
  ns quota | ns list | ns check <addr> | ns create <addr> | ns release <id> | ns holds | ns restore <id>
  sync                                 立即拉取
地址可省略域名（默认 @nodeseek.org）。
环境：MAILHUB_URL（默认 http://$MAILHUB_LISTEN）、MAILHUB_TOKEN；默认读 /etc/mailhub/mailhub.env 或 $MAILHUB_ENV_FILE。`

type cli struct {
	base, token string
}

func (c *cli) call(method, path string, body any) (int, map[string]any, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := (&http.Client{Timeout: 11 * time.Minute}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	var j map[string]any
	json.NewDecoder(resp.Body).Decode(&j)
	if resp.StatusCode >= 400 && resp.StatusCode != 404 {
		b, _ := json.Marshal(j)
		return resp.StatusCode, j, fmt.Errorf("HTTP %d %s", resp.StatusCode, b)
	}
	return resp.StatusCode, j, nil
}

func parseFlags(args []string) (map[string]string, []string) {
	flags, pos := map[string]string{}, []string{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "--") {
			k, v, ok := strings.Cut(a[2:], "=")
			if !ok {
				v = "1"
				if i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") && !boolFlag[k] {
					v = args[i+1]
					i++
				}
			}
			flags[k] = v
		} else {
			pos = append(pos, a)
		}
	}
	return flags, pos
}

var boolFlag = map[string]bool{"json": true, "code": true, "any": true, "full": true}

func qs(kv ...string) string {
	v := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] != "" {
			v.Set(kv[i], kv[i+1])
		}
	}
	return v.Encode()
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

var cst = time.FixedZone("CST", 8*3600)

func fmtTime(s any) string {
	t, err := time.Parse(time.RFC3339, fmt.Sprint(s))
	if err != nil {
		return fmt.Sprint(s)
	}
	return t.In(cst).Format("2006-01-02 15:04:05")
}

func fmtMsg(m map[string]any) string {
	from := fmt.Sprint(m["from"])
	if n, _ := m["fromName"].(string); n != "" {
		from = n + " <" + from + ">"
	}
	target := fmt.Sprint(m["mailbox"])
	if to, _ := m["to"].(string); to != "" && to != target {
		target = to + " (via " + target + ")"
	}
	code := ""
	if c, _ := m["code"].(string); c != "" {
		code = "   【" + c + "】"
	}
	return fmt.Sprintf("%s  %s  <- %s\n    %v%s\n    uid=%v", fmtTime(m["receivedAt"]), target, from, m["subject"], code, m["uid"])
}

func runCLI(args []string) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		fmt.Println(cliHelp)
		return 0
	}
	for _, f := range []string{os.Getenv("MAILHUB_ENV_FILE"), "/etc/mailhub/mailhub.env"} {
		if f != "" {
			if _, err := os.Stat(f); err == nil {
				loadEnvFile(f)
				break
			}
		}
	}
	c := &cli{base: env("MAILHUB_URL", "http://"+env("MAILHUB_LISTEN", "127.0.0.1:8096")), token: os.Getenv("MAILHUB_TOKEN")}
	c.base = strings.TrimRight(c.base, "/")
	flags, pos := parseFlags(args[1:])
	fail := func(err error) int { fmt.Fprintln(os.Stderr, err); return 1 }
	get := func(method, path string, body any) (int, map[string]any, bool) {
		st, j, err := c.call(method, path, body)
		if err != nil {
			fail(err)
			return st, j, false
		}
		return st, j, true
	}
	codeFlag := ""
	if flags["code"] != "" {
		codeFlag = "1"
	}
	switch args[0] {
	case "status":
		if _, j, ok := get("GET", "/api/status", nil); ok {
			printJSON(j)
		} else {
			return 1
		}
	case "boxes":
		_, j, ok := get("GET", "/api/mailboxes", nil)
		if !ok {
			return 1
		}
		if flags["json"] != "" {
			printJSON(j)
			break
		}
		list, _ := j["data"].([]any)
		for _, x := range list {
			b := x.(map[string]any)
			last := ""
			if b["lastMessageAt"] != nil {
				last = "  last=" + fmtTime(b["lastMessageAt"])
			}
			fmt.Printf("%-8v %-8v %-7v %-42v msgs=%v%s\n", b["provider"], b["id"], b["status"], b["address"], b["messages"], last)
		}
	case "ls":
		_, j, ok := get("GET", "/api/messages?"+qs("to", flags["to"], "from", flags["from"], "q", flags["q"], "code", codeFlag,
			"since", flags["since"], "limit", firstNonEmpty(flags["limit"], "20"), "provider", flags["provider"]), nil)
		if !ok {
			return 1
		}
		if flags["json"] != "" {
			printJSON(j)
			break
		}
		list, _ := j["data"].([]any)
		if len(list) == 0 {
			fmt.Println("(empty)")
		}
		var parts []string
		for _, x := range list {
			parts = append(parts, fmtMsg(x.(map[string]any)))
		}
		fmt.Println(strings.Join(parts, "\n\n"))
	case "show":
		if len(pos) == 0 {
			return fail(fmt.Errorf("usage: mailhub show <uid>"))
		}
		_, j, ok := get("GET", "/api/messages/"+url.PathEscape(pos[0]), nil)
		if !ok {
			return 1
		}
		if d, has := j["data"]; has {
			printJSON(d)
		} else {
			printJSON(j)
		}
	case "code", "wait":
		path := "/api/code"
		if args[0] == "wait" {
			path = "/api/wait"
		}
		code := "1"
		if flags["any"] != "" {
			code = "0"
		}
		st, j, ok := get("GET", path+"?"+qs("to", flags["to"], "from", flags["from"], "q", flags["q"], "since", flags["since"],
			"timeout", flags["timeout"], "code", code), nil)
		if !ok {
			return 1
		}
		if st == 404 {
			fmt.Fprintln(os.Stderr, "no matching mail")
			return 2
		}
		if flags["json"] != "" {
			printJSON(j)
		} else if cd, _ := j["code"].(string); cd != "" && flags["any"] == "" {
			fmt.Println(cd)
		} else {
			out := fmtMsg(j["message"].(map[string]any))
			if links, _ := j["links"].([]any); len(links) > 0 {
				for _, l := range links {
					out += "\n    " + fmt.Sprint(l)
				}
			}
			fmt.Println(out)
		}
	case "sync":
		if _, j, ok := get("POST", "/api/sync", nil); ok {
			printJSON(j)
		} else {
			return 1
		}
	case "ns":
		if len(pos) == 0 {
			fmt.Println(cliHelp)
			return 1
		}
		arg := ""
		if len(pos) > 1 {
			arg = pos[1]
		}
		var st int
		var j map[string]any
		var ok bool
		switch pos[0] {
		case "quota":
			st, j, ok = get("GET", "/api/nodeseek/quotas", nil)
		case "list":
			st, j, ok = get("GET", "/api/nodeseek/mailboxes", nil)
		case "check":
			st, j, ok = get("POST", "/api/nodeseek/check", map[string]string{"address": arg})
		case "create":
			st, j, ok = get("POST", "/api/nodeseek/mailboxes", map[string]string{"address": arg})
		case "release":
			st, j, ok = get("DELETE", "/api/nodeseek/mailboxes/"+arg, nil)
		case "holds":
			st, j, ok = get("GET", "/api/nodeseek/holds", nil)
		case "restore":
			st, j, ok = get("POST", "/api/nodeseek/holds/"+arg+"/restore", nil)
		default:
			fmt.Println(cliHelp)
			return 1
		}
		_ = st
		if !ok {
			return 1
		}
		printJSON(j)
	default:
		fmt.Println(cliHelp)
		return 1
	}
	return 0
}
