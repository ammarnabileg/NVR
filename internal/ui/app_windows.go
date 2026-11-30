//go:build windows

// Package ui is the Win32 (lxn/walk) desktop UI, Arabic RTL. Video tiles are
// plain child windows whose HWND is handed to libmpv ("wid"); Go never
// touches decoded frames.
package ui

import (
	"fmt"
	"log"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"github.com/lxn/win"

	"github.com/ammarnabileg/nvr/internal/catalog"
	"github.com/ammarnabileg/nvr/internal/diag"
	"github.com/ammarnabileg/nvr/internal/live"
	"github.com/ammarnabileg/nvr/internal/media"
	"github.com/ammarnabileg/nvr/internal/provider"
)

// tab indices (strip is right-to-left visually, so the slice is reversed)
const (
	tabDiag = iota
	tabPlayback
	tabLive
	tabDevices
)

type App struct {
	Cat      *catalog.Service
	Diag     *diag.Registry
	NewVideo media.Factory
	MediaErr error // non-nil when libmpv is missing: management still works

	mw   *walk.MainWindow
	tabs *walk.TabWidget

	dev        *devicesTab
	lv         *liveTab
	pb         *playbackTab
	diagText   *walk.TextEdit
	stop       chan struct{}
	lastLogged string
}

// Resolve maps a camera id to its connector, config and channel.
func (a *App) Resolve(cameraID string) (live.Target, error) {
	c, err := a.Cat.Camera(cameraID)
	if err != nil {
		return live.Target{}, err
	}
	d, err := a.Cat.Device(c.DeviceID)
	if err != nil {
		return live.Target{}, err
	}
	p, err := provider.Get(d.Vendor)
	if err != nil {
		return live.Target{}, err
	}
	cfg, err := a.Cat.Config(d)
	if err != nil {
		return live.Target{}, provider.Errorf(provider.KindAuth, err, "credential for %s", d.Name)
	}
	return live.Target{DeviceID: d.ID, Provider: p, Config: cfg, Channel: c.Channel()}, nil
}

func (a *App) Run() error {
	a.stop = make(chan struct{})
	a.dev = &devicesTab{app: a}
	a.lv = &liveTab{app: a}
	a.pb = &playbackTab{app: a, spanIdx: 1}
	err := MainWindow{
		AssignTo: &a.mw,
		Title:    "عارض أجهزة NVR",
		MinSize:  Size{Width: 1100, Height: 700},
		Size:     Size{Width: 1400, Height: 900},
		// RightToLeftLayout (WS_EX_LAYOUTRTL) is NOT used: field test showed
		// walk positions tab pages off-screen under mirroring (x=-1268).
		// Text is RTL; panels are ordered right-to-left by hand.
		RightToLeftReading: true,
		Layout:             VBox{MarginsZero: true},
		Children: []Widget{
			TabWidget{
				AssignTo: &a.tabs,
				// LTR tab strip: listed in reverse so "Devices" sits at the right edge.
				Pages: []TabPage{
					{
						Title:  "التشخيص",
						Layout: VBox{},
						Children: []Widget{
							TextEdit{AssignTo: &a.diagText, ReadOnly: true, VScroll: true, Font: Font{Family: "Consolas", PointSize: 9}},
						},
					},
					a.pb.page(),
					a.lv.page(),
					a.dev.page(),
				},
			},
		},
	}.Create()
	if err != nil {
		return err
	}

	a.tabs.SetCurrentIndex(tabDevices)
	a.dev.init()
	a.lv.init()
	a.pb.init()
	a.tabs.CurrentIndexChanged().Attach(a.onTab)
	a.mw.Closing().Attach(func(canceled *bool, _ walk.CloseReason) {
		close(a.stop)
		a.lv.leave()
		a.pb.leave()
	})
	go a.ticker()
	go func() { // one-shot diagnostics for the "blank window" field issue
		time.Sleep(4 * time.Second)
		a.mw.Synchronize(func() { log.Print(dumpWindowTree(a.mw.Handle())) })
	}()
	if a.MediaErr != nil {
		walk.MsgBox(a.mw, "محرك الفيديو غير متوفر",
			"تعذّر تحميل libmpv-2.dll. يمكنك إدارة الأجهزة والقنوات، لكن العرض والمراجعة معطّلان.\r\n"+
				"ضع libmpv-2.dll (x64) بجوار الملف التنفيذي ثم أعد التشغيل.\r\n\r\n"+a.MediaErr.Error(), walk.MsgBoxIconWarning)
	}
	// Without a modal box before Run, the first paint of the RTL layout was
	// left blank in field test (content appeared only after a MsgBox). Force a
	// full layout + repaint once the message loop starts.
	a.mw.Starting().Attach(func() {
		a.mw.Synchronize(func() {
			b := a.mw.BoundsPixels()
			b.Width++
			a.mw.SetBoundsPixels(b)
			b.Width--
			a.mw.SetBoundsPixels(b)
			win.RedrawWindow(a.mw.Handle(), nil, 0, win.RDW_INVALIDATE|win.RDW_ERASE|win.RDW_FRAME|win.RDW_ALLCHILDREN|win.RDW_UPDATENOW)
		})
	})
	a.mw.Run()
	return nil
}

