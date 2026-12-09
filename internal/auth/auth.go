// Package auth: local operator accounts (bcrypt), role permissions and an
// append-only audit trail, all in the app's SQLite database.
package auth

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

type Role string

const (
	Admin    Role = "admin"    // everything, incl. devices and users
	Operator Role = "operator" // live + playback + groups/layouts
	Viewer   Role = "viewer"   // live view only
)

func ValidRole(r Role) bool { return r == Admin || r == Operator || r == Viewer }

// Perm names what a role may do; enforcement happens in Go, not the page.
type Perm string

const (
	PermLive     Perm = "live"
	PermPlayback Perm = "playback"
	PermLayouts  Perm = "layouts" // save groups / layouts / camera display names
	PermDevices  Perm = "devices"
	PermUsers    Perm = "users"
	PermDiag     Perm = "diag"
	PermExport   Perm = "export" // save video clips (evidence) from recordings
)

var rolePerms = map[Role][]Perm{
	Admin:    {PermLive, PermPlayback, PermLayouts, PermDevices, PermUsers, PermDiag, PermExport},
	Operator: {PermLive, PermPlayback, PermLayouts, PermDiag, PermExport},
	Viewer:   {PermLive},
}

func (r Role) Can(p Perm) bool {
	for _, x := range rolePerms[r] {
		if x == p {
			return true
		}
	}
	return false
}

func (r Role) Perms() []Perm { return rolePerms[r] }

type User struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Role     Role   `json:"role"`
	Disabled bool   `json:"disabled"`
	Lang     string `json:"lang"`
	Created  string `json:"created"`
}

var (
	ErrBadLogin   = errors.New("bad username or password")
	ErrLocked     = errors.New("too many failed attempts, try again later")
	ErrWeak       = errors.New("password must be at least 8 characters")
	ErrLastAdmin  = errors.New("cannot remove or demote the last active admin")
	ErrBadRole    = errors.New("invalid role")
	ErrBadName    = errors.New("invalid username")
	ErrUserExists = errors.New("username already exists")
)

const (
	maxFailures = 5
	lockFor     = time.Minute
	minPassLen  = 8
)

type Service struct {
	db  *sql.DB
	now func() time.Time

	mu    sync.Mutex
	fails map[string]*failState
}

type failState struct {
	n     int
	until time.Time
}

func New(db *sql.DB) *Service {
	return &Service{db: db, now: time.Now, fails: map[string]*failState{}}
}

var (
	dummyOnce sync.Once
	dummy     []byte
)

func dummyHash() []byte {
	dummyOnce.Do(func() { dummy, _ = bcrypt.GenerateFromPassword([]byte("timing-equaliser"), bcrypt.DefaultCost) })
	return dummy
}

