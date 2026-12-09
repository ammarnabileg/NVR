// Package backup moves the whole configuration to another PC: devices,
// cameras, groups, layouts, users, settings, audit, health reports, events,
// recording-schedule backups, and the device passwords.
//
// Device passwords live in Windows Credential Manager, which is tied to the
// Windows user and cannot be copied. They are exported into the backup and
// the whole file is encrypted with a passphrase the operator chooses
// (scrypt + AES-256-GCM). Without the passphrase the file is useless; a lost
// passphrase cannot be recovered.
//
// Restore is staged: the database is validated and written next to the live
// one, and swapped in at the next start (an open SQLite file cannot be
// replaced safely while the app uses it). The previous database is kept.
package backup

import (
	"archive/zip"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/crypto/scrypt"

	"github.com/ammarnabileg/nvr/internal/credentials"
	"github.com/ammarnabileg/nvr/internal/store"
)

const (
	magic        = "NVRBK1\n"
	MinPassLen   = 10
	pendingName  = "restore.pending.db"
	scryptN      = 1 << 15
	maxPlainSize = 2 << 30
)

var (
	ErrPassphrase = errors.New("wrong passphrase or damaged backup file")
	ErrNotBackup  = errors.New("not an NVR Viewer backup file")
	ErrWeakPass   = fmt.Errorf("passphrase must be at least %d characters", MinPassLen)
	ErrNewer      = errors.New("backup was made by a newer version of the app; update this PC first")
)

type secret struct{ Ref, User, Secret string }

// Manifest describes a backup; it is shown before a restore is confirmed.
type Manifest struct {
	App       string         `json:"app"`
	Created   time.Time      `json:"created"`
	Host      string         `json:"host"`
	Schema    int            `json:"schema"`
	Counts    map[string]int `json:"counts"`
	Passwords int            `json:"passwords"` // device passwords included
	Missing   []string       `json:"missing"`   // devices whose password was not found
}

var countTables = []string{"devices", "cameras", "groups", "layouts", "users", "audit", "health_reports", "events", "schedule_backups"}

func counts(db *sql.DB) map[string]int {
	m := map[string]int{}
	for _, t := range countTables {
		var n int
		if db.QueryRow(`SELECT COUNT(*) FROM `+t).Scan(&n) == nil {
			m[t] = n
		}
	}
	return m
}

func schema(db *sql.DB) int {
	var v int
	_ = db.QueryRow(`SELECT COALESCE(MAX(v),0) FROM schema_version`).Scan(&v)
	return v
}

// Export writes an encrypted backup of db (and the device passwords) to w.
func Export(db *sql.DB, creds credentials.Store, pass string, w io.Writer) (Manifest, error) {
	if len([]rune(pass)) < MinPassLen {
		return Manifest{}, ErrWeakPass
	}
	tmp, err := os.MkdirTemp("", "nvrbk")
	if err != nil {
		return Manifest{}, err
	}
	defer os.RemoveAll(tmp)
	snap := filepath.Join(tmp, "nvr.db")
	// consistent snapshot of a live database (WAL included)
	if _, err := db.Exec(`VACUUM INTO ?`, snap); err != nil {
		return Manifest{}, fmt.Errorf("snapshot: %w", err)
	}
	dbBytes, err := os.ReadFile(snap)
	if err != nil {
		return Manifest{}, err
	}
	host, _ := os.Hostname()
	man := Manifest{App: "NVRViewer", Created: time.Now().UTC(), Host: host, Schema: schema(db), Counts: counts(db)}
	var secrets []secret
	rows, err := db.Query(`SELECT name, secret_ref FROM devices`)
	if err != nil {
		return Manifest{}, err
	}
	for rows.Next() {
		var name, ref string
		if rows.Scan(&name, &ref) != nil {
			continue
		}
		u, s, err := creds.Get(ref)
		if err != nil {
			man.Missing = append(man.Missing, name)
			continue
		}
		secrets = append(secrets, secret{ref, u, s})
	}
	rows.Close()
	man.Passwords = len(secrets)

	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	put := func(name string, b []byte) error {
		f, err := zw.Create(name)
		if err == nil {
			_, err = f.Write(b)
		}
		return err
	}
	mj, _ := json.MarshalIndent(man, "", "  ")
	sj, _ := json.Marshal(secrets)
	for _, e := range []error{put("manifest.json", mj), put("nvr.db", dbBytes), put("secrets.json", sj), zw.Close()} {
		if e != nil {
			return Manifest{}, e
		}
	}
	return man, seal(w, pass, zb.Bytes())
}

func key(pass string, salt []byte) ([]byte, error) {
	return scrypt.Key([]byte(pass), salt, scryptN, 8, 1, 32)
}

