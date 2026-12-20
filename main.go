package main

import (
	"context"
	"crypto/subtle"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/genguzzz/mailhub-oss/core"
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

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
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

// handler serves /health without auth and everything else behind the Bearer token (when one is set).
func handler(token string, srv *core.Server) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			core.WriteJSON(w, 200, map[string]bool{"ok": true})
			return
		}
		if token != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
			core.WriteJSON(w, 401, map[string]string{"error": "unauthorized"})
			return
		}
		if err := srv.Route(w, r); err != nil {
			srv.WriteErr(w, r, err)
		}
	})
}

func serve() {
	log.SetFlags(0)
	log.SetOutput(logWriter{})
	cfg := core.LoadConfig()
	host, _, _ := net.SplitHostPort(cfg.Listen)
	if cfg.Token == "" && host != "127.0.0.1" && host != "localhost" {
		log.Fatal("refusing to listen on non-loopback without MAILHUB_TOKEN")
	}
	eg, err := core.NewEgress(cfg.Proxy)
	if err != nil {
		log.Fatal(err)
	}
	st, err := core.OpenStore(cfg.DataDir)
	if err != nil {
		log.Fatal(err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv := core.NewServer(cfg, st, core.NewNodeSeek(cfg, eg, st), core.NewIMAPWatcher(eg, st), eg)
	hs := &http.Server{Addr: cfg.Listen, Handler: handler(cfg.Token, srv), ReadHeaderTimeout: 10 * time.Second}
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
	srv.Start(ctx)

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