func newID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *Service) HasUsers() (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM users`).Scan(&n)
	return n > 0, err
}

func cleanName(u string) (string, error) {
	u = strings.TrimSpace(u)
	if len(u) < 2 || len(u) > 64 || strings.ContainsAny(u, " \t\r\n") {
		return "", ErrBadName
	}
	return u, nil
}

func (s *Service) Create(username, password string, role Role) (User, error) {
	name, err := cleanName(username)
	if err != nil {
		return User{}, err
	}
	if !ValidRole(role) {
		return User{}, ErrBadRole
	}
	if len([]rune(password)) < minPassLen {
		return User{}, ErrWeak
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return User{}, err
	}
	u := User{ID: newID(), Username: name, Role: role, Lang: "ar", Created: s.now().UTC().Format(time.RFC3339)}
	_, err = s.db.Exec(`INSERT INTO users(id,username,pass_hash,role,lang,created) VALUES(?,?,?,?,?,?)`,
		u.ID, u.Username, string(h), string(u.Role), u.Lang, u.Created)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "unique") {
		return User{}, ErrUserExists
	}
	return u, err
}

// Login verifies credentials with a per-username lockout after repeated
// failures. Disabled accounts fail like a bad password (no user enumeration).
func (s *Service) Login(username, password string) (User, error) {
	key := strings.ToLower(strings.TrimSpace(username))
	s.mu.Lock()
	f := s.fails[key]
	if f != nil && s.now().Before(f.until) {
		s.mu.Unlock()
		return User{}, ErrLocked
	}
	s.mu.Unlock()

	var u User
	var hash string
	err := s.db.QueryRow(`SELECT id,username,pass_hash,role,disabled,lang,created FROM users WHERE username=?`, strings.TrimSpace(username)).
		Scan(&u.ID, &u.Username, &hash, &u.Role, &u.Disabled, &u.Lang, &u.Created)
	ok := err == nil && !u.Disabled && bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return User{}, err
	}
	if !ok {
		if errors.Is(err, sql.ErrNoRows) { // equalise timing with a real check
			_ = bcrypt.CompareHashAndPassword(dummyHash(), []byte(password))
		}
		s.mu.Lock()
		if f == nil {
			f = &failState{}
			s.fails[key] = f
		}
		f.n++
		if f.n >= maxFailures {
			f.n = 0
			f.until = s.now().Add(lockFor)
		}
		s.mu.Unlock()
		_ = s.Audit(strings.TrimSpace(username), "login.failed", "")
		return User{}, ErrBadLogin
	}
	s.mu.Lock()
	delete(s.fails, key)
	s.mu.Unlock()
	_ = s.Audit(u.Username, "login", "")
	return u, nil
}

func (s *Service) Get(id string) (User, error) {
	var u User
	err := s.db.QueryRow(`SELECT id,username,role,disabled,lang,created FROM users WHERE id=?`, id).
		Scan(&u.ID, &u.Username, &u.Role, &u.Disabled, &u.Lang, &u.Created)
	return u, err
}

func (s *Service) List() ([]User, error) {
	rows, err := s.db.Query(`SELECT id,username,role,disabled,lang,created FROM users ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []User{}
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Username, &u.Role, &u.Disabled, &u.Lang, &u.Created); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Service) activeAdminsExcept(id string) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM users WHERE role='admin' AND disabled=0 AND id<>?`, id).Scan(&n)
	return n, err
}

// Update changes role and/or disabled state, never leaving zero active admins.
func (s *Service) Update(id string, role Role, disabled bool) error {
	if !ValidRole(role) {
		return ErrBadRole
	}
	u, err := s.Get(id)
	if err != nil {
		return err
	}
	if u.Role == Admin && !u.Disabled && (role != Admin || disabled) {
		if n, err := s.activeAdminsExcept(id); err != nil {
			return err
		} else if n == 0 {
			return ErrLastAdmin
		}
	}
	_, err = s.db.Exec(`UPDATE users SET role=?, disabled=? WHERE id=?`, string(role), disabled, id)
	return err
}

func (s *Service) SetPassword(id, password string) error {
	if len([]rune(password)) < minPassLen {
		return ErrWeak
	}
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`UPDATE users SET pass_hash=? WHERE id=?`, string(h), id)
	return err
}

func (s *Service) SetLang(id, lang string) error {
	if lang != "ar" && lang != "en" {
		return errors.New("unsupported language")
	}
	_, err := s.db.Exec(`UPDATE users SET lang=? WHERE id=?`, lang, id)
	return err
}

func (s *Service) Delete(id string) error {
	u, err := s.Get(id)
	if err != nil {
		return err
	}
	if u.Role == Admin && !u.Disabled {
		if n, err := s.activeAdminsExcept(id); err != nil {
			return err
		} else if n == 0 {
			return ErrLastAdmin
		}
	}
	_, err = s.db.Exec(`DELETE FROM users WHERE id=?`, id)
	return err
}

// ---- audit ----

type Entry struct {
	TS       string `json:"ts"`
	Username string `json:"username"`
	Action   string `json:"action"`
	Detail   string `json:"detail"`
}

// Audit appends an entry. There is deliberately no API to edit or delete.
func (s *Service) Audit(username, action, detail string) error {
	_, err := s.db.Exec(`INSERT INTO audit(ts,username,action,detail) VALUES(?,?,?,?)`,
		s.now().UTC().Format(time.RFC3339), username, action, detail)
	return err
}

func (s *Service) AuditList(limit int, q string) ([]Entry, error) {
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	like := "%" + strings.ToLower(strings.TrimSpace(q)) + "%"
	rows, err := s.db.Query(`SELECT ts,username,action,detail FROM audit
		WHERE lower(username) LIKE ?1 OR lower(action) LIKE ?1 OR lower(detail) LIKE ?1
		ORDER BY id DESC LIMIT ?2`, like, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Entry{}
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.TS, &e.Username, &e.Action, &e.Detail); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