func seal(w io.Writer, pass string, plain []byte) error {
	salt := make([]byte, 16)
	nonce := make([]byte, 12)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	k, err := key(pass, salt)
	if err != nil {
		return err
	}
	blk, _ := aes.NewCipher(k)
	gcm, _ := cipher.NewGCM(blk)
	head := append(append([]byte(magic), salt...), nonce...)
	ct := gcm.Seal(nil, nonce, plain, head) // header authenticated too
	if _, err := w.Write(head); err != nil {
		return err
	}
	_, err = w.Write(ct)
	return err
}

func open(data []byte, pass string) (*zip.Reader, error) {
	if len(data) < len(magic)+28 || string(data[:len(magic)]) != magic {
		return nil, ErrNotBackup
	}
	head := data[:len(magic)+28]
	salt, nonce := head[len(magic):len(magic)+16], head[len(magic)+16:]
	k, err := key(pass, salt)
	if err != nil {
		return nil, err
	}
	blk, _ := aes.NewCipher(k)
	gcm, _ := cipher.NewGCM(blk)
	plain, err := gcm.Open(nil, nonce, data[len(head):], head)
	if err != nil {
		return nil, ErrPassphrase
	}
	return zip.NewReader(bytes.NewReader(plain), int64(len(plain)))
}

func readFile(zr *zip.Reader, name string) ([]byte, error) {
	for _, f := range zr.File {
		if f.Name == name {
			if f.UncompressedSize64 > maxPlainSize {
				return nil, ErrNotBackup
			}
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			defer rc.Close()
			return io.ReadAll(rc)
		}
	}
	return nil, fmt.Errorf("%w: %s missing", ErrNotBackup, name)
}

// Inspect decrypts and checks a backup without changing anything.
func Inspect(data []byte, pass string) (Manifest, error) {
	zr, err := open(data, pass)
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	b, err := readFile(zr, "manifest.json")
	if err == nil {
		err = json.Unmarshal(b, &m)
	}
	if err != nil {
		return Manifest{}, ErrNotBackup
	}
	if m.Schema > store.SchemaVersion() {
		return m, ErrNewer
	}
	return m, nil
}

// Stage validates the backup, writes the device passwords to creds, and
// places the database in dataDir to be swapped in by ApplyPending at the
// next start. Nothing in the running database changes.
func Stage(data []byte, pass string, creds credentials.Store, dataDir string) (Manifest, error) {
	m, err := Inspect(data, pass)
	if err != nil {
		return m, err
	}
	zr, _ := open(data, pass)
	dbBytes, err := readFile(zr, "nvr.db")
	if err != nil {
		return m, err
	}
	tmp := filepath.Join(dataDir, pendingName+".tmp")
	if err := os.WriteFile(tmp, dbBytes, 0o600); err != nil {
		return m, err
	}
	// must open, be a real NVR Viewer database, and migrate to this version
	db, err := store.Open(tmp)
	if err != nil {
		os.Remove(tmp)
		return m, fmt.Errorf("%w: %v", ErrNotBackup, err)
	}
	var n int
	err = db.QueryRow(`SELECT COUNT(*) FROM devices`).Scan(&n)
	if err == nil {
		_, err = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	db.Close()
	if err != nil {
		os.Remove(tmp)
		return m, fmt.Errorf("%w: %v", ErrNotBackup, err)
	}
	os.Remove(tmp + "-wal")
	os.Remove(tmp + "-shm")
	sb, err := readFile(zr, "secrets.json")
	if err != nil {
		os.Remove(tmp)
		return m, err
	}
	var secrets []secret
	if err := json.Unmarshal(sb, &secrets); err != nil {
		os.Remove(tmp)
		return m, ErrNotBackup
	}
	for _, s := range secrets {
		if err := creds.Put(s.Ref, s.User, s.Secret); err != nil {
			os.Remove(tmp)
			return m, fmt.Errorf("saving device password: %w", err)
		}
	}
	if err := os.Rename(tmp, filepath.Join(dataDir, pendingName)); err != nil {
		return m, err
	}
	return m, nil
}

// ApplyPending swaps in a staged restore. Call before opening the database.
// The replaced database is kept as nvr.db.before-restore-<time>.
func ApplyPending(dataDir, dbName string) (applied bool, kept string, err error) {
	p := filepath.Join(dataDir, pendingName)
	if _, err := os.Stat(p); err != nil {
		return false, "", nil
	}
	live := filepath.Join(dataDir, dbName)
	if _, err := os.Stat(live); err == nil {
		kept = live + ".before-restore-" + time.Now().Format("20060102-150405")
		if err := os.Rename(live, kept); err != nil {
			return false, "", err
		}
	}
	for _, x := range []string{"-wal", "-shm"} { // belong to the old file
		if _, err := os.Stat(live + x); err == nil {
			if kept != "" {
				_ = os.Rename(live+x, kept+x)
			} else {
				_ = os.Remove(live + x)
			}
		}
	}
	if err := os.Rename(p, live); err != nil {
		if kept != "" {
			_ = os.Rename(kept, live)
		}
		return false, "", err
	}
	return true, kept, nil
}
