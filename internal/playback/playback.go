// Package playback coordinates up to 8 remote-playback lanes (possibly on
// different NVRs) against one shared timeline cursor.
//
// Sync model: a master clock (operator cursor) drives every lane. Each lane
// opens its own NVR session at the master time. Drift is measured as
// (stream start + engine playback position) - master time; this is only as
// accurate as the engine position (RTSP+mpv: relative, ~frame-interval
// granularity, and unaware of gaps the NVR skips). It is NOT frame-accurate.
package playback

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/ammarnabileg/nvr/internal/diag"
	"github.com/ammarnabileg/nvr/internal/live"
	"github.com/ammarnabileg/nvr/internal/media"
	"github.com/ammarnabileg/nvr/internal/provider"
)

const MaxLanes = 8

type LaneState int

const (
	Loading LaneState = iota
	Playing
	Gap          // no recording at cursor, NextStart is known
	NoRecording  // nothing at or after cursor in the searched range
	Offline      // device unreachable
	NoPermission // account lacks remote playback / search permission
	SessionLimit // NVR refused more sessions
	Error
)

func (s LaneState) String() string {
	return [...]string{"جارٍ التحميل", "تشغيل", "فجوة", "لا يوجد تسجيل", "الجهاز غير متصل",
		"صلاحية غير كافية", "تم بلوغ حد الجلسات", "خطأ"}[s]
}

func stateFor(err error) LaneState {
	switch provider.KindOf(err) {
	case provider.KindOffline:
		return Offline
	case provider.KindAuth, provider.KindPermission:
		return NoPermission
	case provider.KindSessionLimit:
		return SessionLimit
	case provider.KindNoRecording:
		return NoRecording
	}
	return Error
}

type LaneSpec struct {
	CameraID string
	Player   media.Player
}

type LaneView struct {
	CameraID  string
	State     LaneState
	Err       error
	Segments  []provider.Segment
	NextStart time.Time
	Drift     time.Duration
	DriftOK   bool
}

type Options struct {
	Now            func() time.Time // injectable for tests
	SeekDebounce   time.Duration    // default 200ms
	DriftTolerance time.Duration    // default 5s; beyond this a lane is re-seeked
	DriftGrace     time.Duration    // default 10s after a (re)load before drift is judged
	ReseekCooldown time.Duration    // default 30s between drift re-seeks of one lane
	Logf           func(format string, a ...any)
	OpenTimeout    time.Duration    // default 15s
	SearchTimeout  time.Duration    // default 60s (NVR search can be slow)
	OnChange       func()
}

type lane struct {
	spec  LaneSpec
	tg    live.Target
	segs  []provider.Segment
	view  LaneView
	reqs  chan request // size 1, newest wins
	gen   uint64       // latest request generation (guarded by c.mu)
	start time.Time    // UTC start of the stream currently loaded
	diag  uint64
	dead  bool // search failed; lane keeps its error state

	loadedAt   time.Time // wall time of the last successful Load
	lastReseek time.Time
}

type request struct {
	at   time.Time
	gen  uint64
	stop bool
}

