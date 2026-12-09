package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log"
	"net/mail"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/jhillyerd/enmime"
)

type folderStatus struct {
	State string `json:"state"`
	At    string `json:"at"`
	Error string `json:"error,omitempty"`
}

type IMAPWatcher struct {
	eg     *Egress
	store  *Store
	mu     sync.Mutex
	status map[string]folderStatus
}

func NewIMAPWatcher(eg *Egress, st *Store) *IMAPWatcher {
	return &IMAPWatcher{eg: eg, store: st, status: map[string]folderStatus{}}
}

func (w *IMAPWatcher) setStatus(key, state, errMsg string) {
	w.mu.Lock()
	w.status[key] = folderStatus{state, time.Now().UTC().Format(time.RFC3339), errMsg}
	w.mu.Unlock()
}

func (w *IMAPWatcher) Status() map[string]folderStatus {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make(map[string]folderStatus, len(w.status))
	for k, v := range w.status {
		out[k] = v
	}
	return out
}

func (w *IMAPWatcher) connect(ctx context.Context, acc IMAPAccount, exists chan struct{}) (*imapclient.Client, error) {
	conn, err := w.eg.Dial(ctx, fmt.Sprintf("%s:%d", acc.Host, acc.Port))
	if err != nil {
		return nil, fmt.Errorf("proxy dial: %w", err)
	}
	tc := tls.Client(conn, &tls.Config{ServerName: acc.Host})
	tc.SetDeadline(time.Now().Add(20 * time.Second))
	if err := tc.HandshakeContext(ctx); err != nil {
		conn.Close()
		return nil, fmt.Errorf("tls: %w", err)
	}
	tc.SetDeadline(time.Time{})
	c := imapclient.New(tc, &imapclient.Options{UnilateralDataHandler: &imapclient.UnilateralDataHandler{
		Mailbox: func(d *imapclient.UnilateralDataMailbox) {
			if d.NumMessages != nil {
				select {
				case exists <- struct{}{}:
				default:
				}
			}
		},
	}})
	if err := c.Login(acc.User, acc.Pass).Wait(); err != nil {
		c.Close()
		return nil, &authError{err}
	}
	return c, nil
}

type authError struct{ error }

