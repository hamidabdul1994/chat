package main

// Persistent storage (SQLite, pure Go — no CGO, works in the alpine image).
//
//	users          accounts; status = pending | approved | rejected | disabled
//	sessions       login sessions (only the SHA-256 of the cookie token is stored)
//	user_events    audit log: signup, login, logout, connect, approvals, group joins…
//	groups         chat groups
//	group_members  who is in which group
//	group_messages persisted group chat
//	direct_messages DMs; body is compressed (see compress.go)
//
// DB location: database.path / GOCHAT_DB (default ./data/gochat.db).
// The schema is managed by goose migrations in ./migrations (see migrate.go).

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	logger "github.com/hamidabdul1994/go-logger"
	"golang.org/x/crypto/bcrypt"
	_ "modernc.org/sqlite"
)

const (
	StatusPending  = "pending"
	StatusApproved = "approved"
	StatusRejected = "rejected"
	StatusDisabled = "disabled"

	sessionTTL = 30 * 24 * time.Hour
)

var (
	ErrUserExists   = errors.New("username already taken")
	ErrBadLogin     = errors.New("invalid username or password")
	ErrNotFound     = errors.New("not found")
	ErrNotMember    = errors.New("not a member of this group")
	ErrGroupExists  = errors.New("group name already taken")
	ErrUserInactive = errors.New("account is not active")
)

type Store struct{ db *sql.DB }

var dummyHash = sync.OnceValue(func() []byte {
	h, _ := bcrypt.GenerateFromPassword([]byte("not-a-real-password"), bcrypt.DefaultCost)
	return h
})

type User struct {
	ID         int64      `json:"id"`
	Username   string     `json:"username"`
	Status     string     `json:"status"`
	IsAdmin    bool       `json:"isAdmin"`
	CreatedAt  time.Time  `json:"createdAt"`
	ApprovedAt *time.Time `json:"approvedAt,omitempty"`
	ApprovedBy string     `json:"approvedBy,omitempty"`
	LastSeen   *time.Time `json:"lastSeen,omitempty"`
}

type UserEvent struct {
	ID        int64     `json:"id"`
	Username  string    `json:"username"`
	Event     string    `json:"event"`
	Detail    string    `json:"detail,omitempty"`
	IP        string    `json:"ip,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

type Group struct {
	ID        int64     `json:"id"`
	Name      string    `json:"name"`
	CreatedBy string    `json:"createdBy"`
	CreatedAt time.Time `json:"createdAt"`
	Members   int       `json:"members"`
	IsMember  bool      `json:"isMember"`
}

func openStore(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// SQLite allows one writer; a small pool avoids "database is locked" churn.
	db.SetMaxOpenConns(4)
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: db}, nil
}

func now() int64 { return time.Now().Unix() }

func unixPtr(v sql.NullInt64) *time.Time {
	if !v.Valid {
		return nil
	}
	t := time.Unix(v.Int64, 0)
	return &t
}

func hashToken(tok string) string {
	h := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(h[:])
}

// ─── Users ────────────────────────────────────────────────────────────────────

func validUsername(name string) error {
	if len(name) < 3 || len(name) > 32 {
		return errors.New("username must be 3–32 characters")
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.') {
			return errors.New("username may contain only letters, digits, _ - .")
		}
	}
	return nil
}

func validPassword(pw string) error {
	if len(pw) < 8 {
		return errors.New("password must be at least 8 characters")
	}
	if len(pw) > 72 { // bcrypt limit
		return errors.New("password must be at most 72 bytes")
	}
	return nil
}

// CreateUser inserts a new account. Normal signups start as pending.
func (s *Store) CreateUser(username, password, status string, isAdmin bool) (*User, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}
	res, err := s.db.Exec(`INSERT INTO users(username,password_hash,status,is_admin,created_at) VALUES(?,?,?,?,?)`,
		username, string(hash), status, isAdmin, now())
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrUserExists
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	return s.UserByID(id)
}

const userCols = `u.id,u.username,u.status,u.is_admin,u.created_at,u.approved_at,COALESCE(a.username,''),u.last_seen`

func scanUser(sc interface{ Scan(...any) error }) (*User, error) {
	var u User
	var created int64
	var approved, seen sql.NullInt64
	if err := sc.Scan(&u.ID, &u.Username, &u.Status, &u.IsAdmin, &created, &approved, &u.ApprovedBy, &seen); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	u.CreatedAt = time.Unix(created, 0)
	u.ApprovedAt = unixPtr(approved)
	u.LastSeen = unixPtr(seen)
	return &u, nil
}

func (s *Store) UserByID(id int64) (*User, error) {
	return scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users u LEFT JOIN users a ON a.id=u.approved_by WHERE u.id=?`, id))
}

