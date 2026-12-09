//go:build windows

package media

// libmpv binding via the documented C client API (mpv/client.h), loaded at
// runtime with LoadLibrary so the app starts (and the management screen
// works) even when libmpv-2.dll is missing. No cgo required.

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"github.com/ammarnabileg/nvr/internal/provider"
)

var (
	dllPath        = mpvPath()
	dll            = syscall.NewLazyDLL(dllPath)
	pCreate        = dll.NewProc("mpv_create")
	pInitialize    = dll.NewProc("mpv_initialize")
	pSetOptStr     = dll.NewProc("mpv_set_option_string")
	pSetPropStr    = dll.NewProc("mpv_set_property_string")
	pGetPropStr    = dll.NewProc("mpv_get_property_string")
	pCommand       = dll.NewProc("mpv_command")
	pFree          = dll.NewProc("mpv_free")
	pWaitEvent     = dll.NewProc("mpv_wait_event")
	pWakeup        = dll.NewProc("mpv_wakeup")
	pTermDestroy   = dll.NewProc("mpv_terminate_destroy")
	pErrorString   = dll.NewProc("mpv_error_string")
	pClientVersion = dll.NewProc("mpv_client_api_version")
)

// mpvPath loads libmpv by absolute path next to the executable: predictable
// (no PATH / current-directory search) and safe against DLL planting.
func mpvPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "libmpv-2.dll"
	}
	return filepath.Join(filepath.Dir(exe), "libmpv-2.dll")
}

// Available reports whether libmpv-2.dll could be loaded.
func Available() error {
	if err := dll.Load(); err != nil {
		if _, serr := os.Stat(dllPath); serr != nil {
			return provider.Errorf(provider.KindNativeMissing, err, "file not found: %s", dllPath)
		}
		// file exists but Windows refused it: wrong architecture or a missing dependency
		return provider.Errorf(provider.KindNativeMissing, err, "file exists but cannot be loaded (must be x64, non-v3 build): %s", dllPath)
	}
	return pClientVersion.Find()
}

// HWDec selects the decoder policy. "auto-safe" lets mpv pick d3d11va/dxva2
// and fall back to software; the actual one is reported via Stats().Hwdec.
var HWDec = "d3d11va"

// swOnly flips to true the first time a player ends up decoding in software
// although hardware was requested: every later player then skips the
// hardware probe. Field log (server without GPU): each stream start tried
// dxva2 ("Could not create the surfaces") then CUDA ("Cannot load
// nvcuda.dll") before falling back, garbling the first frames every time.
var swOnly atomic.Bool

// EffectiveHWDec is what new players will use.
func EffectiveHWDec() string {
	if swOnly.Load() {
		return "no"
	}
	return HWDec
}

type mpv struct {
	h       uintptr
	mu      sync.Mutex
	events  chan Event
	done    chan struct{}
	closing atomic.Bool

	stalls       int // under mu: buffering episodes since Load
	wasBuffering bool
}

func NewMPV(window uintptr) (Player, error) {
	if err := Available(); err != nil {
		return nil, err
	}
	h, _, _ := pCreate.Call()
	if h == 0 {
		return nil, errors.New("mpv_create failed")
	}
	m := &mpv{h: h, events: make(chan Event, 8), done: make(chan struct{})}
	opts := [][2]string{
		{"wid", strconv.FormatUint(uint64(window), 10)},
		{"vo", "gpu"},
		{"hwdec", EffectiveHWDec()},
		{"msg-level", "all=error,ffmpeg=fatal"},
		{"idle", "yes"},
		{"keep-open", "no"},
		{"osc", "no"},
		{"input-default-bindings", "no"},
		{"input-vo-keyboard", "no"},
		{"terminal", "no"},
		{"aid", "no"}, // monitoring wall: no audio
		{"cache-on-disk", "no"},
		{"network-timeout", "10"},
		{"keepaspect", "yes"},
		// Many small tiles: cheap scalers, no debanding/dithering. Matters a
		// lot on machines without a GPU (D3D11 falls back to WARP = CPU).
		{"profile", "fast"},
		// Each tile is its own decoder: cap threads so 16-64 instances do not
		// oversubscribe the CPU when decoding in software.
		{"vd-lavc-threads", "2"},
	}
	for _, o := range opts {
		if err := m.setOpt(o[0], o[1]); err != nil {
			m.destroy()
			return nil, err
		}
	}
	if r, _, _ := pInitialize.Call(h); int32(r) < 0 {
		m.destroy()
		return nil, fmt.Errorf("mpv_initialize: %s", errStr(int32(r)))
	}
	go m.loop()
	return m, nil
}

func cstr(s string) *byte { b, _ := syscall.BytePtrFromString(s); return b }

func errStr(code int32) string {
	p, _, _ := pErrorString.Call(uintptr(code))
	return goStr(p)
}

