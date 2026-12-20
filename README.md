# mailhub

A self-hosted mailbox manager in Go: one static binary, about 20 MB of RAM. It does three things:

- **NodeSeek Mail** (seek.li): uses the official Open API (`/openapi/v1`, `sk_live_` key). It tracks every mailbox on the account; creates, releases and restores mailboxes; and backfills recent mail for newly created ones.
- **Gmail / any IMAP**: built on [go-imap v2](https://github.com/emersion/go-imap). It opens folders read-only (EXAMINE), so read/unread state never changes. It keeps an IDLE push connection, refreshed every 9 minutes, and resumes from the last seen UID after a restart.
- **Verification codes**: extracts codes and verification links, offers a long-poll `wait` endpoint so scripts can block until a code arrives, and can optionally push codes to [Bark](https://github.com/Finb/Bark).

**All outbound traffic goes through a SOCKS5 proxy** (`MAILHUB_PROXY=socks5://host:port`). Both the NodeSeek HTTP client and the IMAP connections dial through it, and there is no silent direct fallback. Set `MAILHUB_PROXY=direct` to opt out explicitly.

Dependencies: go-imap v2, enmime (MIME parsing), golang.org/x/net/proxy (SOCKS5), modernc.org/sqlite (pure Go, no CGO).

## Quick start (Docker)

Multi-arch images (linux/amd64, linux/arm64) are published to GHCR:

```bash
docker run -d --name mailhub -p 127.0.0.1:8096:8096 -v mailhub-data:/data \
  -e MAILHUB_TOKEN=$(openssl rand -hex 24) \
  -e MAILHUB_PROXY=socks5://<proxy-host>:<port> \
  -e NODESEEK_API_KEY=sk_live_... \
  -e IMAP_ACCOUNTS=gmail -e IMAP_GMAIL_USER=you@gmail.com -e IMAP_GMAIL_PASS=<app-password> \
  ghcr.io/genguzzz/mailhub-oss:latest
```

Or put the same keys in a file and pass `--env-file mailhub.env` (see [`deploy/mailhub.env.example`](deploy/mailhub.env.example)).

- Inside the image, `MAILHUB_LISTEN=0.0.0.0:8096` and `MAILHUB_DATA=/data`. The container runs as non-root (uid 65532) on distroless.
- The server refuses to start on a non-loopback address without `MAILHUB_TOKEN`.
- In a container, `127.0.0.1` means the container itself. Point `MAILHUB_PROXY` at the host's address, or use `--network host`.
- `docker exec mailhub mailhub status` runs the CLI inside the container. `mailhub health` is the built-in healthcheck.

## CLI

The same binary is both the server (`mailhub serve`) and the client. The CLI reads `MAILHUB_URL` / `MAILHUB_TOKEN`, from the environment or from `/etc/mailhub/mailhub.env` (override with `$MAILHUB_ENV_FILE`).

```bash
mailhub status                              # proxy exit IP, account status
mailhub boxes                               # all mailboxes
mailhub ls --code --limit 10                # recent mails that carry a code
mailhub wait --to foo01 --timeout 180       # block until a new code arrives, print only the code
mailhub code --to foo01 --since 3600        # latest code from the last hour (returns immediately; exit 2 if none)
mailhub ns quota | ns check foo01 | ns create foo01 | ns release <id> | ns holds | ns restore <id>
```

## HTTP API

Every endpoint except `/health` requires `Authorization: Bearer $MAILHUB_TOKEN`. If you expose it publicly, put it behind a TLS reverse proxy. `/api/wait` needs a read timeout of more than 10 minutes.

| Method | Path | Notes |
|---|---|---|
| GET | `/health` | no auth |
| GET | `/api/status` | |
| GET | `/api/mailboxes` | |
| GET | `/api/messages?to=&from=&q=&since=&code=1&limit=&provider=&full=1` | `since` = seconds ago, epoch ms, or ISO |
| GET | `/api/messages/{uid}` | |
| GET | `/api/wait?to=&from=&q=&timeout=120&since=60&code=0` | long-poll, up to 600 s; returns `{code, links, message}`, or 404 on timeout. While someone is waiting, NodeSeek is polled every 4 s |
| GET | `/api/code?...` | returns immediately |
| POST | `/api/nodeseek/check` `{address}` | |
| POST | `/api/nodeseek/mailboxes` `{address}` | |
| DELETE | `/api/nodeseek/mailboxes/{id}` | |
| GET | `/api/nodeseek/holds` | |
| POST | `/api/nodeseek/holds/{id}/restore` | |
| GET | `/api/nodeseek/quotas` | |
| PUT | `/api/nodeseek/mails/{id}/read` `{read}` | |
| POST | `/api/sync` | |

## Configuration

All settings are environment variables. See [`deploy/mailhub.env.example`](deploy/mailhub.env.example).

| Variable | Default | |
|---|---|---|
| `MAILHUB_LISTEN` | `127.0.0.1:8096` | `0.0.0.0:8096` in Docker |
| `MAILHUB_DATA` | `./data` | SQLite store; `/data` in Docker |
| `MAILHUB_TOKEN` | | required unless listening on loopback |
| `MAILHUB_PROXY` | `socks5://127.0.0.1:10820` | `socks5://` / `socks5h://` (user:pass allowed) or `direct` |
| `MAILHUB_RETENTION_DAYS` | `30` | |
| `NODESEEK_API_KEY` | | NodeSeek is skipped if empty |
| `NODESEEK_POLL_SECONDS` | `15` | |
| `IMAP_ACCOUNTS` | | comma-separated names, e.g. `gmail,work` |
| `IMAP_<NAME>_USER` / `_PASS` | | |
| `IMAP_<NAME>_HOST` / `_PORT` | `imap.gmail.com` / `993` | |
| `IMAP_<NAME>_FOLDERS` | `INBOX,\Junk` | special-use names are resolved |
| `BARK_URL` | | e.g. `https://api.day.app/<key>` |

- **NodeSeek key**: on seek.li, go to Help & Support → Developer → Create key. Scopes: mail:read, mail:manage, mailbox:read, mailbox:write, folder:read, tag:read, storage:read, attachment:read. Besides the documented 60-request window, a stricter burst limiter (`AUTH_RATE_LIMITED`) trips at about 20 requests. mailhub spaces requests at least 1.5 s apart and backs off for 15 s, then 60 s, then 120 s on a 429.
- **Gmail**: turn on 2-Step Verification and create an app password at https://myaccount.google.com/apppasswords.

## Use as a library

The engine lives in the Go package `github.com/genguzzz/mailhub-oss/core`; the repo-root `main` is only the CLI, the Bearer-token check and `serve`. Another program can embed the whole mail service and add its own routes and tables:

```go
cfg := core.LoadConfig() // same MAILHUB_* / NODESEEK_* / IMAP_* variables
eg, _ := core.NewEgress(cfg.Proxy)
st, _ := core.OpenStore(cfg.DataDir) // st.DB() can hold the host app's own tables
srv := core.NewServer(cfg, st, core.NewNodeSeek(cfg, eg, st), core.NewIMAPWatcher(eg, st), eg)
srv.Start(ctx) // NodeSeek polling, IMAP IDLE, retention purge, Bark
http.Handle("/api/", myAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	if err := srv.Route(w, r); err != nil { // no auth inside Route
		srv.WriteErr(w, r, err)
	}
})))
```

Besides the HTTP routes, `core` offers direct access: `Store.Query(core.Filter{...})` (with `Mailbox`, `FromDomains`, `Since`, `Before`), `Store.Subscribe()` for new mail, `Server.WaitFor` to block for a code, `Store.AddressStats()` and `Store.CountAfter()` for per-address counts, and `ExtractCode` / `ExtractLinks`.

## Bare metal (systemd)

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o mailhub .
install -m 755 mailhub /usr/local/bin/mailhub
useradd --system --home /var/lib/mailhub --shell /usr/sbin/nologin mailhub
mkdir -p /var/lib/mailhub /etc/mailhub && chown mailhub:mailhub /var/lib/mailhub
cp deploy/mailhub.env.example /etc/mailhub/mailhub.env   # then edit; chmod 640, root:mailhub
cp deploy/mailhub.service /etc/systemd/system/ && systemctl enable --now mailhub
```

## Development

```bash
go test ./...   # unit tests + a fake NodeSeek API (429 retry, long-poll, auth, creating mailboxes)
```

## License

MIT
