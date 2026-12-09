// Package store opens the SQLite database (pure-Go driver, no cgo, so the
// Windows build needs no C toolchain) and applies schema migrations.
package store

import (
	"database/sql"
	"fmt"

	_ "modernc.org/sqlite"
)

var migrations = []string{
	// v1
	`CREATE TABLE devices (
		id TEXT PRIMARY KEY,
		name TEXT NOT NULL,
		vendor TEXT NOT NULL,
		host TEXT NOT NULL,
		http_port INTEGER NOT NULL DEFAULT 80,
		rtsp_port INTEGER NOT NULL DEFAULT 554,
		https INTEGER NOT NULL DEFAULT 0,
		username TEXT NOT NULL,
		secret_ref TEXT NOT NULL,
		clock_auto INTEGER NOT NULL DEFAULT 1,
		clock_offset_min INTEGER NOT NULL DEFAULT 0,
		clock_wire_utc INTEGER NOT NULL DEFAULT 0,
		model TEXT NOT NULL DEFAULT '',
		serial TEXT NOT NULL DEFAULT '',
		firmware TEXT NOT NULL DEFAULT '',
		last_sync TEXT NOT NULL DEFAULT '',
		last_error TEXT NOT NULL DEFAULT ''
	);
	CREATE TABLE cameras (
		id TEXT PRIMARY KEY,
		device_id TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
		channel_key TEXT NOT NULL,
		device_name TEXT NOT NULL DEFAULT '',
		display_name TEXT NOT NULL DEFAULT '',
		refs_json TEXT NOT NULL DEFAULT '{}',
		online INTEGER NOT NULL DEFAULT 1,
		available INTEGER NOT NULL DEFAULT 1,
		UNIQUE(device_id, channel_key)
	);
	CREATE INDEX cameras_device ON cameras(device_id);
	CREATE TABLE groups (id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE);
	CREATE TABLE group_members (
		group_id TEXT NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
		camera_id TEXT NOT NULL REFERENCES cameras(id) ON DELETE CASCADE,
		pos INTEGER NOT NULL,
		PRIMARY KEY(group_id, camera_id)
	);
	CREATE TABLE layouts (id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, grid INTEGER NOT NULL);
	CREATE TABLE layout_cells (
		layout_id TEXT NOT NULL REFERENCES layouts(id) ON DELETE CASCADE,
		cell INTEGER NOT NULL,
		camera_id TEXT NOT NULL REFERENCES cameras(id) ON DELETE CASCADE,
		PRIMARY KEY(layout_id, cell)
	);`,
	// v2: pinned TLS certificate fingerprint per device (trust on first use)
	`ALTER TABLE devices ADD COLUMN tls_pin TEXT NOT NULL DEFAULT '';`,
	// v3: operator accounts, audit trail, app settings
	`CREATE TABLE users (
		id TEXT PRIMARY KEY,
		username TEXT NOT NULL UNIQUE COLLATE NOCASE,
		pass_hash TEXT NOT NULL,
		role TEXT NOT NULL,
		disabled INTEGER NOT NULL DEFAULT 0,
		lang TEXT NOT NULL DEFAULT 'ar',
		created TEXT NOT NULL
	);
	CREATE TABLE audit (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ts TEXT NOT NULL,
		username TEXT NOT NULL,
		action TEXT NOT NULL,
		detail TEXT NOT NULL DEFAULT ''
	);
	CREATE INDEX audit_ts ON audit(ts);`,
	// v4: health reports and app settings
	`CREATE TABLE health_reports (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ts TEXT NOT NULL,
		summary TEXT NOT NULL,
		body TEXT NOT NULL
	);
	CREATE TABLE settings (k TEXT PRIMARY KEY, v TEXT NOT NULL);`,
	// v5: original recording schedules saved before the app changes them
	`CREATE TABLE schedule_backups (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ts TEXT NOT NULL,
		camera_id TEXT NOT NULL,
		username TEXT NOT NULL,
		raw TEXT NOT NULL
	);
	CREATE INDEX schedule_backups_cam ON schedule_backups(camera_id, id);`,
	// v6: event center
	`CREATE TABLE events (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		ts TEXT NOT NULL,
		last_ts TEXT NOT NULL,
		device_id TEXT NOT NULL,
		device_name TEXT NOT NULL,
		camera_id TEXT NOT NULL DEFAULT '',
		camera_name TEXT NOT NULL DEFAULT '',
		channel TEXT NOT NULL DEFAULT '',
		type TEXT NOT NULL,
		severity TEXT NOT NULL,
		count INTEGER NOT NULL DEFAULT 1,
		detail TEXT NOT NULL DEFAULT '',
		status TEXT NOT NULL DEFAULT 'new',
		assignee TEXT NOT NULL DEFAULT '',
		notes TEXT NOT NULL DEFAULT '[]'
	);
	CREATE INDEX events_ts ON events(ts);
	CREATE INDEX events_open ON events(status, ts);`,
}

// Open opens (or creates) the database at path; use ":memory:" in tests.
func Open(path string) (*sql.DB, error) {
	dsn := "file:" + path + "?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite: single writer; also keeps :memory: consistent
	if err := migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func migrate(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_version (v INTEGER NOT NULL)`); err != nil {
		return err
	}
	var v int
	if err := db.QueryRow(`SELECT COALESCE(MAX(v),0) FROM schema_version`).Scan(&v); err != nil {
		return err
	}
	for i := v; i < len(migrations); i++ {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_version(v) VALUES(?)`, i+1); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// SchemaVersion is the database version this build creates and understands.
func SchemaVersion() int { return len(migrations) }