func (s *Store) UserByName(name string) (*User, error) {
	return scanUser(s.db.QueryRow(`SELECT `+userCols+` FROM users u LEFT JOIN users a ON a.id=u.approved_by WHERE u.username=?`, name))
}

// ListUsers returns all users, or only those with the given status.
func (s *Store) ListUsers(status string) ([]User, error) {
	q := `SELECT ` + userCols + ` FROM users u LEFT JOIN users a ON a.id=u.approved_by`
	args := []any{}
	if status != "" {
		q += ` WHERE u.status=?`
		args = append(args, status)
	}
	q += ` ORDER BY u.status='pending' DESC, u.username`
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []User{}
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

func (s *Store) CountAdmins() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE is_admin=1`).Scan(&n)
	return n, err
}

// Authenticate checks the password. It returns the user even when the account
// is not approved so the caller can tell the user *why* login was refused.
func (s *Store) Authenticate(username, password string) (*User, error) {
	var id int64
	var hash string
	err := s.db.QueryRow(`SELECT id,password_hash FROM users WHERE username=?`, username).Scan(&id, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		// Burn comparable time so usernames can't be probed by timing.
		bcrypt.CompareHashAndPassword(dummyHash(), []byte(password))
		return nil, ErrBadLogin
	}
	if err != nil {
		return nil, err
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		return nil, ErrBadLogin
	}
	return s.UserByID(id)
}

// SetUserStatus is used by admins to approve / reject / disable accounts.
// Any status other than approved revokes the user's sessions.
func (s *Store) SetUserStatus(userID int64, status string, adminID int64) error {
	var res sql.Result
	var err error
	if status == StatusApproved {
		res, err = s.db.Exec(`UPDATE users SET status=?, approved_at=?, approved_by=? WHERE id=?`, status, now(), adminID, userID)
	} else {
		res, err = s.db.Exec(`UPDATE users SET status=? WHERE id=?`, status, userID)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if status != StatusApproved {
		_, err = s.db.Exec(`DELETE FROM sessions WHERE user_id=?`, userID)
	}
	return err
}

func (s *Store) SetPassword(userID int64, password string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE users SET password_hash=? WHERE id=?`, string(hash), userID)
	return err
}

func (s *Store) TouchLastSeen(userID int64) {
	s.db.Exec(`UPDATE users SET last_seen=? WHERE id=?`, now(), userID)
}

// ─── Sessions ─────────────────────────────────────────────────────────────────

func (s *Store) CreateSession(userID int64, ip string) (string, error) {
	tok := generateToken() + generateToken()
	t := now()
	_, err := s.db.Exec(`INSERT INTO sessions(token_hash,user_id,created_at,expires_at,ip) VALUES(?,?,?,?,?)`,
		hashToken(tok), userID, t, t+int64(sessionTTL/time.Second), ip)
	return tok, err
}

// SessionUser returns the approved user owning tok, or an error.
func (s *Store) SessionUser(tok string) (*User, error) {
	if tok == "" {
		return nil, ErrNotFound
	}
	var uid int64
	err := s.db.QueryRow(`SELECT user_id FROM sessions WHERE token_hash=? AND expires_at>?`, hashToken(tok), now()).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	u, err := s.UserByID(uid)
	if err != nil {
		return nil, err
	}
	if u.Status != StatusApproved {
		return nil, ErrUserInactive
	}
	return u, nil
}

func (s *Store) DeleteSession(tok string) {
	s.db.Exec(`DELETE FROM sessions WHERE token_hash=?`, hashToken(tok))
}

func (s *Store) PurgeExpiredSessions() {
	s.db.Exec(`DELETE FROM sessions WHERE expires_at<=?`, now())
}

// ─── Event log ────────────────────────────────────────────────────────────────

