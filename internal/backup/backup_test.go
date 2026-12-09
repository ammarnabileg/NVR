package backup

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/ammarnabileg/nvr/internal/catalog"
	"github.com/ammarnabileg/nvr/internal/credentials"
	"github.com/ammarnabileg/nvr/internal/store"
)

func TestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "src.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close() // Windows cannot delete an open file
	creds := credentials.NewMemory()
	cat := catalog.New(db, creds)
	d := &catalog.Device{Name: "NVR-A", Vendor: "hikvision", Host: "10.0.0.5", HTTPPort: 80, RTSPPort: 554, Username: "viewer"}
	if err := cat.SaveDevice(d, "s3cret-pw"); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := Export(db, creds, "short", &buf); !errors.Is(err, ErrWeakPass) {
		t.Fatal("weak passphrase accepted")
	}
	man, err := Export(db, creds, "correct horse battery", &buf)
	if err != nil || man.Counts["devices"] != 1 || man.Passwords != 1 {
		t.Fatal(err, man)
	}
	data := buf.Bytes()
	if bytes.Contains(data, []byte("s3cret-pw")) || bytes.Contains(data, []byte("NVR-A")) {
		t.Fatal("backup is not encrypted")
	}
	if _, err := Inspect(data, "wrong passphrase!!"); !errors.Is(err, ErrPassphrase) {
		t.Fatal("wrong passphrase not rejected", err)
	}
	bad := append([]byte{}, data...)
	bad[len(bad)-5] ^= 1
	if _, err := Inspect(bad, "correct horse battery"); !errors.Is(err, ErrPassphrase) {
		t.Fatal("tampering not detected")
	}

	// restore on "another PC": empty data dir, empty credential store
	dst := t.TempDir()
	db2, _ := store.Open(filepath.Join(dst, "nvr.db"))
	db2.Close()
	creds2 := credentials.NewMemory()
	if _, err := Stage(data, "correct horse battery", creds2, dst); err != nil {
		t.Fatal(err)
	}
	if ok, kept, err := ApplyPending(dst, "nvr.db"); !ok || err != nil || kept == "" {
		t.Fatal(ok, kept, err)
	}
	if _, err := os.Stat(filepath.Join(dst, pendingName)); err == nil {
		t.Fatal("pending file left behind")
	}
	db3, err := store.Open(filepath.Join(dst, "nvr.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db3.Close()
	cat3 := catalog.New(db3, creds2)
	devs, _ := cat3.Devices()
	if len(devs) != 1 || devs[0].Name != "NVR-A" {
		t.Fatal(devs)
	}
	cfg, err := cat3.Config(devs[0])
	if err != nil || cfg.Password != "s3cret-pw" {
		t.Fatal("password not restored", err)
	}
	if ok, _, _ := ApplyPending(dst, "nvr.db"); ok {
		t.Fatal("applied twice")
	}
}

func TestNotABackup(t *testing.T) {
	if _, err := Inspect([]byte("hello world, this is not a backup file at all"), "whatever12345"); !errors.Is(err, ErrNotBackup) {
		t.Fatal(err)
	}
}
