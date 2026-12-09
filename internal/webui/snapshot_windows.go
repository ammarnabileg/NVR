//go:build windows

package webui

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ammarnabileg/nvr/internal/media"
)

var unsafeName = regexp.MustCompile(`[\\/:*?"<>|\x00-\x1f]+`)

// snapshotDir: Pictures\NVRViewer (created on first use).
func snapshotDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	d := filepath.Join(home, "Pictures", "NVRViewer")
	return d, os.MkdirAll(d, 0o700)
}

type snapResult struct {
	Path   string `json:"path"`
	Camera string `json:"camera"`
	At     string `json:"at"`
	SHA256 string `json:"sha256"`
}

// snap writes one JPEG and returns its fingerprint for the audit trail.
func snap(p media.Player, dir, camera string, at time.Time) (snapResult, error) {
	c, ok := p.(media.Controls)
	if !ok || p == nil {
		return snapResult{}, errors.New(tr("لا يوجد فيديو في هذا المربع", "No video in this tile"))
	}
	name := strings.TrimSpace(unsafeName.ReplaceAllString(camera, "_"))
	if name == "" {
		name = "camera"
	}
	path := filepath.Join(dir, fmt.Sprintf("%s_%s.jpg", name, at.Local().Format("2006-01-02_15-04-05")))
	for i := 2; ; i++ { // never overwrite an earlier picture
		if _, err := os.Stat(path); err != nil {
			break
		}
		path = filepath.Join(dir, fmt.Sprintf("%s_%s_%d.jpg", name, at.Local().Format("2006-01-02_15-04-05"), i))
	}
	if err := c.Snapshot(path); err != nil {
		return snapResult{}, err
	}
	b, err := os.ReadFile(path)
	if err != nil || len(b) == 0 {
		return snapResult{}, errors.New(tr("تعذّر حفظ الصورة (الفيديو لم يبدأ بعد؟)", "Could not save the picture (video not started yet?)"))
	}
	sum := sha256.Sum256(b)
	return snapResult{Path: path, Camera: camera, At: at.Local().Format("2006-01-02 15:04:05"), SHA256: hex.EncodeToString(sum[:])}, nil
}

// snapshot: kind "live" (tile idx) or "pb" (lane idx, -1 = every lane).
// The time in the name is the video's time: now for live, the playback
// position for recordings.
func (a *App) snapshot(kind string, idx int) ([]snapResult, error) {
	dir, err := snapshotDir()
	if err != nil {
		return nil, err
	}
	switch kind {
	case "live":
		a.live.mu.Lock()
		ti := a.live.tiles[idx]
		a.live.mu.Unlock()
		if ti == nil || ti.Cam == "" {
			return nil, errors.New(tr("اختر مربعًا فيه كاميرا", "Select a tile with a camera"))
		}
		r, err := snap(a.tilePlayer(fmt.Sprintf("live:%d", idx)), dir, ti.Dev+" - "+ti.Label, time.Now())
		if err != nil {
			return nil, err
		}
		return []snapResult{r}, nil
	case "pb":
		pb := a.coord()
		a.mu.Lock()
		cams := append([]string(nil), func() []string {
			var n []string
			for _, c := range a.pbCams {
				n = append(n, c.DeviceName+" - "+c.Label())
			}
			return n
		}()...)
		a.mu.Unlock()
		if pb == nil || len(cams) == 0 {
			return nil, errors.New(tr("لا توجد مراجعة مفتوحة", "No playback open"))
		}
		at := pb.Now()
		var out []snapResult
		var firstErr error
		for i, name := range cams {
			if idx >= 0 && i != idx {
				continue
			}
			r, err := snap(a.tilePlayer(fmt.Sprintf("pb:%d", i)), dir, name, at)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			out = append(out, r)
		}
		if len(out) == 0 && firstErr != nil {
			return nil, firstErr
		}
		return out, nil
	}
	return nil, errors.New("bad kind")
}

func openFolder(d string) error {
	return exec.Command("explorer.exe", d).Start()
}
