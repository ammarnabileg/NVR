//go:build windows

// Command viewer is the Windows desktop application.
package main

import (
	"io"
	"log"
	"os"
	"path/filepath"

	"github.com/ammarnabileg/nvr/internal/catalog"
	"github.com/ammarnabileg/nvr/internal/credentials"
	"github.com/ammarnabileg/nvr/internal/diag"
	"github.com/ammarnabileg/nvr/internal/media"
	_ "github.com/ammarnabileg/nvr/internal/provider/hikvision" // registers the connector
	"github.com/ammarnabileg/nvr/internal/store"
	"github.com/ammarnabileg/nvr/internal/ui"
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
	if v := os.Getenv("NVR_HWDEC"); v != "" { // e.g. "no" to force software, "d3d11va"
		media.HWDec = v
	}
	db, err := store.Open(filepath.Join(dir, "nvr.db"))
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	app := &ui.App{
		Cat:      catalog.New(db, credentials.NewSystem()),
		Diag:     diag.New(),
		NewVideo: media.NewMPV,
		MediaErr: media.Available(),
	}
	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}