func goStr(p uintptr) string {
	if p == 0 {
		return ""
	}
	var b []byte
	for i := uintptr(0); ; i++ {
		c := *(*byte)(cptr(p + i)) // C string owned by mpv
		if c == 0 {
			break
		}
		b = append(b, c)
	}
	return string(b)
}

func (m *mpv) setOpt(k, v string) error {
	r, _, _ := pSetOptStr.Call(m.h, uintptr(unsafe.Pointer(cstr(k))), uintptr(unsafe.Pointer(cstr(v))))
	if int32(r) < 0 {
		return fmt.Errorf("mpv option %s: %s", k, errStr(int32(r)))
	}
	return nil
}

func (m *mpv) setProp(k, v string) error {
	r, _, _ := pSetPropStr.Call(m.h, uintptr(unsafe.Pointer(cstr(k))), uintptr(unsafe.Pointer(cstr(v))))
	if int32(r) < 0 {
		return fmt.Errorf("mpv property %s: %s", k, errStr(int32(r)))
	}
	return nil
}

func (m *mpv) prop(k string) string {
	p, _, _ := pGetPropStr.Call(m.h, uintptr(unsafe.Pointer(cstr(k))))
	if p == 0 {
		return ""
	}
	s := goStr(p)
	pFree.Call(p)
	return s
}

func (m *mpv) command(args ...string) error {
	ptrs := make([]*byte, len(args)+1)
	for i, a := range args {
		ptrs[i] = cstr(a)
	}
	r, _, _ := pCommand.Call(m.h, uintptr(unsafe.Pointer(&ptrs[0])))
	if int32(r) < 0 {
		return fmt.Errorf("mpv %s: %s", args[0], errStr(int32(r)))
	}
	return nil
}

func (m *mpv) Load(s provider.Stream, mode Mode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.h == 0 {
		return errors.New("player closed")
	}
	if mode == ModeLive {
		// NOT profile=low-latency: it zeroes the probe time and H.265
		// streams then failed with "Could not find codec parameters ...
		// unspecified size" (field log), which caused reconnect loops.
		// A small RAM buffer (≈1 s) absorbs network/NVR jitter; with no
		// buffer at all every late packet became a visible freeze.
		_ = m.setProp("cache", "yes")
		_ = m.setProp("cache-secs", "1")
		_ = m.setProp("demuxer-readahead-secs", "1")
		_ = m.setProp("demuxer-max-bytes", "8MiB")
		_ = m.setProp("demuxer-lavf-analyzeduration", "1")
	} else {
		_ = m.setProp("cache", "yes")
		_ = m.setProp("cache-secs", "4")
		_ = m.setProp("demuxer-readahead-secs", "4")
		_ = m.setProp("demuxer-max-bytes", "32MiB") // RAM only (cache-on-disk=no)
		_ = m.setProp("demuxer-max-back-bytes", "8MiB")
	}
	m.stalls, m.wasBuffering = 0, false
	_ = m.setProp("pause", "no")
	lav := "rtsp_transport=tcp"
	if t := s.Options["rtsp-transport"]; t != "" {
		lav = "rtsp_transport=" + t
	}
	_ = m.setProp("demuxer-lavf-o", lav)
	// URL carries credentials: never logged here.
	return m.command("loadfile", s.URL, "replace")
}

func (m *mpv) SetPause(p bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.h == 0 {
		return nil
	}
	v := "no"
	if p {
		v = "yes"
	}
	return m.setProp("pause", v)
}

func (m *mpv) SetAudio(on bool, volume int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.h == 0 {
		return nil
	}
	if !on {
		return m.setProp("aid", "no")
	}
	volume = max(0, min(100, volume))
	_ = m.setProp("volume", strconv.Itoa(volume))
	_ = m.setProp("mute", "no")
	return m.setProp("aid", "auto")
}

func (m *mpv) SetDigitalZoom(zoom, panX, panY float64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.h == 0 {
		return nil
	}
	if zoom < 1 {
		zoom = 1
	}
	zoom = min(zoom, 8)
	lim := 0.5 - 0.5/zoom // keep the visible window inside the picture
	panX, panY = max(-lim, min(lim, panX)), max(-lim, min(lim, panY))
	// mpv: video-zoom is log2; video-pan moves the picture by a fraction of
	// the scaled (zoomed) video size, so centring on point p means -p
	_ = m.setProp("video-pan-x", strconv.FormatFloat(-panX, 'f', 4, 64))
	_ = m.setProp("video-pan-y", strconv.FormatFloat(-panY, 'f', 4, 64))
	return m.setProp("video-zoom", strconv.FormatFloat(math.Log2(zoom), 'f', 4, 64))
}

func (m *mpv) Snapshot(path string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.h == 0 {
		return errors.New("player closed")
	}
	_ = m.setProp("screenshot-format", "jpg")
	_ = m.setProp("screenshot-jpeg-quality", "92")
	return m.command("screenshot-to-file", path, "video")
}

