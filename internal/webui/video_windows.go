//go:build windows

package webui

import (
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/lxn/win"

	"github.com/ammarnabileg/nvr/internal/media"
)

// videoLayer shows libmpv video over the tiles the page lays out.
//
// Field test: with video windows as CHILDREN of the main window, the UI
// stopped taking input after each camera was added (and for good at ~15).
// Child windows owned by other threads (libmpv renders on its own threads)
// share one input queue with the parent's thread, so busy, software-decoding
// render threads stalled the UI's input. Now:
//   - video windows are OWNED POPUPS (not children) of the main window, so
//     their threads never join the UI thread's input queue;
//   - they are created and moved by a dedicated OS thread with its own
//     message loop, never by the UI thread;
//   - they are disabled + no-activate, so they never take focus or clicks.
//
// Popups use screen coordinates; the layer follows the main window when it
// moves, and Windows hides owned popups while the owner is minimized.
type videoLayer struct {
	main    win.HWND
	factory media.Factory

	mu     sync.Mutex
	wins   map[string]*vwin
	hidden bool // a modal is open in the page

	tid   uint32
	tasks chan func()
	last  win.RECT
	icon  bool
}

type vwin struct {
	hwnd   win.HWND
	player media.Player
	rect   [4]int // x,y,w,h in physical px, main-window CLIENT coordinates
	show   bool
}

var (
	staticClass, _      = syscall.UTF16PtrFromString("STATIC")
	kernel32            = syscall.NewLazyDLL("kernel32.dll")
	procGetThreadID     = kernel32.NewProc("GetCurrentThreadId")
	user32v             = syscall.NewLazyDLL("user32.dll")
	procPostThreadMsg   = user32v.NewProc("PostThreadMessageW")
	procShowWindowAsync = user32v.NewProc("ShowWindowAsync")
	procIsWindow        = user32v.NewProc("IsWindow")
)

const wmTask = win.WM_APP + 77

func newVideoLayer(main win.HWND, f media.Factory) *videoLayer {
	v := &videoLayer{main: main, factory: f, wins: map[string]*vwin{}, tasks: make(chan func(), 256)}
	ready := make(chan struct{})
	go v.loop(ready)
	<-ready
	go v.follow()
	return v
}

// loop is the video thread: its own message queue, shared with libmpv's
// windows instead of the UI's.
func (v *videoLayer) loop(ready chan struct{}) {
	runtime.LockOSThread()
	id, _, _ := procGetThreadID.Call()
	v.tid = uint32(id)
	var m win.MSG
	win.PeekMessage(&m, 0, 0, 0, win.PM_NOREMOVE) // create the queue
	close(ready)
	for win.GetMessage(&m, 0, 0, 0) > 0 {
		if m.HWnd == 0 && m.Message == wmTask {
			for drained := false; !drained; {
				select {
				case f := <-v.tasks:
					f()
				default:
					drained = true
				}
			}
			continue
		}
		win.TranslateMessage(&m)
		win.DispatchMessage(&m)
	}
}

// do runs f on the video thread and waits.
func (v *videoLayer) do(f func()) {
	done := make(chan struct{})
	v.tasks <- func() { f(); close(done) }
	procPostThreadMsg.Call(uintptr(v.tid), wmTask, 0, 0)
	<-done
}

// follow repositions popups when the main window moves or is restored.
func (v *videoLayer) follow() {
	t := time.NewTicker(120 * time.Millisecond)
	defer t.Stop()
	for range t.C {
		if ok, _, _ := procIsWindow.Call(uintptr(v.main)); ok == 0 {
			return
		}
		var r win.RECT
		win.GetWindowRect(v.main, &r)
		ic := win.IsIconic(v.main)
		v.mu.Lock()
		changed := r != v.last || ic != v.icon
		v.last, v.icon = r, ic
		v.mu.Unlock()
		if changed {
			v.do(func() {
				v.mu.Lock()
				ws := make([]*vwin, 0, len(v.wins))
				for _, w := range v.wins {
					ws = append(ws, w)
				}
				v.mu.Unlock()
				for _, w := range ws {
					v.apply(w)
				}
			})
		}
	}
}

