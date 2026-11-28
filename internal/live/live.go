// Package live manages live-view sessions for the tile grid: bounded opens per
// NVR, stale-request suppression, reuse on group switch, retry with backoff.
package live

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/ammarnabileg/nvr/internal/diag"
	"github.com/ammarnabileg/nvr/internal/media"
	"github.com/ammarnabileg/nvr/internal/provider"
)

type Target struct {
	DeviceID string
	Provider provider.Provider
	Config   provider.DeviceConfig
	Channel  provider.Channel
}

type Resolver func(cameraID string) (Target, error)

type State int

const (
	Idle State = iota
	Connecting
	Playing
	Retrying
	Failed
)

type TileStatus struct {
	Tile     int
	CameraID string
	State    State
	Err      error
	Attempt  int
}

type Options struct {
	PerDeviceConcurrency int           // simultaneous opens per NVR (default 4)
	OpenTimeout          time.Duration // default 10s
	MaxBackoff           time.Duration // default 30s
	OnStatus             func(TileStatus)
}

type tile struct {
	player   media.Player
	cameraID string
	quality  provider.Quality
	gen      uint64
	cancel   context.CancelFunc
	active   bool
}

type Manager struct {
	resolve Resolver
	diag    *diag.Registry
	opt     Options

	mu     sync.Mutex
	sems   map[string]chan struct{}
	tiles  map[int]*tile
	wg     sync.WaitGroup
	closed bool
}

func New(r Resolver, d *diag.Registry, opt Options) *Manager {
	if opt.PerDeviceConcurrency <= 0 {
		opt.PerDeviceConcurrency = 4
	}
	if opt.OpenTimeout <= 0 {
		opt.OpenTimeout = 10 * time.Second
	}
	if opt.MaxBackoff <= 0 {
		opt.MaxBackoff = 30 * time.Second
	}
	if opt.OnStatus == nil {
		opt.OnStatus = func(TileStatus) {}
	}
	return &Manager{resolve: r, diag: d, opt: opt, sems: map[string]chan struct{}{}, tiles: map[int]*tile{}}
}

// Bind attaches a player (native surface) to a tile index.
func (m *Manager) Bind(idx int, p media.Player) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.tiles[idx]
	if t == nil {
		t = &tile{}
		m.tiles[idx] = t
	}
	t.player = p
}

// Assign shows cameraID in tile idx. If the tile already shows that camera at
// that quality the running session is kept.
func (m *Manager) Assign(idx int, cameraID string, q provider.Quality) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	t := m.tiles[idx]
	if t == nil || t.player == nil {
		return
	}
	if t.active && t.cameraID == cameraID && t.quality == q {
		return
	}
	m.stopLocked(t)
	if cameraID == "" {
		_ = t.player.Stop() // under lock: no stale Load can follow

		m.opt.OnStatus(TileStatus{Tile: idx, State: Idle})
		return
	}
	t.cameraID, t.quality, t.active = cameraID, q, true
	ctx, cancel := context.WithCancel(context.Background())
	t.cancel = cancel
	gen := t.gen
	m.wg.Add(1)
	go m.run(ctx, idx, t, gen, cameraID, q)
}

// Apply sets the whole grid; tiles >= n or not in assign are cleared.
func (m *Manager) Apply(assign map[int]string, n int, q provider.Quality) {
	m.mu.Lock()
	var idxs []int
	for i := range m.tiles {
		idxs = append(idxs, i)
	}
	m.mu.Unlock()
	for _, i := range idxs {
		cam := ""
		if i < n {
			cam = assign[i]
		}
		m.Assign(i, cam, q)
	}
}

// SetQuality re-opens a tile at another quality (zoom in: Main, out: Sub).
func (m *Manager) SetQuality(idx int, q provider.Quality) {
	m.mu.Lock()
	t := m.tiles[idx]
	cam := ""
	if t != nil {
		cam = t.cameraID
	}
	m.mu.Unlock()
	if cam != "" {
		m.Assign(idx, cam, q)
	}
}

func (m *Manager) Clear(idx int) { m.Assign(idx, "", provider.SubStream) }

func (m *Manager) stopLocked(t *tile) {
	t.gen++ // any in-flight open for the old generation becomes stale
	if t.cancel != nil {
		t.cancel()
		t.cancel = nil
	}
	t.active = false
	t.cameraID = ""
}