type Coordinator struct {
	resolve live.Resolver
	diag    *diag.Registry
	opt     Options

	mu       sync.Mutex
	lanes    []*lane
	playing  bool
	anchor   time.Time // master time at wallRef
	wallRef  time.Time
	from, to time.Time
	debounce *time.Timer
	pending  time.Time

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func New(r live.Resolver, d *diag.Registry, opt Options) *Coordinator {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.SeekDebounce <= 0 {
		opt.SeekDebounce = 200 * time.Millisecond
	}
	if opt.DriftTolerance <= 0 {
		opt.DriftTolerance = 5 * time.Second
	}
	if opt.DriftGrace <= 0 {
		opt.DriftGrace = 10 * time.Second
	}
	if opt.ReseekCooldown <= 0 {
		opt.ReseekCooldown = 30 * time.Second
	}
	if opt.Logf == nil {
		opt.Logf = func(string, ...any) {}
	}
	if opt.OpenTimeout <= 0 {
		opt.OpenTimeout = 15 * time.Second
	}
	if opt.SearchTimeout <= 0 {
		opt.SearchTimeout = 60 * time.Second
	}
	if opt.OnChange == nil {
		opt.OnChange = func() {}
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Coordinator{resolve: r, diag: d, opt: opt, ctx: ctx, cancel: cancel}
}

// Load replaces the lanes and searches recordings in [from,to) for each,
// concurrently. A failing lane does not block the others.
func (c *Coordinator) Load(specs []LaneSpec, from, to time.Time) error {
	if len(specs) > MaxLanes {
		return errors.New("at most 8 cameras in playback")
	}
	c.stopLanes()
	c.mu.Lock()
	c.from, c.to = from.UTC(), to.UTC()
	c.lanes = nil
	for _, s := range specs {
		l := &lane{spec: s, reqs: make(chan request, 1), view: LaneView{CameraID: s.CameraID, State: Loading}}
		c.lanes = append(c.lanes, l)
	}
	lanes := append([]*lane(nil), c.lanes...)
	ctx := c.ctx
	c.mu.Unlock()

	var wg sync.WaitGroup
	for _, l := range lanes {
		wg.Add(1)
		go func(l *lane) {
			defer wg.Done()
			tg, err := c.resolve(l.spec.CameraID)
			var segs []provider.Segment
			if err == nil {
				sctx, cancel := context.WithTimeout(ctx, c.opt.SearchTimeout)
				segs, err = tg.Provider.SearchRecordings(sctx, tg.Config, tg.Channel, from, to)
				cancel()
			}
			c.mu.Lock()
			l.tg, l.segs = tg, segs
			l.view.Segments = segs
			if err != nil {
				l.view.State, l.view.Err, l.dead = stateFor(err), err, true
				if tg.DeviceID != "" {
					c.diag.Failed(tg.DeviceID, err, provider.KindOf(err) == provider.KindOffline)
				}
			} else {
				c.wg.Add(1)
				go c.worker(ctx, l)
			}
			c.mu.Unlock()
		}(l)
	}
	wg.Wait()
	c.opt.OnChange()
	return nil
}

// Now is the shared cursor.
func (c *Coordinator) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nowLocked()
}

func (c *Coordinator) nowLocked() time.Time {
	if c.playing {
		return c.anchor.Add(c.opt.Now().Sub(c.wallRef))
	}
	return c.anchor
}

// Seek is debounced: rapid scrubbing executes only the last position.
func (c *Coordinator) Seek(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pending = t.UTC()
	c.anchor, c.wallRef = c.pending, c.opt.Now()
	if c.debounce != nil {
		c.debounce.Stop()
	}
	c.debounce = time.AfterFunc(c.opt.SeekDebounce, func() { c.SeekNow(c.pendingTime()) })
}

func (c *Coordinator) pendingTime() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pending
}

// SeekNow applies a seek immediately to every lane.
func (c *Coordinator) SeekNow(t time.Time) {
	c.mu.Lock()
	c.anchor, c.wallRef = t.UTC(), c.opt.Now()
	for _, l := range c.lanes {
		c.routeLocked(l, t.UTC())
	}
	c.mu.Unlock()
	c.opt.OnChange()
}

// routeLocked decides between opening, waiting in a gap, or stopping.
func (c *Coordinator) routeLocked(l *lane, t time.Time) {
	if l.dead {
		return
	}
	inside, next := provider.Locate(l.segs, t)
	switch {
	case inside:
		l.view.State, l.view.Err = Loading, nil
		c.sendLocked(l, request{at: t})
	case !next.IsZero():
		l.view.State, l.view.NextStart, l.view.Err = Gap, next, nil
		c.sendLocked(l, request{stop: true})
	default:
		l.view.State, l.view.Err = NoRecording, nil
		c.sendLocked(l, request{stop: true})
	}
}

func (c *Coordinator) sendLocked(l *lane, r request) {
	l.gen++
	r.gen = l.gen
	select {
	case <-l.reqs: // drop the older, not yet executed request
	default:
	}
	l.reqs <- r
}

func (c *Coordinator) Play() {
	c.mu.Lock()
	c.anchor, c.wallRef = c.nowLocked(), c.opt.Now()
	c.playing = true
	for _, l := range c.lanes {
		if l.view.State == Playing {
			_ = l.spec.Player.SetPause(false)
		}
	}
	c.mu.Unlock()
	c.Tick()
}

func (c *Coordinator) Pause() {
	c.mu.Lock()
	c.anchor = c.nowLocked()
	c.playing = false
	for _, l := range c.lanes {
		_ = l.spec.Player.SetPause(true)
	}
	c.mu.Unlock()
	c.opt.OnChange()
}

func (c *Coordinator) Playing() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.playing }