func (a *App) onTab() {
	switch a.tabs.CurrentIndex() {
	case tabLive:
		a.pb.leave()
		a.lv.enter()
	case tabPlayback:
		a.lv.leave()
		a.pb.enter()
	default:
		// leaving video screens releases every session
		a.lv.leave()
		a.pb.leave()
	}
}

func (a *App) ticker() {
	t := time.NewTicker(400 * time.Millisecond)
	defer t.Stop()
	n := 0
	for {
		select {
		case <-a.stop:
			return
		case <-t.C:
			n++
			a.mw.Synchronize(func() {
				a.pb.tick()
				if n%5 == 0 {
					a.refreshDiag()
				}
			})
		}
	}
}

func (a *App) refreshDiag() {
	names := map[string]string{}
	if ds, err := a.Cat.Devices(); err == nil {
		for _, d := range ds {
			names[d.ID] = d.Name
		}
	}
	rep := a.Diag.Report(func(id string) string {
		if n := names[id]; n != "" {
			return n
		}
		return id
	})
	if a.MediaErr != nil {
		rep = "محرك الفيديو: غير متوفر — " + a.MediaErr.Error() + "\r\n" + rep
	} else {
		rep = "محرك الفيديو: libmpv (hwdec=" + media.EffectiveHWDec() + ")\r\n" + rep
	}
	if a.diagText.Text() != rep {
		a.diagText.SetText(rep)
	}
	// log only when the state changes (ignoring the timestamp line)
	if i := strings.Index(rep, "\n"); i >= 0 {
		if body := rep[i:]; body != a.lastLogged {
			a.lastLogged = body
			log.Print(rep)
		}
	}
}

func (a *App) errBox(title string, err error) {
	walk.MsgBox(a.mw, title, Describe(err), walk.MsgBoxIconError)
}

// Describe turns a classified error into operator-facing Arabic text.
func Describe(err error) string {
	if err == nil {
		return ""
	}
	msg := map[provider.ErrKind]string{
		provider.KindOffline:       "الجهاز غير متصل أو لا يمكن الوصول إليه",
		provider.KindAuth:          "اسم المستخدم أو كلمة المرور غير صحيحة",
		provider.KindPermission:    "صلاحية الحساب غير كافية",
		provider.KindNotSupported:  "الوظيفة غير مدعومة على هذا الجهاز",
		provider.KindSessionLimit:  "تم بلوغ حد الجلسات على الجهاز",
		provider.KindNoRecording:   "لا يوجد تسجيل",
		provider.KindNativeMissing: "مكتبة الفيديو غير مثبتة",
	}[provider.KindOf(err)]
	if msg == "" {
		msg = "خطأ"
	}
	return fmt.Sprintf("%s\r\n(%v)", msg, err)
}

// noMirror removes the inherited RTL mirroring from a window so video
// surfaces and the timeline are not horizontally flipped.
func noMirror(w walk.Window) {
	h := w.Handle()
	ex := win.GetWindowLong(h, win.GWL_EXSTYLE)
	ex &^= win.WS_EX_LAYOUTRTL
	ex |= win.WS_EX_NOINHERITLAYOUT
	win.SetWindowLong(h, win.GWL_EXSTYLE, ex)
}

var procFindWindowEx = syscall.NewLazyDLL("user32.dll").NewProc("FindWindowExW")

// fixTabHeader: the native tab control rendered its captions mirrored
// (double RTL flip) in field test 1. Unmirror only the header control; the
// pages keep RTL layout.
func fixTabHeader(tw *walk.TabWidget) {
	cls, _ := syscall.UTF16PtrFromString("SysTabControl32")
	h, _, _ := procFindWindowEx.Call(uintptr(tw.Handle()), 0, uintptr(unsafe.Pointer(cls)), 0)
	if h == 0 {
		log.Print("tab header control not found; captions may render mirrored")
		return
	}
	hw := win.HWND(h)
	// Attempt 3: keep the mirrored layout (pages are positioned from it) and
	// only drop RTL *reading*, which double-flips the caption glyphs.
	ex := win.GetWindowLong(hw, win.GWL_EXSTYLE)
	win.SetWindowLong(hw, win.GWL_EXSTYLE, ex&^win.WS_EX_RTLREADING)
	win.InvalidateRect(hw, nil, false)
}
