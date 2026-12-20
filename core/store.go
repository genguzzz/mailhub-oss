package core

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

type Message struct {
	UID        string    `json:"uid"`
	Provider   string    `json:"provider"`
	Account    string    `json:"account"`
	Mailbox    string    `json:"mailbox"`
	RemoteID   string    `json:"remoteId"`
	From       string    `json:"from"`
	FromName   string    `json:"fromName"`
	Subject    string    `json:"subject"`
	Code       string    `json:"code,omitempty"`
	Links      []string  `json:"links"`
	Folder     string    `json:"folder"`
	Rcpt       string    `json:"rcpt,omitempty"` // IMAP: the alias this mail was delivered to (e.g. user+site@gmail.com)
	ReceivedAt time.Time `json:"receivedAt"`
	Text       string    `json:"text,omitempty"`
}

type Mailbox struct {
	Provider      string     `json:"provider"`
	Account       string     `json:"account"`
	ID            string     `json:"id"`
	Address       string     `json:"address"`
	Status        string     `json:"status"`
	CreatedAt     string     `json:"createdAt,omitempty"`
	Messages      int        `json:"messages"`
	LastMessageAt *time.Time `json:"lastMessageAt"`
	SeenAt        int64      `json:"seenAt,omitempty"` // ms; last time the provider listed this mailbox
}

// Filter selects messages. To, From and Q are case-insensitive substring matches.
type Filter struct {
	To, From, Q, Provider string
	Mailbox               string   // exact address; also matches Rcpt (the IMAP plus-alias)
	FromDomains           []string // nil = no filter; else the sender domain equals or is a subdomain of one (empty matches nothing)
	Since, Before         time.Time
	HasCode               bool
	Limit                 int // <=0 or >500 -> 20
}

// fromDomainOK reports whether addr's domain is one of domains or a subdomain of one.
func fromDomainOK(addr string, domains []string) bool {
	_, d, ok := strings.Cut(strings.ToLower(addr), "@")
	if !ok {
		return false
	}
	for _, x := range domains {
		if x = strings.ToLower(x); d == x || strings.HasSuffix(d, "."+x) {
			return true
		}
	}
	return false
}

func (f Filter) Match(m *Message) bool {
	lc := strings.ToLower
	if f.To != "" && !strings.Contains(m.Mailbox, lc(f.To)) {
		return false
	}
	if f.From != "" && !strings.Contains(m.From, lc(f.From)) && !strings.Contains(lc(m.FromName), lc(f.From)) {
		return false
	}
	if f.Q != "" && !strings.Contains(lc(m.Subject+"\n"+m.Text), lc(f.Q)) {
		return false
	}
	if f.Provider != "" && m.Provider != f.Provider {
		return false
	}
	if f.HasCode && m.Code == "" {
		return false
	}
	if f.Mailbox != "" && m.Mailbox != lc(f.Mailbox) && m.Rcpt != lc(f.Mailbox) {
		return false
	}
	if f.FromDomains != nil && !fromDomainOK(m.From, f.FromDomains) {
		return false
	}
	if !f.Before.IsZero() && !m.ReceivedAt.Before(f.Before) {
		return false
	}
	return m.ReceivedAt.After(f.Since.Add(-time.Second))
}

type Store struct {
	db   *sql.DB
	mu   sync.Mutex
	subs map[chan *Message]struct{}
}

func OpenStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "mailhub.db")+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // sqlite: one writer; keeps memory small too
	_, err = db.Exec(`
CREATE TABLE IF NOT EXISTS messages (
  uid TEXT PRIMARY KEY, provider TEXT, account TEXT, mailbox TEXT, remote_id TEXT,
  from_addr TEXT, from_name TEXT, subject TEXT, text TEXT, received_at INTEGER,
  code TEXT, links TEXT, folder TEXT, inserted_at INTEGER);
CREATE INDEX IF NOT EXISTS idx_msg_mailbox ON messages(mailbox, received_at DESC);
CREATE INDEX IF NOT EXISTS idx_msg_recv ON messages(received_at DESC);
CREATE TABLE IF NOT EXISTS mailboxes (
  key TEXT PRIMARY KEY, provider TEXT, account TEXT, remote_id TEXT, address TEXT,
  status TEXT, created_at TEXT, raw TEXT, seen_at INTEGER);
CREATE TABLE IF NOT EXISTS kv (k TEXT PRIMARY KEY, v TEXT);`)
	if err != nil {
		return nil, err
	}
	// v2: recipient alias for IMAP mail (ignored error = column already exists)
	db.Exec(`ALTER TABLE messages ADD COLUMN rcpt TEXT`)
	db.Exec(`CREATE INDEX IF NOT EXISTS idx_msg_rcpt ON messages(rcpt, received_at DESC)`)
	return &Store{db: db, subs: map[chan *Message]struct{}{}}, nil
}

