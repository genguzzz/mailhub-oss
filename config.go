package main

import (
	"bufio"
	"os"
	"strconv"
	"strings"
)

type IMAPAccount struct {
	Name, User, Pass, Host string
	Port                   int
	Folders                []string
	Backfill               uint32
}

type Config struct {
	Listen        string
	DataDir       string
	Token         string
	Proxy         string // socks5://host:port — all egress goes here, no direct fallback
	RetentionDays int
	NS            struct {
		APIKey, Base, Domain string
		PollSeconds          int
		MailboxRefreshSecs   int
	}
	IMAP    []IMAPAccount
	BarkURL string
}

// loadEnvFile sets variables from KEY=VALUE lines unless already set in the environment.
func loadEnvFile(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return n
	}
	return def
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func LoadConfig() *Config {
	if p := os.Getenv("MAILHUB_ENV_FILE"); p != "" {
		loadEnvFile(p)
	}
	c := &Config{
		Listen:        env("MAILHUB_LISTEN", "127.0.0.1:8096"),
		DataDir:       env("MAILHUB_DATA", "./data"),
		Token:         os.Getenv("MAILHUB_TOKEN"),
		Proxy:         env("MAILHUB_PROXY", "socks5://127.0.0.1:10820"),
		RetentionDays: envInt("MAILHUB_RETENTION_DAYS", 30),
		BarkURL:       os.Getenv("BARK_URL"),
	}
	c.NS.APIKey = os.Getenv("NODESEEK_API_KEY")
	c.NS.Base = env("NODESEEK_API_BASE", "https://seek.li/openapi/v1")
	c.NS.Domain = env("NODESEEK_DOMAIN", "nodeseek.org")
	c.NS.PollSeconds = envInt("NODESEEK_POLL_SECONDS", 15)
	c.NS.MailboxRefreshSecs = envInt("NODESEEK_MAILBOX_REFRESH_SECONDS", 300)
	for _, name := range splitList(os.Getenv("IMAP_ACCOUNTS")) {
		k := "IMAP_" + strings.ToUpper(name) + "_"
		a := IMAPAccount{
			Name: name, User: os.Getenv(k + "USER"), Pass: os.Getenv(k + "PASS"),
			Host: env(k+"HOST", "imap.gmail.com"), Port: envInt(k+"PORT", 993),
			Folders: splitList(env(k+"FOLDERS", `INBOX,\Junk`)), Backfill: uint32(envInt(k+"BACKFILL", 50)),
		}
		if a.User != "" && a.Pass != "" {
			c.IMAP = append(c.IMAP, a)
		}
	}
	return c
}
