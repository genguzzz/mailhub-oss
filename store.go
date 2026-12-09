package main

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
	To         string    `json:"to,omitempty"`
	Subject    string    `json:"subject"`
	Code       string    `json:"code,omitempty"`
	Links      []string  `json:"links"`
	Folder     string    `json:"folder"`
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
}

type Filter struct {
	To, From, Q, Provider string
	Since                 time.Time
	HasCode               bool
	Limit                 int
}

func (f Filter) Match(m *Message) bool {
	lc := strings.ToLower
	if f.To != "" && !strings.Contains(lc(m.Mailbox), lc(f.To)) && !strings.Contains(lc(m.To), lc(f.To)) {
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
  from_addr TEXT, from_name TEXT, to_addr TEXT, subject TEXT, text TEXT, received_at INTEGER,
  code TEXT, links TEXT, folder TEXT, inserted_at INTEGER);
CREATE INDEX IF NOT EXISTS idx_msg_mailbox ON messages(mailbox, received_at DESC);
CREATE INDEX IF NOT EXISTS idx_msg_recv ON messages(received_at DESC);
CREATE TABLE IF NOT EXISTS mailboxes (
  key TEXT PRIMARY KEY, provider TEXT, account TEXT, remote_id TEXT, address TEXT,
  status TEXT, created_at TEXT, raw TEXT, seen_at INTEGER);
CREATE TABLE IF NOT EXISTS kv (k TEXT PRIMARY KEY, v TEXT);`)
	if err != nil {
		db.Close()
		return nil, err
	}
	if err := ensureColumn(db, "messages", "to_addr", "TEXT"); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_msg_to ON messages(to_addr, received_at DESC)`); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db, subs: map[chan *Message]struct{}{}}, nil
}

func ensureColumn(db *sql.DB, table, col, typ string) error {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return err
	}
	found := false
	for rows.Next() {
		var cid, notnull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		if name == col {
			found = true
		}
	}
	err = rows.Err()
	rows.Close() // close before Exec: sqlite pool has MaxOpenConns=1
	if err != nil || found {
		return err
	}
	_, err = db.Exec("ALTER TABLE " + table + " ADD COLUMN " + col + " " + typ)
	return err
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Save inserts a message; returns true (and notifies subscribers) if it is new.
func (s *Store) Save(m *Message) (bool, error) {
	m.Mailbox, m.From, m.To = strings.ToLower(m.Mailbox), strings.ToLower(m.From), strings.ToLower(strings.TrimSpace(m.To))
	var links any
	if len(m.Links) > 0 {
		b, _ := json.Marshal(m.Links)
		links = string(b)
	}
	if m.Folder == "" {
		m.Folder = "inbox"
	}
	r, err := s.db.Exec(`INSERT OR IGNORE INTO messages
 (uid,provider,account,mailbox,remote_id,from_addr,from_name,to_addr,subject,text,received_at,code,links,folder,inserted_at)
 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, m.UID, m.Provider, m.Account, m.Mailbox, m.RemoteID, m.From, m.FromName, nullStr(m.To),
		m.Subject, m.Text, m.ReceivedAt.UnixMilli(), nullStr(m.Code), links, m.Folder, time.Now().UnixMilli())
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
	if err := rs.Scan(&m.UID, &m.Provider, &m.Account, &m.Mailbox, &m.RemoteID, &m.From, &m.FromName, &m.To, &m.Subject,
		&text, &recv, &code, &links, &m.Folder); err != nil {
		return nil, err
	}
	m.Text, m.Code, m.ReceivedAt = text.String, code.String, time.UnixMilli(recv).UTC()
	m.Links = []string{}
	if links.Valid {
		_ = json.Unmarshal([]byte(links.String), &m.Links)
	}
	return &m, nil
}

const msgCols = `uid,provider,account,mailbox,COALESCE(remote_id,''),COALESCE(from_addr,''),COALESCE(from_name,''),COALESCE(to_addr,''),COALESCE(subject,''),text,received_at,code,links,COALESCE(folder,'')`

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
		w, a = append(w, "(mailbox LIKE ? OR to_addr LIKE ?)"), append(a, like(f.To), like(f.To))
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

func (s *Store) MarkMailboxesGone(provider, account string, keep map[string]bool) {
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
	rows, err := s.db.Query(`SELECT m.provider, m.account, m.remote_id, m.address, m.status, COALESCE(m.created_at,''),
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
		if err := rows.Scan(&b.Provider, &b.Account, &b.ID, &b.Address, &b.Status, &b.CreatedAt, &b.Messages, &last); err != nil {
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

func (s *Store) Purge(days int) int64 {
	r, err := s.db.Exec(`DELETE FROM messages WHERE received_at < ?`, time.Now().Add(-time.Duration(days)*24*time.Hour).UnixMilli())
	if err != nil {
		return 0
	}
	n, _ := r.RowsAffected()
	return n
}