func (m *mpv) Stop() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.h == 0 {
		return nil
	}
	return m.command("stop")
}

func (m *mpv) Stats() Stats {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.h == 0 {
		return Stats{}
	}
	var st Stats
	if v := m.prop("playback-time"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			st.Position, st.PositionOK = time.Duration(f*float64(time.Second)), true
		}
	}
	st.Hwdec = m.prop("hwdec-current")
	st.Codec = m.prop("video-codec")
	st.Width, _ = strconv.Atoi(m.prop("width"))
	st.Height, _ = strconv.Atoi(m.prop("height"))
	st.FPS, _ = strconv.ParseFloat(m.prop("estimated-vf-fps"), 64)
	st.Paused = m.prop("pause") == "yes"
	st.DecoderDrops, _ = strconv.Atoi(m.prop("decoder-frame-drop-count"))
	st.VODrops, _ = strconv.Atoi(m.prop("frame-drop-count"))
	if d, err := strconv.Atoi(m.prop("vo-delayed-frame-count")); err == nil {
		st.VODrops += d
	}
	st.CacheSecs, _ = strconv.ParseFloat(m.prop("demuxer-cache-duration"), 64)
	if br, err := strconv.ParseFloat(m.prop("video-bitrate"), 64); err == nil {
		st.BitrateKbps = br / 1000
	}
	st.Buffering = m.prop("paused-for-cache") == "yes"
	st.Stalls = m.stalls
	return st
}

func (m *mpv) Events() <-chan Event { return m.events }

// mpv_event / mpv_event_end_file layouts from client.h.
type mpvEvent struct {
	ID            int32
	Error         int32
	ReplyUserdata uint64
	Data          uintptr
}
type mpvEndFile struct {
	Reason int32
	Error  int32
}

const (
	evShutdown        = 1
	evEndFile         = 7
	evPlaybackRestart = 21
	endReasonError    = 4
)

func (m *mpv) loop() {
	h := m.h
	defer close(m.done)
	// The event loop owns mpv_terminate_destroy so it never races mpv_wait_event.
	// The handle is invalidated under the lock FIRST: mpv can also shut down
	// on its own (e.g. its window was destroyed), and any later Stop/Load/Stats
	// must then see h==0 instead of calling into freed memory (field crash
	// 0xc0000005 in mpv_command from Stop during app shutdown).
	defer func() {
		m.mu.Lock()
		m.h = 0
		m.mu.Unlock()
		m.emit(Event{Kind: EventEnded, Err: "player shut down"})
		pTermDestroy.Call(h) // releases decoder, GPU context and sockets
	}()
	timeout := 0.5
	for !m.closing.Load() {
		p, _, _ := pWaitEvent.Call(h, uintptr(*(*uint64)(unsafe.Pointer(&timeout))))
		m.sampleBuffering()
		if p == 0 {
			continue
		}
		ev := (*mpvEvent)(cptr(p))
		switch ev.ID {
		case evShutdown:
			return // deferred cleanup invalidates m.h before destroying
		case evPlaybackRestart:
			if HWDec != "no" && !swOnly.Load() {
				m.mu.Lock()
				cur := ""
				if m.h != 0 {
					cur = m.prop("hwdec-current")
				}
				m.mu.Unlock()
				if cur == "no" {
					swOnly.Store(true) // no usable GPU decoder on this machine
				}
			}
			m.emit(Event{Kind: EventPlaying})
		case evEndFile:
			if ev.Data != 0 {
				ef := (*mpvEndFile)(cptr(ev.Data))
				if ef.Reason == endReasonError {
					m.emit(Event{Kind: EventEnded, Err: errStr(ef.Error)})
				} else if ef.Reason == 0 { // EOF
					m.emit(Event{Kind: EventEnded})
				}
			}
		}
	}
}

// sampleBuffering counts buffering episodes (≤1 s resolution: the event
// loop wakes at least once a second).
func (m *mpv) sampleBuffering() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.h == 0 {
		return
	}
	b := m.prop("paused-for-cache") == "yes"
	if b && !m.wasBuffering {
		m.stalls++
	}
	m.wasBuffering = b
}

func (m *mpv) emit(e Event) {
	select {
	case m.events <- e:
	default:
	}
}

func (m *mpv) destroy() {
	if m.h != 0 {
		pTermDestroy.Call(m.h)
		m.h = 0
	}
}

func (m *mpv) Close() error {
	m.mu.Lock()
	h := m.h
	m.h = 0
	if h != 0 {
		// wake the loop while still holding the lock: the loop's cleanup
		// takes the same lock before destroying, so h is valid here.
		m.closing.Store(true)
		pWakeup.Call(h)
	}
	m.mu.Unlock()
	<-m.done
	return nil
}

// cptr converts an address of C-owned (non-Go) memory returned by libmpv.
func cptr(p uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(&p)) }
