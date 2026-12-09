package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

var version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "serve" {
		serve()
		return
	}
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Println(version)
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "health" {
		os.Exit(health())
	}
	os.Exit(runCLI(os.Args[1:]))
}

// health probes the local /health endpoint (no token needed); used as the Docker HEALTHCHECK.
func health() int {
	addr := env("MAILHUB_LISTEN", "127.0.0.1:8096")
	if h, p, err := net.SplitHostPort(addr); err == nil && (h == "" || h == "0.0.0.0" || h == "::") {
		addr = net.JoinHostPort("127.0.0.1", p)
	}
	r, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + addr + "/health")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	r.Body.Close()
	if r.StatusCode != 200 {
		fmt.Fprintln(os.Stderr, "HTTP", r.StatusCode)
		return 1
	}
	return 0
}

func notifyBark(cfg *Config, m *Message) {
	if cfg.BarkURL == "" || m.Code == "" {
		return
	}
	target := m.Mailbox
	if m.To != "" && m.To != m.Mailbox {
		target = m.To
	}
	body := target + " · " + firstNonEmpty(m.FromName, m.From) + " · " + m.Subject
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

func serve() {
	log.SetFlags(0)
	log.SetOutput(logWriter{})
	cfg := LoadConfig()
	host, _, _ := net.SplitHostPort(cfg.Listen)
	if cfg.Token == "" && host != "127.0.0.1" && host != "localhost" {
		log.Fatal("refusing to listen on non-loopback without MAILHUB_TOKEN")
	}
	eg, err := NewEgress(cfg.Proxy)
	if err != nil {
		log.Fatal(err)
	}
	st, err := OpenStore(cfg.DataDir)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	ns := NewNodeSeek(cfg, eg, st)
	iw := NewIMAPWatcher(eg, st)
	srv := &Server{cfg: cfg, store: st, ns: ns, imap: iw, eg: eg}

	// log + push every new mail
	ch, _ := st.Subscribe()
	go func() {
		for m := range ch {
			c := ""
			if m.Code != "" {
				c = " | code=" + m.Code
			}
			target := m.Mailbox
			if m.To != "" && m.To != m.Mailbox {
				target = m.To + " (via " + m.Mailbox + ")"
			}
			log.Printf("new mail [%s] %s <- %s | %s%s", m.Provider, target, m.From, m.Subject, c)
			go notifyBark(cfg, m)
		}
	}()
	go func() {
		for range time.Tick(time.Hour) {
			if n := st.Purge(cfg.RetentionDays); n > 0 {
				log.Printf("purged %d old mails", n)
			}
		}
	}()

	hs := &http.Server{Addr: cfg.Listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		log.Printf("mailhub %s listening on %s, proxy %s", version, cfg.Listen, cfg.Proxy)
		if err := hs.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	go func() {
		ipctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if ip, err := eg.IP(ipctx); err != nil {
			log.Printf("WARN proxy check failed: %v", err)
		} else {
			log.Printf("egress ip via proxy: %s", ip)
		}
	}()
	go ns.Run(ctx, func() bool { return srv.activeWaits.Load() > 0 })
	go iw.Run(ctx, cfg.IMAP)
	// while a /api/wait is pending, poll NodeSeek every 4s
	go func() {
		for range time.Tick(4 * time.Second) {
			if srv.activeWaits.Load() > 0 {
				ns.Kick()
			}
		}
	}()

	<-ctx.Done()
	log.Print("stopping")
	sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	hs.Shutdown(sctx)
}

type logWriter struct{}

func (logWriter) Write(p []byte) (int, error) {
	return os.Stderr.Write(append([]byte(time.Now().UTC().Format("2006-01-02T15:04:05.000Z ")), p...))
}