// Close stops every tile and waits for all sessions to be released.
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	for _, t := range m.tiles {
		m.stopLocked(t)
	}
	m.mu.Unlock()
	m.wg.Wait()
}

func (m *Manager) sem(dev string) chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sems[dev]
	if s == nil {
		s = make(chan struct{}, m.opt.PerDeviceConcurrency)
		m.sems[dev] = s
	}
	return s
}

func (m *Manager) current(t *tile, gen uint64) bool {
	return t.gen == gen // caller holds m.mu
}

func retryable(err error) bool {
	switch provider.KindOf(err) {
	case provider.KindAuth, provider.KindPermission, provider.KindNotSupported, provider.KindNativeMissing:
		return false
	}
	return true
}

func (m *Manager) run(ctx context.Context, idx int, t *tile, gen uint64, cam string, q provider.Quality) {
	defer m.wg.Done()
	status := func(s State, err error, attempt int) {
		m.mu.Lock()
		ok := m.current(t, gen)
		m.mu.Unlock()
		if ok {
			m.opt.OnStatus(TileStatus{Tile: idx, CameraID: cam, State: s, Err: err, Attempt: attempt})
		}
	}
	backoff := time.Second
	for attempt := 1; ; attempt++ {
		status(Connecting, nil, attempt)
		err := m.once(ctx, t, gen, cam, q, func() { status(Playing, nil, attempt); backoff = time.Second })
		if ctx.Err() != nil {
			return
		}
		if !retryable(err) {
			status(Failed, err, attempt)
			return
		}
		status(Retrying, err, attempt)
		wait := backoff
		if provider.KindOf(err) == provider.KindSessionLimit {
			wait *= 2
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		if backoff *= 2; backoff > m.opt.MaxBackoff {
			backoff = m.opt.MaxBackoff
		}
	}
}

var errStreamEnded = errors.New("stream ended")

// once opens and plays until the stream ends or ctx is cancelled.
func (m *Manager) once(ctx context.Context, t *tile, gen uint64, cam string, q provider.Quality, playing func()) error {
	tg, err := m.resolve(cam)
	if err != nil {
		return err
	}
	sem := m.sem(tg.DeviceID)
	select {
	case sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	start := time.Now()
	octx, cancel := context.WithTimeout(ctx, m.opt.OpenTimeout)
	sess, err := tg.Provider.OpenLive(octx, tg.Config, tg.Channel, q)
	cancel()
	if err != nil {
		<-sem
		if ctx.Err() == nil {
			m.diag.Failed(tg.DeviceID, err, provider.KindOf(err) == provider.KindOffline)
		}
		return err
	}
	// Stale check + load under the lock: a reassigned tile can never show
	// the old camera, because the newer Assign bumps gen under the same lock.
	m.mu.Lock()
	if !m.current(t, gen) || ctx.Err() != nil {
		m.mu.Unlock()
		<-sem
		sess.Close()
		return context.Canceled
	}
	p := t.player
	drain(p.Events())
	err = p.Load(sess.Stream(), media.ModeLive)
	m.mu.Unlock()
	<-sem
	if err != nil {
		sess.Close()
		return provider.Errorf(provider.KindUnknown, err, "media load")
	}
	id := m.diag.Opened(tg.DeviceID, cam, diag.Live, time.Since(start))
	defer func() {
		m.mu.Lock()
		if m.current(t, gen) || m.closed {
			_ = p.Stop()
		}
		m.mu.Unlock()
		sess.Close()
		m.diag.Closed(id)
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev := <-p.Events():
			switch ev.Kind {
			case media.EventPlaying:
				st := p.Stats()
				m.diag.SetDecoder(id, st.Hwdec, st.Codec)
				playing()
			case media.EventEnded:
				e := errStreamEnded
				if ev.Err != "" {
					e = errors.New(ev.Err)
				}
				// mpv does not expose the RTSP status code: treat as offline/retry.
				m.diag.Failed(tg.DeviceID, e, false)
				return provider.Errorf(provider.KindOffline, e, "live stream")
			}
		}
	}
}

func drain(c <-chan media.Event) {
	for {
		select {
		case <-c:
		default:
			return
		}
	}
}

// Unbind stops the tile and detaches its player so the caller can Close it
// (releasing decoder/GPU resources when the grid shrinks).
func (m *Manager) Unbind(idx int) media.Player {
	m.Clear(idx)
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.tiles[idx]
	if t == nil {
		return nil
	}
	p := t.player
	delete(m.tiles, idx)
	return p
}
