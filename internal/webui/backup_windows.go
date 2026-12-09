//go:build windows

package webui

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ammarnabileg/nvr/internal/backup"
)

var backupMessages = map[error][2]string{
	backup.ErrPassphrase: {"كلمة سر النسخة غير صحيحة أو الملف تالف", "Wrong backup passphrase or damaged file"},
	backup.ErrNotBackup:  {"هذا الملف ليس نسخة احتياطية من البرنامج", "This file is not an NVR Viewer backup"},
	backup.ErrWeakPass:   {fmt.Sprintf("كلمة سر النسخة يجب ألا تقل عن %d حروف", backup.MinPassLen), fmt.Sprintf("Backup passphrase must be at least %d characters", backup.MinPassLen)},
	backup.ErrNewer:      {"النسخة من إصدار أحدث من البرنامج. حدّث البرنامج على هذا الجهاز أولًا", "Backup is from a newer app version. Update this PC first"},
}

func backupErr(err error) error {
	for k, m := range backupMessages {
		if errors.Is(err, k) {
			return errors.New(tr(m[0], m[1]))
		}
	}
	return err
}

// backupExport writes the encrypted backup to the Desktop.
func (a *App) backupExport(pass string) (any, error) {
	if a.DB == nil || a.Creds == nil {
		return nil, errors.New("backup not available")
	}
	var buf bytes.Buffer
	man, err := backup.Export(a.DB, a.Creds, pass, &buf)
	if err != nil {
		return nil, backupErr(err)
	}
	home, _ := os.UserHomeDir()
	out := filepath.Join(home, "Desktop", "NVRViewer-backup-"+time.Now().Format("20060102-1504")+".nvrbk")
	if err := os.WriteFile(out, buf.Bytes(), 0o600); err != nil {
		return nil, err
	}
	return map[string]any{"path": out, "manifest": man}, nil
}

func decodeUpload(b64 string) ([]byte, error) {
	if len(b64) > 3<<30/2 {
		return nil, errors.New("file too large")
	}
	return base64.StdEncoding.DecodeString(b64)
}

func (a *App) backupInspect(b64, pass string) (any, error) {
	data, err := decodeUpload(b64)
	if err != nil {
		return nil, err
	}
	m, err := backup.Inspect(data, pass)
	if err != nil {
		return nil, backupErr(err)
	}
	return m, nil
}

// backupRestore stages the restore; it takes effect when the app restarts.
func (a *App) backupRestore(b64, pass string) (any, error) {
	data, err := decodeUpload(b64)
	if err != nil {
		return nil, err
	}
	m, err := backup.Stage(data, pass, a.Creds, a.DataDir)
	if err != nil {
		return nil, backupErr(err)
	}
	return m, nil
}
