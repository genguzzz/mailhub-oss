package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// NodeSeek Mail (seek.li) official public API: https://seek.li/manage/developer/docs (key sk_live_...).

type APIError struct {
	Status        int
	Code, Message string
}

func (e *APIError) Error() string { return fmt.Sprintf("%d %s: %s", e.Status, e.Code, e.Message) }

type NodeSeek struct {
	cfg   *Config
	http  *http.Client
	store *Store
	kick  chan struct{} // wakes the poll loop early

	mu        sync.Mutex // serializes API calls
	last      time.Time
	remaining int
	reset     int64
	minGap    time.Duration // >=1.5s between calls in production
	backoff   time.Duration // first 429 wait (15s in production)
}

const nsAccount = "nodeseek"

func NewNodeSeek(cfg *Config, eg *Egress, st *Store) *NodeSeek {
	return &NodeSeek{cfg: cfg, http: eg.HTTP, store: st, kick: make(chan struct{}, 1), remaining: 60,
		minGap: 1500 * time.Millisecond, backoff: 15 * time.Second}
}

func (n *NodeSeek) Enabled() bool { return n.cfg.NS.APIKey != "" }

func (n *NodeSeek) Kick() {
	select {
	case n.kick <- struct{}{}:
	default:
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Rate limits: 60 req/window (x-ratelimit-*), plus an undocumented AUTH_RATE_LIMITED that trips on ~20-request
// bursts. Keep >=1.5s between calls and back off exponentially on 429.
func (n *NodeSeek) api(ctx context.Context, method, path string, body, out any) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	for attempt := 0; ; attempt++ {
		now := time.Now()
		if n.remaining <= 5 && n.reset > now.Unix() {
			if err := sleepCtx(ctx, time.Duration(n.reset-now.Unix()+1)*time.Second); err != nil {
				return err
			}
		}
		if gap := n.minGap - time.Since(n.last); gap > 0 {
			if err := sleepCtx(ctx, gap); err != nil {
				return err
			}
		}
		n.last = time.Now()
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequestWithContext(ctx, method, n.cfg.NS.Base+path, rd)
		req.Header.Set("Authorization", "Bearer "+n.cfg.NS.APIKey)
		req.Header.Set("Accept", "application/json")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := n.http.Do(req)
		if err != nil {
			return err
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if v, err := strconv.Atoi(resp.Header.Get("X-Ratelimit-Remaining")); err == nil {
			n.remaining = v
		}
		if v, err := strconv.ParseInt(resp.Header.Get("X-Ratelimit-Reset"), 10, 64); err == nil {
			n.reset = v
		}
		if resp.StatusCode == 429 && attempt < 3 {
			wait := n.backoff * time.Duration(1<<(2*attempt)) // 15s, 60s, 120s(capped)
			if wait > 120*time.Second {
				wait = 120 * time.Second
			}
			log.Printf("WARN nodeseek 429 on %s, waiting %s", path, wait)
			n.remaining = 0
			if err := sleepCtx(ctx, wait); err != nil {
				return err
			}
			continue
		}
		if resp.StatusCode >= 300 {
			var e struct {
				Error struct{ Code, Message string } `json:"error"`
			}
			if json.Unmarshal(raw, &e) == nil && e.Error.Code != "" {
				return &APIError{resp.StatusCode, e.Error.Code, e.Error.Message}
			}
			return &APIError{resp.StatusCode, "error", string(raw[:min(len(raw), 200)])}
		}
		if out != nil {
			if err := json.Unmarshal(raw, out); err != nil {
				return &APIError{502, "bad_response", string(raw[:min(len(raw), 200)])}
			}
		}
		return nil
	}
}

func (n *NodeSeek) Normalize(addr string) (string, error) {
	addr = strings.ToLower(strings.TrimSpace(addr))
	if addr == "" {
		return "", &APIError{400, "bad_address", "address required"}
	}
	if !strings.Contains(addr, "@") {
		addr += "@" + n.cfg.NS.Domain
	}
	return addr, nil
}

type nsMailbox struct {
	ID        int64  `json:"id"`
	Address   string `json:"address"`
	Status    int    `json:"status"`
	CreatedAt string `json:"createdAt"`
}

type nsMail struct {
	ID               int64  `json:"id"`
	MailboxID        int64  `json:"mailboxId"`
	FromAddress      string `json:"fromAddress"`
	FromName         string `json:"fromName"`
	ToAddress        string `json:"toAddress"`
	Subject          string `json:"subject"`
	BodyText         string `json:"bodyText"`
	BodyHTML         string `json:"bodyHtml"`
	ReceivedAt       string `json:"receivedAt"`
	VerificationCode string `json:"verificationCode"`
}

func (n *NodeSeek) ListMailboxes(ctx context.Context) ([]json.RawMessage, error) {
	var r struct{ Data []json.RawMessage }
	err := n.api(ctx, "GET", "/mailboxes", nil, &r)
	return r.Data, err
}

func (n *NodeSeek) Check(ctx context.Context, addr string) (string, bool, error) {
	a, err := n.Normalize(addr)
	if err != nil {
		return "", false, err
	}
	var r struct{ Data struct{ Available bool } }
	err = n.api(ctx, "POST", "/mailboxes/check?address="+url.QueryEscape(a), nil, &r)
	return a, r.Data.Available, err
}

func (n *NodeSeek) Create(ctx context.Context, addr string) (json.RawMessage, error) {
	a, ok, err := n.Check(ctx, addr)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, &APIError{409, "unavailable", a + " is not available"}
	}
	var r struct{ Data json.RawMessage }
	if err := n.api(ctx, "POST", "/mailboxes", map[string]string{"address": a}, &r); err != nil {
		return nil, err
	}
	log.Printf("nodeseek: created mailbox %s", a)
	n.store.KVSet("nodeseek:dirty", "1")
	n.Kick()
	return r.Data, nil
}

func (n *NodeSeek) Release(ctx context.Context, id int64) (json.RawMessage, error) {
	var r struct{ Data json.RawMessage }
	err := n.api(ctx, "DELETE", fmt.Sprintf("/mailboxes/%d", id), nil, &r)
	n.store.KVSet("nodeseek:dirty", "1")
	return r.Data, err
}

func (n *NodeSeek) Holds(ctx context.Context) (json.RawMessage, error) {
	var r struct{ Data json.RawMessage }
	err := n.api(ctx, "GET", "/mailbox-release-holds", nil, &r)
	return r.Data, err
}

func (n *NodeSeek) Restore(ctx context.Context, id int64) (json.RawMessage, error) {
	var r struct{ Data json.RawMessage }
	err := n.api(ctx, "POST", fmt.Sprintf("/mailbox-release-holds/%d/restore", id), nil, &r)
	n.store.KVSet("nodeseek:dirty", "1")
	return r.Data, err
}

func (n *NodeSeek) Quotas(ctx context.Context) (json.RawMessage, error) {
	var r struct{ Data json.RawMessage }
	err := n.api(ctx, "GET", "/quotas", nil, &r)
	return r.Data, err
}

func (n *NodeSeek) MarkRead(ctx context.Context, id int64, read bool) error {
	return n.api(ctx, "PUT", fmt.Sprintf("/mails/%d/read", id), map[string]bool{"isRead": read}, nil)
}

func (n *NodeSeek) RefreshMailboxes(ctx context.Context) ([]nsMailbox, error) {
	raws, err := n.ListMailboxes(ctx)
	if err != nil {
		return nil, err
	}
	keep := map[string]bool{}
	var out []nsMailbox
	for _, raw := range raws {
		var m nsMailbox
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		key := fmt.Sprintf("nodeseek:%d", m.ID)
		keep[key] = true
		status := "active"
		if m.Status != 1 {
			status = fmt.Sprintf("status%d", m.Status)
		}
		n.store.UpsertMailbox(key, "nodeseek", nsAccount, strconv.FormatInt(m.ID, 10), m.Address, status, m.CreatedAt, raw)
		out = append(out, m)
	}
	n.store.MarkMailboxesGone("nodeseek", nsAccount, keep)
	return out, nil
}

// Poll fetches the newest mails (all owned mailboxes, or one) and stores new ones with full bodies.
func (n *NodeSeek) Poll(ctx context.Context, folders []string, mailboxID int64, limit int, withUnread bool) (int, error) {
	serverCodes := map[int64]string{}
	if withUnread && mailboxID == 0 {
		var u struct{ Data []nsMail }
		if err := n.api(ctx, "GET", "/mails/unread?limit=50", nil, &u); err != nil {
			log.Printf("WARN nodeseek unread: %v", err)
		}
		for _, m := range u.Data {
			if m.VerificationCode != "" {
				serverCodes[m.ID] = m.VerificationCode
			}
		}
	}
	added := 0
	for _, folder := range folders {
		q := fmt.Sprintf("/mails?limit=%d&folder=%s", limit, folder)
		if mailboxID != 0 {
			q += fmt.Sprintf("&mailbox_id=%d", mailboxID)
		}
		var list struct{ Data []nsMail }
		if err := n.api(ctx, "GET", q, nil, &list); err != nil {
			return added, err
		}
		for _, m := range list.Data {
			uid := fmt.Sprintf("nodeseek:%d", m.ID)
			if n.store.KVGet("seen:"+uid) != "" {
				continue
			}
			var d struct{ Data struct{ Mail nsMail } }
			if err := n.api(ctx, "GET", fmt.Sprintf("/mails/%d", m.ID), nil, &d); err != nil {
				log.Printf("WARN nodeseek detail %d: %v", m.ID, err)
				continue // retried next poll
			}
			full := d.Data.Mail
			text := full.BodyText
			if strings.TrimSpace(text) == "" {
				text = StripHTML(full.BodyHTML)
			}
			code := serverCodes[m.ID]
			if code == "" {
				code = full.VerificationCode
			}
			if code == "" {
				code = ExtractCode(full.Subject, text)
			}
			recv, err := time.Parse(time.RFC3339, full.ReceivedAt)
			if err != nil {
				recv = time.Now()
			}
			if len(text) > 20000 {
				text = text[:20000]
			}
			isNew, err := n.store.Save(&Message{UID: uid, Provider: "nodeseek", Account: nsAccount, Mailbox: full.ToAddress,
				RemoteID: strconv.FormatInt(m.ID, 10), From: full.FromAddress, FromName: full.FromName, To: full.ToAddress, Subject: full.Subject,
				Text: text, ReceivedAt: recv.UTC(), Code: code, Links: ExtractLinks(text, full.BodyHTML), Folder: folder})
			if err != nil {
				return added, err
			}
			n.store.KVSet("seen:"+uid, "1")
			if isNew {
				added++
			}
		}
	}
	return added, nil
}

func (n *NodeSeek) Run(ctx context.Context, fast func() bool) {
	if !n.Enabled() {
		log.Print("nodeseek: NODESEEK_API_KEY not set, skipped")
		return
	}
	var lastMb time.Time
	backoff := time.Duration(0)
	for tick := 0; ctx.Err() == nil; tick++ {
		err := func() error {
			if time.Since(lastMb) > time.Duration(n.cfg.NS.MailboxRefreshSecs)*time.Second || n.store.KVGet("nodeseek:dirty") != "" {
				l, err := n.RefreshMailboxes(ctx)
				if err != nil {
					return err
				}
				lastMb = time.Now()
				n.store.KVSet("nodeseek:dirty", "")
				log.Printf("nodeseek: %d mailboxes", len(l))
				for _, mb := range l { // first sight (incl. newly created): backfill recent mail
					k := fmt.Sprintf("nodeseek:backfilled:%d", mb.ID)
					if n.store.KVGet(k) != "" {
						continue
					}
					c, err := n.Poll(ctx, []string{"inbox", "spam"}, mb.ID, 20, false)
					if err != nil {
						return err
					}
					n.store.KVSet(k, "1")
					log.Printf("nodeseek: backfilled %s (+%d)", mb.Address, c)
				}
			}
			slow := tick%8 == 0
			folders, limit := []string{"inbox"}, 20
			if slow {
				folders = []string{"inbox", "spam"}
			}
			if tick == 0 {
				limit = 50
			}
			c, err := n.Poll(ctx, folders, 0, limit, slow)
			if c > 0 {
				log.Printf("nodeseek: +%d mails", c)
			}
			return err
		}()
		wait := time.Duration(n.cfg.NS.PollSeconds) * time.Second
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			backoff = min(300*time.Second, max(10*time.Second, backoff*2))
			wait = backoff
			log.Printf("WARN nodeseek poll failed: %v, retry in %s", err, wait)
			n.store.KVSet("nodeseek:lastError", time.Now().UTC().Format(time.RFC3339)+" "+err.Error())
		} else {
			backoff = 0
			n.store.KVSet("nodeseek:lastOk", time.Now().UTC().Format(time.RFC3339))
			if fast() {
				wait = 4 * time.Second
			}
		}
		kick := n.kick
		if err != nil {
			kick = nil // don't let waiters cut a 429/error backoff short
		}
		select {
		case <-ctx.Done():
			return
		case <-kick:
		case <-time.After(wait):
		}
	}
}