// LogEvent records an entry in the audit log. userID may be 0 (unknown user,
// e.g. a failed login for a non-existent name).
func (s *Store) LogEvent(userID int64, username, event, detail, ip string) {
	var uid any
	if userID > 0 {
		uid = userID
	}
	if _, err := s.db.Exec(`INSERT INTO user_events(user_id,username,event,detail,ip,created_at) VALUES(?,?,?,?,?,?)`,
		uid, username, event, detail, ip, now()); err != nil {
		logger.Error("log event failed", "event", event, "user", username, "err", err)
	}
}

// Events returns the newest events first. username/event filter when non-empty.
func (s *Store) Events(username, event string, limit int) ([]UserEvent, error) {
	q := `SELECT id,username,event,COALESCE(detail,''),COALESCE(ip,''),created_at FROM user_events WHERE 1=1`
	args := []any{}
	if username != "" {
		q += ` AND username=? COLLATE NOCASE`
		args = append(args, username)
	}
	if event != "" {
		q += ` AND event=?`
		args = append(args, event)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UserEvent{}
	for rows.Next() {
		var e UserEvent
		var t int64
		if err := rows.Scan(&e.ID, &e.Username, &e.Event, &e.Detail, &e.IP, &t); err != nil {
			return nil, err
		}
		e.CreatedAt = time.Unix(t, 0)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ─── Groups ───────────────────────────────────────────────────────────────────

func (s *Store) CreateGroup(name string, ownerID int64) (*Group, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	t := now()
	res, err := tx.Exec(`INSERT INTO chat_groups(name,created_by,created_at) VALUES(?,?,?)`, name, ownerID, t)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrGroupExists
		}
		return nil, err
	}
	gid, _ := res.LastInsertId()
	if _, err := tx.Exec(`INSERT INTO group_members(group_id,user_id,role,joined_at) VALUES(?,?,'owner',?)`, gid, ownerID, t); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GroupByID(gid, ownerID)
}

const groupCols = `g.id,g.name,u.username,g.created_at,
	(SELECT COUNT(*) FROM group_members m WHERE m.group_id=g.id),
	EXISTS(SELECT 1 FROM group_members m WHERE m.group_id=g.id AND m.user_id=?)`

func scanGroup(sc interface{ Scan(...any) error }) (*Group, error) {
	var g Group
	var t int64
	if err := sc.Scan(&g.ID, &g.Name, &g.CreatedBy, &t, &g.Members, &g.IsMember); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	g.CreatedAt = time.Unix(t, 0)
	return &g, nil
}

func (s *Store) GroupByID(id, viewerID int64) (*Group, error) {
	return scanGroup(s.db.QueryRow(`SELECT `+groupCols+` FROM chat_groups g JOIN users u ON u.id=g.created_by WHERE g.id=?`, viewerID, id))
}

// ListGroups returns every group, flagged with whether viewerID is a member.
func (s *Store) ListGroups(viewerID int64) ([]Group, error) {
	rows, err := s.db.Query(`SELECT `+groupCols+` FROM chat_groups g JOIN users u ON u.id=g.created_by ORDER BY g.name`, viewerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Group{}
	for rows.Next() {
		g, err := scanGroup(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *g)
	}
	return out, rows.Err()
}

func (s *Store) JoinGroup(groupID, userID int64) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO group_members(group_id,user_id,joined_at) VALUES(?,?,?)`, groupID, userID, now())
	return err
}

func (s *Store) LeaveGroup(groupID, userID int64) error {
	_, err := s.db.Exec(`DELETE FROM group_members WHERE group_id=? AND user_id=?`, groupID, userID)
	return err
}

func (s *Store) DeleteGroup(groupID int64) error {
	_, err := s.db.Exec(`DELETE FROM chat_groups WHERE id=?`, groupID)
	return err
}

func (s *Store) IsMember(groupID, userID int64) bool {
	var ok bool
	s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM group_members WHERE group_id=? AND user_id=?)`, groupID, userID).Scan(&ok)
	return ok
}

// GroupMemberNames lists usernames in a group (used to route live messages).
func (s *Store) GroupMemberNames(groupID int64) (map[string]bool, error) {
	rows, err := s.db.Query(`SELECT u.username FROM group_members m JOIN users u ON u.id=m.user_id WHERE m.group_id=?`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out[strings.ToLower(n)] = true
	}
	return out, rows.Err()
}

