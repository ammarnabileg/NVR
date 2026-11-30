//go:build windows

package webui

import (
	"archive/zip"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jchv/go-webview2/webviewloader"

	"github.com/ammarnabileg/nvr/internal/diag"
	"github.com/ammarnabileg/nvr/internal/media"
)

// exportDiagnostics writes a support bundle to the Desktop. It contains no
// passwords: the log is already redacted, credentials live in Windows
// Credential Manager (never read here) and the SQLite file is not included.
func (a *App) exportDiagnostics(report string) (string, error) {
	home, _ := os.UserHomeDir()
	out := filepath.Join(home, "Desktop", "NVRViewer-diagnostics-"+time.Now().Format("20060102-150405")+".zip")
	f, err := os.Create(out)
	if err != nil {
		return "", err
	}
	defer f.Close()
	z := zip.NewWriter(f)
	add := func(name, body string) {
		w, err := z.Create(name)
		if err == nil {
			_, _ = w.Write([]byte(diag.Redact(body)))
		}
	}
	wv, _ := webviewloader.GetInstalledVersion()
	host, _ := os.Hostname()
	add("system.txt", fmt.Sprintf("time=%s\nos=%s/%s cpus=%d\nhost=%s\nwebview2=%s\nhwdec=%s\nmediaErr=%v\n",
		time.Now().Format(time.RFC3339), runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), host, wv,
		media.EffectiveHWDec(), a.MediaErr))
	add("diagnostics.txt", report)
	var b strings.Builder
	if ds, err := a.Cat.Devices(); err == nil {
		for _, d := range ds {
			fmt.Fprintf(&b, "%s\thost=%s http=%d rtsp=%d https=%v model=%s fw=%s lastSync=%s pinned=%v clockAuto=%v offsetMin=%d wireUTC=%v lastError=%s\n",
				d.Name, d.Host, d.HTTPPort, d.RTSPPort, d.HTTPS, d.Model, d.Firmware, d.LastSync, d.TLSPin != "",
				d.ClockAuto, d.ClockOffsetMin, d.ClockWireUTC, d.LastError)
		}
	}
	add("devices.txt", b.String())
	if lb, err := os.ReadFile(filepath.Join(a.DataDir, "viewer.log")); err == nil {
		if len(lb) > 4<<20 { // last 4 MB
			lb = lb[len(lb)-4<<20:]
		}
		add("viewer.log", string(lb))
	}
	if err := z.Close(); err != nil {
		return "", err
	}
	return out, nil
}