// window returns (creating if needed) the popup for key.
func (v *videoLayer) window(key string) (*vwin, error) {
	var w *vwin
	var err error
	v.do(func() {
		v.mu.Lock()
		defer v.mu.Unlock()
		if w = v.wins[key]; w != nil {
			return
		}
		h := win.CreateWindowEx(win.WS_EX_NOACTIVATE|win.WS_EX_TOOLWINDOW, staticClass, nil,
			win.WS_POPUP|win.WS_CLIPCHILDREN|win.WS_DISABLED,
			0, 0, 1, 1, v.main /* owner */, 0, 0, unsafe.Pointer(nil))
		if h == 0 {
			err = syscall.GetLastError()
			return
		}
		w = &vwin{hwnd: h}
		v.wins[key] = w
	})
	return w, err
}

// attach creates the libmpv player for w (off the UI thread).
func (v *videoLayer) attach(w *vwin) (media.Player, error) {
	v.mu.Lock()
	p := w.player
	v.mu.Unlock()
	if p != nil {
		return p, nil
	}
	p, err := v.factory(uintptr(w.hwnd))
	if err != nil {
		return nil, err
	}
	v.mu.Lock()
	w.player = p
	v.mu.Unlock()
	return p, nil
}

func (v *videoLayer) lookup(key string) *vwin {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.wins[key]
}

// place records the tile rectangle (client coords of the main window).
func (v *videoLayer) place(key string, x, y, w, h int, show bool) {
	vw := v.lookup(key)
	if vw == nil {
		return
	}
	r := [4]int{x, y, w, h}
	v.mu.Lock()
	same := vw.rect == r && vw.show == show
	vw.rect, vw.show = r, show
	v.mu.Unlock()
	if !same {
		v.do(func() { v.apply(vw) })
	}
}

func (v *videoLayer) setShow(key string, show bool) {
	vw := v.lookup(key)
	if vw == nil {
		return
	}
	v.mu.Lock()
	same := vw.show == show
	vw.show = show
	v.mu.Unlock()
	if !same {
		v.do(func() { v.apply(vw) })
	}
}

func (v *videoLayer) setHidden(h bool) {
	v.mu.Lock()
	v.hidden = h
	ws := make([]*vwin, 0, len(v.wins))
	for _, w := range v.wins {
		ws = append(ws, w)
	}
	v.mu.Unlock()
	v.do(func() {
		for _, w := range ws {
			v.apply(w)
		}
	})
}

// apply runs on the video thread. All calls are asynchronous so a busy
// libmpv thread can never block even this thread.
func (v *videoLayer) apply(vw *vwin) {
	v.mu.Lock()
	hidden, icon, r, show := v.hidden, v.icon, vw.rect, vw.show
	v.mu.Unlock()
	if hidden || icon || !show || r[2] <= 0 || r[3] <= 0 {
		procShowWindowAsync.Call(uintptr(vw.hwnd), win.SW_HIDE)
		return
	}
	pt := win.POINT{X: int32(r[0]), Y: int32(r[1])}
	win.ClientToScreen(v.main, &pt)
	win.SetWindowPos(vw.hwnd, 0, pt.X, pt.Y, int32(r[2]), int32(r[3]),
		win.SWP_NOACTIVATE|win.SWP_NOZORDER|win.SWP_SHOWWINDOW|win.SWP_ASYNCWINDOWPOS)
}

// releaseKey closes the player (off any window thread), then destroys the
// popup on the video thread.
func (v *videoLayer) releaseKey(key string) {
	v.mu.Lock()
	w := v.wins[key]
	delete(v.wins, key)
	v.mu.Unlock()
	if w == nil {
		return
	}
	procShowWindowAsync.Call(uintptr(w.hwnd), win.SW_HIDE)
	go func() {
		if w.player != nil {
			w.player.Close()
		}
		v.do(func() { win.DestroyWindow(w.hwnd) })
	}()
}

// players returns key→player for every window that has one (diagnostics).
func (v *videoLayer) players() map[string]media.Player {
	v.mu.Lock()
	defer v.mu.Unlock()
	out := map[string]media.Player{}
	for k, w := range v.wins {
		if w.player != nil {
			out[k] = w.player
		}
	}
	return out
}
