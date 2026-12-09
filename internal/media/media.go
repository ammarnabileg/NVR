// Package media abstracts the native video surface. The production engine is
// libmpv rendering directly into a child HWND (mpv "wid" option): frames are
// decoded and presented by mpv/GPU and never cross into Go.
package media

import (
	"time"

	"github.com/ammarnabileg/nvr/internal/provider"
)

type Mode int

const (
	ModeLive     Mode = iota // low latency, no cache
	ModePlayback             // small RAM-only demuxer cache
)

type EventKind int

const (
	EventPlaying EventKind = iota // first frame / playback (re)started
	EventEnded                    // stream ended or failed
)

type Event struct {
	Kind EventKind
	Err  string // engine error string when Ended abnormally
}

type Stats struct {
	Position   time.Duration // since stream start (playback-time property)
	PositionOK bool
	Hwdec      string // mpv "hwdec-current": "no" means software decode
	Codec      string
	Width      int
	Height     int
	FPS        float64
	Paused     bool
	// stutter diagnosis (cumulative since the stream was loaded)
	DecoderDrops int     // frames the decoder could not decode in time → CPU/GPU too slow
	VODrops      int     // frames dropped/late at display → rendering too slow
	BitrateKbps  float64 // current video bitrate received from the NVR
	CacheSecs    float64 // seconds of video buffered ahead
	Buffering    bool    // paused waiting for network data → NVR/network too slow
	Stalls       int     // how many times it started buffering
}

// Player is one video surface bound to one native window.
type Player interface {
	Load(s provider.Stream, mode Mode) error
	SetPause(p bool) error
	Stop() error
	Stats() Stats
	Events() <-chan Event
	Close() error
}

// Controls is optional (type-assert): per-tile audio and digital zoom.
type Controls interface {
	// SetAudio turns the stream's audio track on/off; volume 0..100.
	SetAudio(on bool, volume int) error
	// SetDigitalZoom: zoom >= 1 (1 = off); panX/panY in -0.5..0.5 of the frame.
	SetDigitalZoom(zoom, panX, panY float64) error
	// Snapshot writes the current decoded frame (full resolution of the
	// stream, no overlays) to path as JPEG.
	Snapshot(path string) error
}

// Factory creates a player bound to a native window handle (HWND on Windows).
type Factory func(window uintptr) (Player, error)
