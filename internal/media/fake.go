package media

import (
	"sync"
	"time"

	"github.com/ammarnabileg/nvr/internal/provider"
)

// Fake is an in-memory Player for automated tests only.
type Fake struct {
	mu      sync.Mutex
	Loaded  []provider.Stream
	Current *provider.Stream
	Paused  bool
	Closed  bool
	Pos     time.Duration
	ev      chan Event
}

func NewFake() *Fake { return &Fake{ev: make(chan Event, 16)} }

func (f *Fake) Load(s provider.Stream, _ Mode) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Loaded = append(f.Loaded, s)
	f.Current = &s
	f.Pos = 0
	return nil
}
func (f *Fake) SetPause(p bool) error { f.mu.Lock(); f.Paused = p; f.mu.Unlock(); return nil }
func (f *Fake) Stop() error           { f.mu.Lock(); f.Current = nil; f.mu.Unlock(); return nil }
func (f *Fake) Stats() Stats {
	f.mu.Lock()
	defer f.mu.Unlock()
	return Stats{Position: f.Pos, PositionOK: f.Current != nil, Hwdec: "fake", Paused: f.Paused}
}
func (f *Fake) Events() <-chan Event { return f.ev }
func (f *Fake) Close() error {
	f.mu.Lock()
	f.Closed = true
	f.Current = nil
	f.mu.Unlock()
	return nil
}
func (f *Fake) Emit(e Event) { f.ev <- e }
func (f *Fake) Snapshot() (cur *provider.Stream, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.Current, len(f.Loaded)
}