func resolveFolder(c *imapclient.Client, folder string) (string, error) {
	if !strings.HasPrefix(folder, `\`) {
		return folder, nil
	}
	list, err := c.List("", "*", &imap.ListOptions{ReturnSpecialUse: true}).Collect()
	if err != nil {
		return "", err
	}
	for _, l := range list {
		for _, a := range l.Attrs {
			if strings.EqualFold(string(a), folder) {
				return l.Mailbox, nil
			}
		}
	}
	return "", nil
}

// ingest fetches UIDs > last and stores them; returns the new highest UID.
func (w *IMAPWatcher) ingest(c *imapclient.Client, acc IMAPAccount, path string, last imap.UID) (imap.UID, int, error) {
	var set imap.UIDSet
	set.AddRange(last+1, 0) // last+1:*
	sec := &imap.FetchItemBodySection{Peek: true}
	cmd := c.Fetch(set, &imap.FetchOptions{UID: true, InternalDate: true, BodySection: []*imap.FetchItemBodySection{sec}})
	added, max := 0, last
	for {
		msg := cmd.Next()
		if msg == nil {
			break
		}
		buf, err := msg.Collect()
		if err != nil {
			cmd.Close()
			return max, added, err
		}
		if buf.UID <= last { // "N:*" returns the last message even if its UID < N
			continue
		}
		if buf.UID > max {
			max = buf.UID
		}
		var raw []byte
		for _, b := range buf.BodySection {
			raw = b.Bytes
		}
		env, err := enmime.ReadEnvelope(bytes.NewReader(raw))
		if err != nil {
			log.Printf("WARN imap %s/%s uid %d parse: %v", acc.Name, path, buf.UID, err)
			continue
		}
		text := env.Text
		if strings.TrimSpace(text) == "" {
			text = StripHTML(env.HTML)
		}
		if len(text) > 20000 {
			text = text[:20000]
		}
		subject := env.GetHeader("Subject")
		var fromAddr, fromName string
		if l, _ := env.AddressList("From"); len(l) > 0 {
			fromAddr, fromName = l[0].Address, l[0].Name
		}
		toAddr := extractRecipients(env, acc.User)
		recv := buf.InternalDate
		if d, err := env.Date(); err == nil {
			recv = d
		}
		mid := strings.Trim(env.GetHeader("Message-Id"), "<> ")
		uid := fmt.Sprintf("imap:%s:%s:%d:<%s>", acc.Name, path, buf.UID, mid)
		isNew, err := w.store.Save(&Message{UID: uid, Provider: "imap", Account: acc.Name, Mailbox: acc.User,
			RemoteID: strconv.FormatUint(uint64(buf.UID), 10), From: fromAddr, FromName: fromName, To: toAddr, Subject: subject,
			Text: text, ReceivedAt: recv.UTC(), Code: ExtractCode(subject, text), Links: ExtractLinks(text, env.HTML), Folder: path})
		if err != nil {
			cmd.Close()
			return max, added, err
		}
		if isNew {
			added++
		}
	}
	return max, added, cmd.Close()
}

// recipientHeaders lists forwarding and delivery headers checked in addition to To,
// so forwarded mail (e.g. iCloud/Cloudflare -> Gmail) and aliases match --to queries.
var recipientHeaders = []string{
	"X-Original-To",
	"Original-Recipient",
	"Envelope-To",
	"X-Envelope-To",
	"X-Forwarded-To",
	"Delivered-To",
	"X-Forwarded-For",
}

func normalizeEmail(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || domain == "" || !strings.Contains(domain, ".") {
		return ""
	}
	return s
}

func parseHeaderAddresses(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	// RFC 3464 Original-Recipient: "rfc822;user@example.com"
	if pfx, rest, ok := strings.Cut(raw, ";"); ok && strings.EqualFold(strings.TrimSpace(pfx), "rfc822") {
		raw = strings.TrimSpace(rest)
	}
	if list, err := mail.ParseAddressList(raw); err == nil {
		out := make([]string, 0, len(list))
		for _, a := range list {
			if addr := normalizeEmail(a.Address); addr != "" {
				out = append(out, addr)
			}
		}
		return out
	}
	// Fallback for space-separated headers (e.g. Gmail's X-Forwarded-For) or malformed headers.
	var out []string
	for _, tok := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\r' || r == '\n'
	}) {
		tok = strings.Trim(tok, "<>\"'()")
		if a, err := mail.ParseAddress(tok); err == nil {
			if addr := normalizeEmail(a.Address); addr != "" {
				out = append(out, addr)
			}
		}
	}
	return out
}

func extractRecipients(env *enmime.Envelope, mailbox string) string {
	const maxToAddrs, maxTotalAddrs = 5, 10
	mb := strings.ToLower(strings.TrimSpace(mailbox))
	seen := map[string]bool{}
	var out []string
	add := func(addr string, skipMailbox bool, limit int) {
		addr = normalizeEmail(addr)
		if addr == "" || seen[addr] || len(out) >= limit {
			return
		}
		if skipMailbox && addr == mb {
			return
		}
		seen[addr] = true
		out = append(out, addr)
	}

	if list, err := env.AddressList("To"); err == nil && len(list) > 0 {
		for _, a := range list {
			add(a.Address, false, maxToAddrs)
		}
	} else {
		for _, v := range env.GetHeaderValues("To") {
			for _, addr := range parseHeaderAddresses(v) {
				add(addr, false, maxToAddrs)
			}
		}
	}
	for _, h := range recipientHeaders {
		for _, v := range env.GetHeaderValues(h) {
			for _, addr := range parseHeaderAddresses(v) {
				// Mailbox already stores acc.User; skipping it in envelope headers keeps
				// forwarded messages clean (e.g. "alice@icloud.com" instead of also appending Gmail).
				add(addr, true, maxTotalAddrs)
			}
		}
	}
	if len(out) == 0 {
		return mb
	}
	return strings.Join(out, ", ")
}

type uidState struct {
	V    string `json:"v"`
	Last uint32 `json:"last"`
}

// watchOnce runs one connection lifetime; returns when the connection breaks or ctx ends.
func (w *IMAPWatcher) watchOnce(ctx context.Context, acc IMAPAccount, folder, key string) error {
	exists := make(chan struct{}, 1)
	w.setStatus(key, "connecting", "")
	c, err := w.connect(ctx, acc, exists)
	if err != nil {
		return err
	}
	defer c.Close()
	path, err := resolveFolder(c, folder)
	if err != nil {
		return err
	}
	if path == "" {
		w.setStatus(key, "missing-folder", "")
		return fmt.Errorf("folder %s not found", folder)
	}
	sel, err := c.Select(path, &imap.SelectOptions{ReadOnly: true}).Wait() // EXAMINE: never touches \Seen
	if err != nil {
		return err
	}
	sk := fmt.Sprintf("imap:%s:%s", acc.Name, path)
	var st uidState
	json.Unmarshal([]byte(w.store.KVGet(sk)), &st)
	last := imap.UID(st.Last)
	if st.V != strconv.FormatUint(uint64(sel.UIDValidity), 10) {
		next := uint32(sel.UIDNext)
		if next > acc.Backfill+1 {
			last = imap.UID(next - 1 - acc.Backfill)
		} else {
			last = 0
		}
	}
	sync := func() error {
		nl, n, err := w.ingest(c, acc, path, last)
		if nl > last {
			last = nl
			b, _ := json.Marshal(uidState{strconv.FormatUint(uint64(sel.UIDValidity), 10), uint32(last)})
			w.store.KVSet(sk, string(b))
		}
		if n > 0 {
			log.Printf("imap %s: +%d mails", key, n)
		}
		return err
	}
	if sel.NumMessages > 0 {
		if err := sync(); err != nil {
			return err
		}
	} else {
		b, _ := json.Marshal(uidState{strconv.FormatUint(uint64(sel.UIDValidity), 10), uint32(last)})
		w.store.KVSet(sk, string(b))
	}
	log.Printf("imap %s: watching %s (uidNext=%d)", key, path, sel.UIDNext)
	w.setStatus(key, "idle", "")
	for {
		idle, err := c.Idle()
		if err != nil {
			return err
		}
		timer := time.NewTimer(9 * time.Minute) // re-issue IDLE well before server cutoffs (Gmail ~29 min)
		var gotExists bool
		select {
		case <-ctx.Done():
		case <-exists:
			gotExists = true
		case <-timer.C:
		case <-c.Closed():
		}
		timer.Stop()
		idle.Close()
		if err := idle.Wait(); err != nil {
			return err
		}
		if ctx.Err() != nil {
			c.Logout().Wait()
			return nil
		}
		// sync on EXISTS, and also on every IDLE restart as a safety net
		_ = gotExists
		if err := sync(); err != nil {
			return err
		}
	}
}

func (w *IMAPWatcher) watchFolder(ctx context.Context, acc IMAPAccount, folder string) {
	key := acc.Name + "/" + folder
	backoff := 5 * time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := w.watchOnce(ctx, acc, folder, key)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			msg := err.Error()
			if _, ok := err.(*authError); ok {
				msg += " (auth failed: check app password)"
				backoff = 10 * time.Minute
			}
			w.setStatus(key, "error", msg)
			log.Printf("WARN imap %s: %s", key, msg)
			if strings.HasPrefix(msg, "folder ") {
				return
			}
		}
		if time.Since(start) > 5*time.Minute {
			backoff = 5 * time.Second // healthy connection that dropped: reconnect quickly
		}
		w.setStatus(key, "reconnecting", "")
		if sleepCtx(ctx, backoff) != nil {
			return
		}
		backoff = min(10*time.Minute, backoff*2)
	}
}

func (w *IMAPWatcher) Run(ctx context.Context, accounts []IMAPAccount) {
	if len(accounts) == 0 {
		log.Print("imap: no IMAP_ACCOUNTS configured, skipped")
		return
	}
	var wg sync.WaitGroup
	for _, acc := range accounts {
		w.store.UpsertMailbox("imap:"+acc.Name, "imap", acc.Name, acc.Name, acc.User, "active", "", map[string]any{"host": acc.Host, "folders": acc.Folders})
		for _, f := range acc.Folders {
			wg.Add(1)
			go func(acc IMAPAccount, f string) { defer wg.Done(); w.watchFolder(ctx, acc, f) }(acc, f)
		}
	}
	wg.Wait()
}
