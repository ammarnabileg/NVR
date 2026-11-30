//go:build windows

package webui

import (
	"sync"
	"syscall"
	"unsafe"

	"github.com/lxn/win"

	"github.com/ammarnabileg/nvr/internal/media"
)

// videoLayer owns native child windows placed OVER the WebView2 control, one
// per visible video tile. The HTML lays out the tiles and reports their
// rectangles; frames are rendered by libmpv straight into these windows
// (WebView2 cannot host a native surface inside the page: "airspace").
// All methods run on the UI thread.
type videoLayer struct {
	parent  win.HWND
	factory media.Factory
	mu      sync.Mutex
	wins    map[string]*vwin
	hidden  bool // a modal is open in the page
}

type vwin struct {
	hwnd   win.HWND
	player media.Player
	rect   [4]int // x,y,w,h in physical pixels, parent client coords
	show   bool   // page wants it visible (has video)
}

var staticClass, _ = syscall.UTF16PtrFromString("STATIC")

func newVideoLayer(parent win.HWND, f media.Factory) *videoLayer {
	return &videoLayer{parent: parent, factory: f, wins: map[string]*vwin{}}
}

// get returns (creating if needed) the window and player for key.
func (v *videoLayer) get(key string) (*vwin, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if w := v.wins[key]; w != nil {
		return w, nil
	}
	h := win.CreateWindowEx(0, staticClass, nil,
		win.WS_CHILD|win.WS_CLIPSIBLINGS|win.WS_CLIPCHILDREN,
		0, 0, 1, 1, v.parent, 0, 0, unsafe.Pointer(nil))
	if h == 0 {
		return nil, syscall.GetLastError()
	}
	p, err := v.factory(uintptr(h))
	if err != nil {
		win.DestroyWindow(h)
		return nil, err
	}
	w := &vwin{hwnd: h, player: p}
	v.wins[key] = w
	return w, nil
}

// place moves a window to the tile rectangle reported by the page.
func (v *videoLayer) place(key string, x, y, w, h int, show bool) {
	v.mu.Lock()
	vw := v.wins[key]
	v.mu.Unlock()
	if vw == nil {
		return
	}
	r := [4]int{x, y, w, h}
	if vw.rect == r && vw.show == show {
		return // unchanged: no SetWindowPos (each one makes mpv resize/redraw)
	}
	vw.rect = r
	vw.show = show
	v.apply(vw)
}

func (v *videoLayer) apply(vw *vwin) {
	if v.hidden || !vw.show || vw.rect[2] <= 0 || vw.rect[3] <= 0 {
		win.ShowWindow(vw.hwnd, win.SW_HIDE)
		return
	}
	win.SetWindowPos(vw.hwnd, win.HWND_TOP, int32(vw.rect[0]), int32(vw.rect[1]), int32(vw.rect[2]), int32(vw.rect[3]),
		win.SWP_NOACTIVATE|win.SWP_SHOWWINDOW)
}

// setHidden hides every video window (modal dialogs live in the page and
// would otherwise be covered).
func (v *videoLayer) setHidden(h bool) {
	v.mu.Lock()
	v.hidden = h
	ws := make([]*vwin, 0, len(v.wins))
	for _, w := range v.wins {
		ws = append(ws, w)
	}
	v.mu.Unlock()
	for _, w := range ws {
		v.apply(w)
	}
}

// release destroys the windows whose key has the prefix (players first, so
// decoders, GPU contexts and sockets are freed).
func (v *videoLayer) release(prefix string) {
	v.mu.Lock()
	var gone []*vwin
	for k, w := range v.wins {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			gone = append(gone, w)
			delete(v.wins, k)
		}
	}
	v.mu.Unlock()
	for _, w := range gone {
		w.player.Close()
		win.DestroyWindow(w.hwnd)
	}
}

// releaseKey destroys one window and its player.
func (v *videoLayer) releaseKey(key string) {
	v.mu.Lock()
	w := v.wins[key]
	delete(v.wins, key)
	v.mu.Unlock()
	if w != nil {
		w.player.Close()
		win.DestroyWindow(w.hwnd)
	}
}

// player returns the player for key without creating it.
func (v *videoLayer) player(key string) media.Player {
	v.mu.Lock()
	defer v.mu.Unlock()
	if w := v.wins[key]; w != nil {
		return w.player
	}
	return nil
}

// setShow changes only the visibility wish of key.
func (v *videoLayer) setShow(key string, show bool) {
	v.mu.Lock()
	w := v.wins[key]
	v.mu.Unlock()
	if w != nil && w.show != show {
		w.show = show
		v.apply(w)
	}
}