// ─── Messages (group + DM) ────────────────────────────────────────────────────

func (s *Store) SaveGroupMessage(groupID, senderID int64, m Message) error {
	_, err := s.db.Exec(`INSERT INTO group_messages(msg_id,group_id,sender_id,type,body,file_name,file_size,file_token,created_at)
		VALUES(?,?,?,?,?,?,?,?,?)`,
		m.MsgID, groupID, senderID, m.Type, []byte(m.Content), m.FileName, m.FileSize, m.FileToken, m.Timestamp.Unix())
	return err
}

// SaveDM stores a direct message. The body is compressed before it hits disk.
func (s *Store) SaveDM(senderID, recipientID int64, m Message) error {
	lo, hi := senderID, recipientID
	if lo > hi {
		lo, hi = hi, lo
	}
	_, err := s.db.Exec(`INSERT INTO direct_messages(msg_id,user_lo,user_hi,sender_id,type,body,file_name,file_size,file_token,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?)`,
		m.MsgID, lo, hi, senderID, m.Type, compressText(m.Content), m.FileName, m.FileSize, m.FileToken, m.Timestamp.Unix())
	return err
}

// History pages backwards: pass beforeID=0 for the newest messages, then the
// smallest id you received to fetch older ones. Results are oldest-first.
func (s *Store) GroupHistory(groupID int64, beforeID int64, limit int) ([]Message, error) {
	return s.history(`SELECT gm.id,gm.msg_id,u.username,gm.type,gm.body,COALESCE(gm.file_name,''),COALESCE(gm.file_size,0),COALESCE(gm.file_token,''),gm.created_at
		FROM group_messages gm JOIN users u ON u.id=gm.sender_id
		WHERE gm.group_id=? AND (?=0 OR gm.id<?) ORDER BY gm.id DESC LIMIT ?`, false,
		func(m *Message) { m.GroupID = groupID }, groupID, beforeID, beforeID, limit)
}

func (s *Store) DMHistory(a, b *User, beforeID int64, limit int) ([]Message, error) {
	lo, hi := a.ID, b.ID
	if lo > hi {
		lo, hi = hi, lo
	}
	return s.history(`SELECT dm.id,dm.msg_id,u.username,dm.type,dm.body,COALESCE(dm.file_name,''),COALESCE(dm.file_size,0),COALESCE(dm.file_token,''),dm.created_at
		FROM direct_messages dm JOIN users u ON u.id=dm.sender_id
		WHERE dm.user_lo=? AND dm.user_hi=? AND (?=0 OR dm.id<?) ORDER BY dm.id DESC LIMIT ?`, true,
		func(m *Message) {
			if strings.EqualFold(m.Username, a.Username) {
				m.To = b.Username
			} else {
				m.To = a.Username
			}
		}, lo, hi, beforeID, beforeID, limit)
}

func (s *Store) history(q string, compressed bool, fix func(*Message), args ...any) ([]Message, error) {
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		var m Message
		var body []byte
		var t int64
		if err := rows.Scan(&m.DBID, &m.MsgID, &m.Username, &m.Type, &body, &m.FileName, &m.FileSize, &m.FileToken, &t); err != nil {
			return nil, err
		}
		if compressed {
			if m.Content, err = decompressText(body); err != nil {
				m.Content = "[unreadable message]"
			}
		} else {
			m.Content = string(body)
		}
		m.Timestamp = time.Unix(t, 0)
		fix(&m)
		out = append(out, m)
	}
	// reverse to oldest-first
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}

// DMPartners lists usernames the user has DM'd with, most recent first.
func (s *Store) DMPartners(userID int64) ([]string, error) {
	rows, err := s.db.Query(`
		SELECT u.username FROM (
			SELECT CASE WHEN user_lo=? THEN user_hi ELSE user_lo END AS other, MAX(id) AS last
			FROM direct_messages WHERE user_lo=? OR user_hi=? GROUP BY other
		) p JOIN users u ON u.id=p.other ORDER BY p.last DESC`, userID, userID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// DMStats reports raw vs stored size of DM bodies (shown in the admin panel).
func (s *Store) DMStats() (count, stored int64, err error) {
	err = s.db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(LENGTH(body)),0) FROM direct_messages`).Scan(&count, &stored)
	return
}
