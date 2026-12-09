//go:build windows

// Command viewer is the Windows desktop application.
package main

import (
	"fmt"
	"github.com/ammarnabileg/nvr/internal/backup"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"syscall"
	"unsafe"

	"github.com/ammarnabileg/nvr/internal/auth"
	"github.com/ammarnabileg/nvr/internal/catalog"
	"github.com/ammarnabileg/nvr/internal/credentials"
	"github.com/ammarnabileg/nvr/internal/diag"
	"github.com/ammarnabileg/nvr/internal/events"
	"github.com/ammarnabileg/nvr/internal/health"
	"github.com/ammarnabileg/nvr/internal/media"
	_ "github.com/ammarnabileg/nvr/internal/provider/hikvision" // registers the connector
	"github.com/ammarnabileg/nvr/internal/store"
	"github.com/ammarnabileg/nvr/internal/ui"
	"github.com/ammarnabileg/nvr/internal/webui"
)

func main() {
	base, err := os.UserConfigDir() // %APPDATA%
	if err != nil {
		base = "."
	}
	dir := filepath.Join(base, "NVRViewer")
	_ = os.MkdirAll(dir, 0o700)
	if f, err := os.OpenFile(filepath.Join(dir, "viewer.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		log.SetOutput(diag.RedactingWriter{W: io.MultiWriter(f)})
	}
	defer crashGuard(dir)
	log.Printf("starting NVR Viewer, data dir %s", dir)
	if v := os.Getenv("NVR_HWDEC"); v != "" { // e.g. "no" to force software, "d3d11va"
		media.HWDec = v
	}
	// a restore staged in the previous session replaces the database now,
	// before it is opened (the old file is kept next to it)
	if ok, kept, err := backup.ApplyPending(dir, "nvr.db"); err != nil {
		fatal(dir, "restore", err)
	} else if ok {
		log.Printf("restore applied; previous database kept as %s", filepath.Base(kept))
	}
	db, err := store.Open(filepath.Join(dir, "nvr.db"))
	if err != nil {
		fatal(dir, "database", err)
	}
	defer db.Close()
	authSvc := auth.New(db)
	hasUsers, _ := authSvc.HasUsers()
	// The classic UI has no sign-in: once accounts exist it must never be used.
	if os.Getenv("NVR_CLASSIC_UI") == "" || hasUsers {
		if err := webui.RuntimeAvailable(); err != nil && hasUsers {
			fatal(dir, "webview2", fmt.Errorf("Microsoft Edge WebView2 Runtime is required (accounts are enabled): %v", err))
		}
		if err := webui.RuntimeAvailable(); err == nil {
			creds := credentials.NewSystem()
			wa := &webui.App{DB: db, Creds: creds, Cat: catalog.New(db, creds), Diag: diag.New(), NewVideo: media.NewMPV, DataDir: dir, Auth: authSvc, HealthStore: health.NewStore(db), Events: events.NewStore(db)}
			if os.Getenv("NVR_SKIP_MPV") != "" {
				wa.MediaErr = fmt.Errorf("disabled by NVR_SKIP_MPV")
			} else {
				wa.MediaErr = media.Available()
			}
			log.Printf("ui: webview2; media engine: %v", wa.MediaErr)
			if err := wa.Run(); err != nil {
				fatal(dir, "webui", err)
			}
			log.Print("exited normally")
			return
		} else {
			log.Printf("WebView2 runtime unavailable (%v): falling back to classic UI", err)
		}
	}
	app := &ui.App{
		Cat:      catalog.New(db, credentials.NewSystem()),
		Diag:     diag.New(),
		NewVideo: media.NewMPV,
	}
	if os.Getenv("NVR_SKIP_MPV") != "" { // diagnostics: do not load libmpv at all
		app.MediaErr = fmt.Errorf("disabled by NVR_SKIP_MPV")
	} else {
		app.MediaErr = media.Available()
	}
	log.Printf("media engine: %v", app.MediaErr)
	if err := app.Run(); err != nil {
		fatal(dir, "ui", err)
	}
	log.Print("exited normally")
}

// The GUI build has no console: every failure must reach the log file and a
// message box, otherwise the app just "doesn't open".
func crashGuard(dir string) {
	if r := recover(); r != nil {
		fatal(dir, "panic", fmt.Errorf("%v\n%s", r, debug.Stack()))
	}
}

func fatal(dir, what string, err error) {
	msg := fmt.Sprintf("NVR Viewer failed (%s):\n%v\n\nLog: %s", what, err, filepath.Join(dir, "viewer.log"))
	log.Print(msg)
	_ = os.WriteFile(filepath.Join(dir, "crash.txt"), []byte(msg), 0o600)
	t, _ := syscall.UTF16PtrFromString("NVR Viewer")
	m, _ := syscall.UTF16PtrFromString(msg)
	syscall.NewLazyDLL("user32.dll").NewProc("MessageBoxW").Call(0, uintptr(unsafe.Pointer(m)), uintptr(unsafe.Pointer(t)), 0x10)
	os.Exit(1)
}