// Tick must be called periodically (UI timer, ~250-500ms). It resumes lanes
// whose gap has been reached, parks lanes that ran past their recording and
// corrects drift.
func (c *Coordinator) Tick() {
	c.mu.Lock()
	now := c.nowLocked()
	for _, l := range c.lanes {
		switch l.view.State {
		case Gap:
			if !now.Before(l.view.NextStart) {
				c.routeLocked(l, now)
			}
		case Playing:
			inside, _ := provider.Locate(l.segs, now)
			if !inside {
				c.routeLocked(l, now)
				continue
			}
			st := l.spec.Player.Stats()
			wall := c.opt.Now()
			// Position is only trusted once the stream has settled, and only
			// when it is plausible (some RTSP servers start timestamps at an
			// arbitrary origin; then drift is simply not measurable).
			if st.PositionOK && !l.start.IsZero() && wall.Sub(l.loadedAt) >= c.opt.DriftGrace &&
				st.Position >= 0 && st.Position < 12*time.Hour {
				l.view.Drift = l.start.Add(st.Position).Sub(now)
				l.view.DriftOK = true
				if c.playing && (l.view.Drift > c.opt.DriftTolerance || l.view.Drift < -c.opt.DriftTolerance) &&
					wall.Sub(l.lastReseek) >= c.opt.ReseekCooldown {
					c.opt.Logf("playback: lane %s drift %s > %s, re-seeking", l.spec.CameraID, l.view.Drift.Round(time.Millisecond), c.opt.DriftTolerance)
					l.lastReseek = wall
					c.routeLocked(l, now)
				}
			}
		}
	}
	c.mu.Unlock()
	c.opt.OnChange()
}

func (c *Coordinator) Lanes() []LaneView {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]LaneView, len(c.lanes))
	for i, l := range c.lanes {
		out[i] = l.view
	}
	return out
}

func (c *Coordinator) current(l *lane, gen uint64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return l.gen == gen
}

// worker owns the lane's NVR session; it is the only goroutine touching it.
func (c *Coordinator) worker(wctx context.Context, l *lane) {
	defer c.wg.Done()
	var sess provider.PlaybackSession
	closeSess := func() {
		if sess != nil {
			_ = l.spec.Player.Stop()
			sess.Close()
			sess = nil
			c.diag.Closed(l.diag)
		}
	}
	defer closeSess()
	for {
		var r request
		select {
		case <-wctx.Done():
			return
		case r = <-l.reqs:
		case ev := <-l.spec.Player.Events():
			if ev.Kind == media.EventPlaying {
				continue
			}
			// stream dropped: re-route at the current cursor
			c.opt.Logf("playback: lane %s stream ended (%q), reopening", l.spec.CameraID, ev.Err)
			closeSess()
			c.mu.Lock()
			if l.view.State == Playing {
				l.view.State, l.view.Err = Offline, errors.New(ev.Err)
				c.routeLocked(l, c.nowLocked())
			}
			c.mu.Unlock()
			select {
			case <-wctx.Done():
				return
			case <-time.After(time.Second): // gentle retry pacing
			}
			continue
		}
		if r.stop {
			closeSess()
			continue
		}
		start := time.Now()
		ctx, cancel := context.WithTimeout(wctx, c.opt.OpenTimeout)
		var s provider.Stream
		var err error
		if sess == nil {
			var ns provider.PlaybackSession
			ns, err = l.tg.Provider.OpenPlayback(ctx, l.tg.Config, l.tg.Channel, r.at)
			if err == nil {
				sess, s = ns, ns.Stream()
				l.diag = c.diag.Opened(l.tg.DeviceID, l.spec.CameraID, diag.Playback, time.Since(start))
			}
		} else {
			s, err = sess.SeekTo(ctx, r.at)
		}
		cancel()
		if wctx.Err() != nil {
			return
		}
		if !c.current(l, r.gen) {
			continue // a newer request arrived; its result is the one that counts
		}
		c.mu.Lock()
		if l.gen != r.gen {
			c.mu.Unlock()
			continue
		}
		if err != nil {
			l.view.State, l.view.Err = stateFor(err), err
			c.diag.Failed(l.tg.DeviceID, err, provider.KindOf(err) == provider.KindOffline)
			c.mu.Unlock()
			c.opt.OnChange()
			continue
		}
		drain(l.spec.Player.Events())
		if err := l.spec.Player.Load(s, media.ModePlayback); err != nil {
			l.view.State, l.view.Err = Error, err
		} else {
			l.start = s.StartUTC
			if l.start.IsZero() {
				l.start = r.at
			}
			l.view.State, l.view.Err, l.view.DriftOK = Playing, nil, false
			l.loadedAt = c.opt.Now()
			_ = l.spec.Player.SetPause(!c.playing)
		}
		c.mu.Unlock()
		c.opt.OnChange()
	}
}

func (c *Coordinator) stopLanes() {
	c.mu.Lock()
	cancel := c.cancel
	c.mu.Unlock()
	cancel()
	c.wg.Wait()
	c.mu.Lock()
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.mu.Unlock()
}

// Close cancels searches/seeks and releases every playback session.
func (c *Coordinator) Close() {
	c.mu.Lock()
	if c.debounce != nil {
		c.debounce.Stop()
	}
	cancel := c.cancel
	c.mu.Unlock()
	cancel()
	c.wg.Wait()
}

func drain(ch <-chan media.Event) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}
