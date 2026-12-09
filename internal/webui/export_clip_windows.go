//go:build windows

package webui

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ammarnabileg/nvr/internal/media"
)

// MaxClip limits one export: NVR playback arrives at about real time, so a
// clip takes roughly as long as its duration to save.
const MaxClip = 60 * time.Minute

type clipJob struct {
	ID       int       `json:"id"`
	User     string    `json:"user"`
	Camera   string    `json:"camera"`
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	State    string    `json:"state"` // queued|running|done|short|failed|cancelled
	Progress float64   `json:"progress"`
	Path     string    `json:"path,omitempty"`
	SHA256   string    `json:"sha256,omitempty"`
	Err      string    `json:"err,omitempty"`

	camID  string
	cancel context.CancelFunc
}

type exporter struct {
	mu   sync.Mutex
	jobs []*clipJob
	next int
	slot chan struct{} // at most 2 clips at once (NVR playback sessions are limited)
}

func (a *App) exp() *exporter {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.exporter == nil {
		a.exporter = &exporter{slot: make(chan struct{}, 2)}
	}
	return a.exporter
}

func clipDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	d := filepath.Join(home, "Videos", "NVRViewer")
	return d, os.MkdirAll(d, 0o700)
}

// exportStart queues one clip per camera for [from, to).
func (a *App) exportStart(user string, camIDs []string, from, to time.Time) ([]*clipJob, error) {
	if a.MediaErr != nil {
		return nil, a.MediaErr
	}
	if len(camIDs) == 0 || len(camIDs) > 8 {
		return nil, errors.New(tr("اختر من 1 إلى 8 كاميرات", "Choose 1 to 8 cameras"))
	}
	if !to.After(from) || to.Sub(from) > MaxClip {
		return nil, errors.New(tr("المدة يجب أن تكون بين ثانية و60 دقيقة", "Duration must be between 1 second and 60 minutes"))
	}
	if to.After(time.Now()) {
		return nil, errors.New(tr("لا يمكن تصدير وقت لم يُسجَّل بعد", "Cannot export time that has not been recorded yet"))
	}
	dir, err := clipDir()
	if err != nil {
		return nil, err
	}
	e := a.exp()
	var out []*clipJob
	for _, id := range camIDs {
		c, err := a.Cat.Camera(id)
		if err != nil {
			return nil, err
		}
		e.mu.Lock()
		e.next++
		j := &clipJob{ID: e.next, User: user, Camera: c.DeviceName + " - " + c.Label(), From: from, To: to, State: "queued", camID: id}
		e.jobs = append(e.jobs, j)
		e.mu.Unlock()
		out = append(out, j)
		go a.runClip(e, j, dir)
	}
	return out, nil
}

func (a *App) runClip(e *exporter, j *clipJob, dir string) {
	ctx, cancel := context.WithCancel(context.Background())
	e.mu.Lock()
	j.cancel = cancel
	e.mu.Unlock()
	defer cancel()
	select {
	case e.slot <- struct{}{}:
		defer func() { <-e.slot }()
	case <-ctx.Done():
		a.clipEnd(e, j, "cancelled", nil)
		return
	}
	set := func(f func()) { e.mu.Lock(); f(); e.mu.Unlock() }
	set(func() { j.State = "running" })

	t, err := a.Resolve(j.camID)
	if err != nil {
		a.clipEnd(e, j, "failed", err)
		return
	}
	octx, ocancel := context.WithTimeout(ctx, 30*time.Second)
	sess, err := t.Provider.OpenPlayback(octx, t.Config, t.Channel, j.From)
	ocancel()
	if err != nil {
		a.clipEnd(e, j, "failed", err)
		return
	}
	defer sess.Close()
	name := strings.TrimSpace(unsafeName.ReplaceAllString(j.Camera, "_"))
	base := fmt.Sprintf("%s_%s_%s", name, j.From.Local().Format("2006-01-02_15-04-05"), j.To.Local().Format("15-04-05"))
	path := filepath.Join(dir, base+".mp4")
	for i := 2; ; i++ {
		if _, err := os.Stat(path); err != nil {
			break
		}
		path = filepath.Join(dir, fmt.Sprintf("%s_%d.mp4", base, i))
	}
	dur := j.To.Sub(j.From)
	err = media.RecordClip(ctx, sess.Stream(), path, dur, func(done time.Duration) {
		set(func() { j.Progress = float64(done) / float64(dur) })
	})
	set(func() { j.Path = path })
	switch {
	case err == nil:
		a.clipEnd(e, j, "done", nil)
	case errors.Is(err, media.ErrClipShort):
		a.clipEnd(e, j, "short", err)
	case errors.Is(err, context.Canceled):
		_ = os.Remove(path)
		set(func() { j.Path = "" })
		a.clipEnd(e, j, "cancelled", nil)
	default:
		a.clipEnd(e, j, "failed", err)
	}
}

// clipEnd fingerprints the file, writes a side-car description next to it,
// and records the export in the audit log.
func (a *App) clipEnd(e *exporter, j *clipJob, state string, err error) {
	var sum string
	if (state == "done" || state == "short") && j.Path != "" {
		if f, ferr := os.Open(j.Path); ferr == nil {
			h := sha256.New()
			_, _ = io.Copy(h, f)
			f.Close()
			sum = hex.EncodeToString(h.Sum(nil))
		}
		info := fmt.Sprintf("NVR Viewer video export\r\nCamera: %s\r\nFrom: %s\r\nTo: %s\r\nExported by: %s\r\nExported at: %s\r\nFile: %s\r\nSHA-256: %s\r\nStatus: %s\r\n"+
			"The video is the NVR's original stream, not re-encoded. Times are the NVR clock.\r\n",
			j.Camera, j.From.Local().Format("2006-01-02 15:04:05"), j.To.Local().Format("2006-01-02 15:04:05"), j.User,
			time.Now().Format("2006-01-02 15:04:05"), filepath.Base(j.Path), sum, state)
		_ = os.WriteFile(strings.TrimSuffix(j.Path, ".mp4")+".txt", []byte(info), 0o600)
	}
	e.mu.Lock()
	j.State, j.SHA256 = state, sum
	if state == "done" {
		j.Progress = 1
	}
	if err != nil {
		j.Err = describe(err)
	}
	e.mu.Unlock()
	if a.Auth != nil {
		_ = a.Auth.Audit(j.User, "export."+state, fmt.Sprintf("%s %s → %s file=%s sha256=%s",
			j.Camera, j.From.Local().Format("2006-01-02 15:04:05"), j.To.Local().Format("15:04:05"), filepath.Base(j.Path), sum))
	}
}

func (a *App) exportList() []clipJob {
	e := a.exp()
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]clipJob, 0, len(e.jobs))
	for i := len(e.jobs) - 1; i >= 0; i-- {
		out = append(out, *e.jobs[i])
	}
	return out
}

func (a *App) exportCancel(id int) {
	e := a.exp()
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, j := range e.jobs {
		if j.ID == id && j.cancel != nil && (j.State == "queued" || j.State == "running") {
			j.cancel()
		}
	}
}

func (a *App) cancelAllExports() {
	e := a.exp()
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, j := range e.jobs {
		if j.cancel != nil {
			j.cancel()
		}
	}
}