// DB exposes the underlying database so host applications can keep their own tables in the same file.
func (s *Store) DB() *sql.DB { return s.db }

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Save inserts a message; returns true (and notifies subscribers) if it is new.
func (s *Store) Save(m *Message) (bool, error) {
	m.Mailbox, m.From, m.Rcpt = strings.ToLower(m.Mailbox), strings.ToLower(m.From), strings.ToLower(m.Rcpt)
	var links any
	if len(m.Links) > 0 {
		b, _ := json.Marshal(m.Links)
		links = string(b)
	}
	if m.Folder == "" {
		m.Folder = "inbox"
	}
	r, err := s.db.Exec(`INSERT OR IGNORE INTO messages
 (uid,provider,account,mailbox,remote_id,from_addr,from_name,subject,text,received_at,code,links,folder,inserted_at,rcpt)
 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, m.UID, m.Provider, m.Account, m.Mailbox, m.RemoteID, m.From, m.FromName,
		m.Subject, m.Text, m.ReceivedAt.UnixMilli(), nullStr(m.Code), links, m.Folder, time.Now().UnixMilli(), nullStr(m.Rcpt))
	if err != nil {
		return false, err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return false, nil
	}
	s.mu.Lock()
	for ch := range s.subs {
		select {
		case ch <- m:
		default:
		}
	}
	s.mu.Unlock()
	return true, nil
}

func (s *Store) Subscribe() (chan *Message, func()) {
	ch := make(chan *Message, 64)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	s.mu.Unlock()
	return ch, func() { s.mu.Lock(); delete(s.subs, ch); s.mu.Unlock() }
}

func scanMsg(rs interface{ Scan(...any) error }) (*Message, error) {
	var m Message
	var code, links, text sql.NullString
	var recv int64
	if err := rs.Scan(&m.UID, &m.Provider, &m.Account, &m.Mailbox, &m.RemoteID, &m.From, &m.FromName, &m.Subject,
		&text, &recv, &code, &links, &m.Folder, &m.Rcpt); err != nil {
		return nil, err
	}
	m.Text, m.Code, m.ReceivedAt = text.String, code.String, time.UnixMilli(recv).UTC()
	m.Links = []string{}
	if links.Valid {
		_ = json.Unmarshal([]byte(links.String), &m.Links)
	}
	return &m, nil
}

const msgCols = `uid,provider,account,mailbox,COALESCE(remote_id,''),COALESCE(from_addr,''),COALESCE(from_name,''),COALESCE(subject,''),text,received_at,code,links,COALESCE(folder,''),COALESCE(rcpt,'')`

func (s *Store) Get(uid string) (*Message, error) {
	m, err := scanMsg(s.db.QueryRow(`SELECT `+msgCols+` FROM messages WHERE uid=?`, uid))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return m, err
}

func (s *Store) Query(f Filter) ([]*Message, error) {
	var w []string
	var a []any
	like := func(v string) string { return "%" + strings.ToLower(v) + "%" }
	if f.To != "" {
		w, a = append(w, "mailbox LIKE ?"), append(a, like(f.To))
	}
	if f.From != "" {
		w, a = append(w, "(from_addr LIKE ? OR lower(from_name) LIKE ?)"), append(a, like(f.From), like(f.From))
	}
	if f.Q != "" {
		w, a = append(w, "(subject LIKE ? OR text LIKE ?)"), append(a, "%"+f.Q+"%", "%"+f.Q+"%")
	}
	if !f.Since.IsZero() {
		w, a = append(w, "received_at >= ?"), append(a, f.Since.UnixMilli())
	}
	if f.HasCode {
		w = append(w, "code IS NOT NULL")
	}
	if f.Provider != "" {
		w, a = append(w, "provider = ?"), append(a, f.Provider)
	}
	if f.Mailbox != "" {
		mb := strings.ToLower(f.Mailbox)
		w, a = append(w, "(mailbox = ? OR rcpt = ?)"), append(a, mb, mb)
	}
	if !f.Before.IsZero() {
		w, a = append(w, "received_at < ?"), append(a, f.Before.UnixMilli())
	}
	if f.FromDomains != nil {
		var or []string
		esc := strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`)
		for _, d := range f.FromDomains {
			d = esc.Replace(strings.ToLower(d))
			or, a = append(or, `(from_addr LIKE ? ESCAPE '\' OR from_addr LIKE ? ESCAPE '\')`), append(a, "%@"+d, "%."+d)
		}
		if len(or) == 0 {
			or = []string{"0"}
		}
		w = append(w, "("+strings.Join(or, " OR ")+")")
	}
	q := `SELECT ` + msgCols + ` FROM messages`
	if len(w) > 0 {
		q += " WHERE " + strings.Join(w, " AND ")
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 20
	}
	rows, err := s.db.Query(q+" ORDER BY received_at DESC LIMIT ?", append(a, f.Limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Message{}
	for rows.Next() {
		m, err := scanMsg(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) UpsertMailbox(key, provider, account, remoteID, address, status, createdAt string, raw any) error {
	b, _ := json.Marshal(raw)
	_, err := s.db.Exec(`INSERT INTO mailboxes (key,provider,account,remote_id,address,status,created_at,raw,seen_at) VALUES (?,?,?,?,?,?,?,?,?)
 ON CONFLICT(key) DO UPDATE SET status=excluded.status, raw=excluded.raw, seen_at=excluded.seen_at, address=excluded.address`,
		key, provider, account, remoteID, strings.ToLower(address), status, nullStr(createdAt), string(b), time.Now().UnixMilli())
	return err
}

func (s *Store) markMailboxesGone(provider, account string, keep map[string]bool) {
	rows, err := s.db.Query(`SELECT key FROM mailboxes WHERE provider=? AND account=? AND status != 'gone'`, provider, account)
	if err != nil {
		return
	}
	var gone []string
	for rows.Next() {
		var k string
		if rows.Scan(&k) == nil && !keep[k] {
			gone = append(gone, k)
		}
	}
	rows.Close()
	for _, k := range gone {
		s.db.Exec(`UPDATE mailboxes SET status='gone' WHERE key=?`, k)
	}
}

func (s *Store) Mailboxes() ([]Mailbox, error) {
	rows, err := s.db.Query(`SELECT m.provider, m.account, m.remote_id, m.address, m.status, COALESCE(m.created_at,''), COALESCE(m.seen_at,0),
  (SELECT COUNT(*) FROM messages x WHERE x.mailbox=m.address), (SELECT MAX(received_at) FROM messages x WHERE x.mailbox=m.address)
  FROM mailboxes m ORDER BY m.provider, m.created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Mailbox{}
	for rows.Next() {
		var b Mailbox
		var last sql.NullInt64
		if err := rows.Scan(&b.Provider, &b.Account, &b.ID, &b.Address, &b.Status, &b.CreatedAt, &b.SeenAt, &b.Messages, &last); err != nil {
			return nil, err
		}
		if last.Valid {
			t := time.UnixMilli(last.Int64).UTC()
			b.LastMessageAt = &t
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func (s *Store) KVGet(k string) string {
	var v sql.NullString
	s.db.QueryRow(`SELECT v FROM kv WHERE k=?`, k).Scan(&v)
	return v.String
}

func (s *Store) KVSet(k, v string) {
	s.db.Exec(`INSERT INTO kv (k,v) VALUES (?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
}

func (s *Store) KVDelete(k string) {
	s.db.Exec(`DELETE FROM kv WHERE k=?`, k)
}

// AddrStat summarizes the mail stored for one address.
type AddrStat struct {
	Messages    int
	LastAt      *time.Time
	LastSubject string
	LastFrom    string
}

// addrCols are the message columns that identify an address: the mailbox, and the IMAP plus-alias.
var addrCols = []string{"mailbox", "rcpt"}

// AddressStats returns message count and newest mail per address, keyed both by Mailbox and by Rcpt
// (a base mailbox counts all its mail, including mail sent to its aliases).
func (s *Store) AddressStats() (map[string]AddrStat, error) {
	out := map[string]AddrStat{}
	for _, col := range addrCols {
		rows, err := s.db.Query(`SELECT a, n, last, subj, frm FROM (
  SELECT ` + col + ` AS a, COUNT(*) OVER w AS n, MAX(received_at) OVER w AS last, COALESCE(subject,'') AS subj,
    COALESCE(from_addr,'') AS frm, ROW_NUMBER() OVER (PARTITION BY ` + col + ` ORDER BY received_at DESC) AS rn
  FROM messages WHERE ` + col + ` IS NOT NULL AND ` + col + ` != '' WINDOW w AS (PARTITION BY ` + col + `)) WHERE rn = 1`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var a string
			var st AddrStat
			var last int64
			if err := rows.Scan(&a, &st.Messages, &last, &st.LastSubject, &st.LastFrom); err != nil {
				rows.Close()
				return nil, err
			}
			t := time.UnixMilli(last).UTC()
			st.LastAt = &t
			if _, dup := out[a]; !dup {
				out[a] = st
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// CountAfter counts, per address (Mailbox or Rcpt), the messages received after after[addr] (epoch ms).
// Addresses missing from after count all their messages; addresses with no such messages are absent.
func (s *Store) CountAfter(after map[string]int64) (map[string]int, error) {
	lc := make(map[string]int64, len(after))
	for k, v := range after {
		lc[strings.ToLower(k)] = v
	}
	b, _ := json.Marshal(lc)
	out := map[string]int{}
	for _, col := range addrCols {
		rows, err := s.db.Query(`WITH a(addr, t) AS (SELECT key, value FROM json_each(?))
SELECT m.`+col+`, COUNT(*) FROM messages m LEFT JOIN a ON a.addr = m.`+col+`
WHERE m.`+col+` IS NOT NULL AND m.`+col+` != '' AND (a.t IS NULL OR m.received_at > a.t) GROUP BY m.`+col, string(b))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var a string
			var n int
			if err := rows.Scan(&a, &n); err != nil {
				rows.Close()
				return nil, err
			}
			if _, dup := out[a]; !dup {
				out[a] = n
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) Purge(days int) int64 {
	r, err := s.db.Exec(`DELETE FROM messages WHERE received_at < ?`, time.Now().Add(-time.Duration(days)*24*time.Hour).UnixMilli())
	if err != nil {
		return 0
	}
	n, _ := r.RowsAffected()
	return n
}
