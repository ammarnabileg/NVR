// Package diag keeps lightweight per-NVR counters for IT staff and stress
// tests: open live/playback sessions, open latency, last error, state.
package diag

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

type Kind int

const (
	Live Kind = iota
	Playback
)

type SessionInfo struct {
	ID       uint64
	DeviceID string
	CameraID string
	Kind     Kind
	OpenedAt time.Time
	OpenTook time.Duration // request -> first frame/accepted by engine
	Decoder  string        // e.g. "d3d11va", "no" (software) — from the engine
	Codec    string
}

type DeviceStats struct {
	DeviceID    string
	Live        int
	Playback    int
	Connected   bool
	LastError   string
	LastErrorAt time.Time
	Opens       uint64
	Failures    uint64
}

type Registry struct {
	mu       sync.Mutex
	next     uint64
	sessions map[uint64]*SessionInfo
	devices  map[string]*DeviceStats
}

func New() *Registry {
	return &Registry{sessions: map[uint64]*SessionInfo{}, devices: map[string]*DeviceStats{}}
}

func (r *Registry) dev(id string) *DeviceStats {
	d := r.devices[id]
	if d == nil {
		d = &DeviceStats{DeviceID: id}
		r.devices[id] = d
	}
	return d
}

func (r *Registry) Opened(deviceID, cameraID string, k Kind, took time.Duration) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.next++
	r.sessions[r.next] = &SessionInfo{ID: r.next, DeviceID: deviceID, CameraID: cameraID, Kind: k, OpenedAt: time.Now(), OpenTook: took}
	d := r.dev(deviceID)
	d.Opens++
	d.Connected = true
	if k == Live {
		d.Live++
	} else {
		d.Playback++
	}
	return r.next
}

func (r *Registry) SetDecoder(id uint64, decoder, codec string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if s := r.sessions[id]; s != nil {
		s.Decoder, s.Codec = decoder, codec
	}
}

func (r *Registry) Closed(id uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.sessions[id]
	if s == nil {
		return
	}
	delete(r.sessions, id)
	d := r.dev(s.DeviceID)
	if s.Kind == Live {
		d.Live--
	} else {
		d.Playback--
	}
}

func (r *Registry) Failed(deviceID string, err error, offline bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d := r.dev(deviceID)
	d.Failures++
	d.LastError = err.Error()
	d.LastErrorAt = time.Now()
	if offline {
		d.Connected = false
	}
}

func (r *Registry) Devices() []DeviceStats {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]DeviceStats, 0, len(r.devices))
	for _, d := range r.devices {
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeviceID < out[j].DeviceID })
	return out
}

func (r *Registry) Sessions() []SessionInfo {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]SessionInfo, 0, len(r.sessions))
	for _, s := range r.sessions {
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (r *Registry) Total() (live, playback int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.sessions {
		if s.Kind == Live {
			live++
		} else {
			playback++
		}
	}
	return
}

// Report renders a plain-text snapshot (for the diagnostics tab / log file).
func (r *Registry) Report(name func(deviceID string) string) string {
	var b strings.Builder
	live, pb := r.Total()
	fmt.Fprintf(&b, "%s  live=%d playback=%d\r\n", time.Now().Format(time.RFC3339), live, pb)
	for _, d := range r.Devices() {
		st := "متصل"
		if !d.Connected {
			st = "غير متصل"
		}
		fmt.Fprintf(&b, "[%s] %s live=%d playback=%d opens=%d failures=%d", name(d.DeviceID), st, d.Live, d.Playback, d.Opens, d.Failures)
		if d.LastError != "" {
			fmt.Fprintf(&b, " lastError(%s)=%s", d.LastErrorAt.Format("15:04:05"), d.LastError)
		}
		b.WriteString("\r\n")
	}
	for _, s := range r.Sessions() {
		k := "live"
		if s.Kind == Playback {
			k = "playback"
		}
		fmt.Fprintf(&b, "  #%d %s dev=%s cam=%s opened=%s took=%s decoder=%s codec=%s\r\n", s.ID, k, name(s.DeviceID), s.CameraID,
			s.OpenedAt.Format("15:04:05"), s.OpenTook.Round(time.Millisecond), s.Decoder, s.Codec)
	}
	return b.String()
}
