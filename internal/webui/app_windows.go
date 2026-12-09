//go:build windows

// Package webui is the WebView2 desktop UI (Arabic, RTL, dark). The page is
// embedded HTML/JS; it talks to Go through a single async `api(method,args)`
// bridge. Video is NOT rendered in the page: native child windows driven by
// libmpv are positioned over the tiles the page lays out.
package webui

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"fmt"
	"github.com/ammarnabileg/nvr/internal/credentials"
	"log"
	"runtime"
	"runtime/debug"
	"sync"
	"time"
	"unsafe"

	webview2 "github.com/jchv/go-webview2"
	"github.com/jchv/go-webview2/webviewloader"
	"github.com/lxn/win"

	"github.com/ammarnabileg/nvr/internal/auth"
	"github.com/ammarnabileg/nvr/internal/catalog"
	"github.com/ammarnabileg/nvr/internal/diag"
	"github.com/ammarnabileg/nvr/internal/events"
	"github.com/ammarnabileg/nvr/internal/health"
	"github.com/ammarnabileg/nvr/internal/live"
	"github.com/ammarnabileg/nvr/internal/media"
	"github.com/ammarnabileg/nvr/internal/playback"
	"github.com/ammarnabileg/nvr/internal/provider"
)

//go:embed index.html
var indexHTML string

type App struct {
	DB          *sql.DB
	Creds       credentials.Store
	Cat         *catalog.Service
	Diag        *diag.Registry
	NewVideo    media.Factory
	MediaErr    error
	DataDir     string
	Auth        *auth.Service
	HealthStore *health.Store
	Events      *events.Store
	evl         *events.Listener

	hr healthRunner

	w      webview2.WebView
	video  *videoLayer
	mu     sync.Mutex
	live   *liveState
	pb     *playback.Coordinator
	pbCams []catalog.Camera
	user   *auth.User // nil = logged out

	lastLiveAudit string
	exporter      *exporter
	fsSaved       int32 // window style before full screen (UI thread only)
}

// RuntimeAvailable reports whether the Edge WebView2 runtime is installed.
func RuntimeAvailable() error {
	v, err := webviewloader.GetInstalledVersion()
	if err != nil {
		return err
	}
	if v == "" {
		return fmt.Errorf("Microsoft Edge WebView2 Runtime is not installed")
	}
	return nil
}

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
	a.w = webview2.NewWithOptions(webview2.WebViewOptions{
		Debug:     false,
		AutoFocus: true,
		DataPath:  a.DataDir + `\webview`,
		WindowOptions: webview2.WindowOptions{
			Title: "عارض أجهزة NVR", Width: 1440, Height: 900, Center: true,
		},
	})
	if a.w == nil {
		return fmt.Errorf("could not create WebView2 window")
	}
	defer a.w.Destroy()
	hwnd := win.HWND(uintptr(a.w.Window()))
	win.ShowWindow(hwnd, win.SW_MAXIMIZE)
	a.video = newVideoLayer(hwnd, a.NewVideo)
	a.live = newLiveState(a)

	// One async bridge: api(method, argsJSON, callbackID). Work runs off the
	// UI thread; anything touching windows hops back with onUI.
	if err := a.w.Bind("__api", func(method string, args json.RawMessage, cb int) {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("api %s panic: %v\n%s", method, r, debug.Stack())
					a.reply(cb, nil, fmt.Errorf("internal error: %v", r))
				}
			}()
			res, err := a.dispatch(method, args)
			a.reply(cb, res, err)
		}()
	}); err != nil {
		return err
	}
	a.w.SetHtml(indexHTML)
	stop := make(chan struct{})
	go a.watchdog(stop)
	go a.healthScheduler(stop)
	if a.Events != nil {
		a.evl = &events.Listener{Cat: a.Cat, Store: a.Events, Logf: logf, MapChan: mapEventChannel}
		go func() {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			t := time.NewTicker(time.Minute)
			defer t.Stop()
			for {
				a.evl.Sync(ctx)
				a.Events.Prune(180)
				select {
				case <-stop:
					return
				case <-t.C:
				}
			}
		}()
	}
	a.w.Run()
	close(stop)
	a.shutdown()
	return nil
}

func (a *App) reply(cb int, res any, err error) {
	var payload []byte
	if err != nil {
		payload, _ = json.Marshal(map[string]any{"ok": false, "error": describe(err), "kind": provider.KindOf(err).String()})
	} else {
		payload, _ = json.Marshal(map[string]any{"ok": true, "data": res})
	}
	js := fmt.Sprintf("window.__reply(%d,%s)", cb, payload)
	a.w.Dispatch(func() { a.w.Eval(js) })
}

// onUI runs f on the UI thread and waits for it.
func (a *App) onUI(f func()) {
	done := make(chan struct{})
	a.w.Dispatch(func() { f(); close(done) })
	<-done
}

func (a *App) shutdown() {
	a.mu.Lock()
	pb := a.pb
	a.pb = nil
	a.mu.Unlock()
	if pb != nil {
		pb.Close()
	}
	a.live.close()
	a.cancelAllExports()
}

var _ = unsafe.Pointer(nil)

// describe turns a classified error into operator-facing text in the
// current UI language.
func describe(err error) string {
	if err == nil {
		return ""
	}
	en := uiLang() == "en"
	if m, ok := authMessages[err]; ok {
		if en {
			return m[1]
		}
		return m[0]
	}
	msgs := map[provider.ErrKind][2]string{
		provider.KindOffline:       {"الجهاز غير متصل أو لا يمكن الوصول إليه", "Device offline or unreachable"},
		provider.KindAuth:          {"اسم المستخدم أو كلمة المرور غير صحيحة", "Wrong device username or password"},
		provider.KindPermission:    {"صلاحية الحساب غير كافية", "The device account lacks permission"},
		provider.KindNotSupported:  {"الوظيفة غير مدعومة على هذا الجهاز", "Not supported by this device"},
		provider.KindSessionLimit:  {"تم بلوغ حد الجلسات على الجهاز", "Device session limit reached"},
		provider.KindNoRecording:   {"لا يوجد تسجيل", "No recording"},
		provider.KindNativeMissing: {"مكتبة الفيديو غير مثبتة", "Video engine not installed"},
		provider.KindSecurity: {"تحذير أمني: شهادة الجهاز تغيّرت منذ إضافته. قد يكون الجهاز استُبدل أو هناك اعتراض للاتصال. لا تُعِد الوثوق إلا بعد التأكد",
			"Security warning: the device certificate changed since it was added (replaced device or interception). Re-trust only after verifying"},
	}
	m, ok := msgs[provider.KindOf(err)]
	if !ok {
		return err.Error()
	}
	if en {
		return m[1] + " (" + err.Error() + ")"
	}
	return m[0] + " (" + err.Error() + ")"
}

// watchdog detects a stalled UI thread and writes every goroutine's stack to
// the log once per stall, so a "freeze" report shows exactly where the UI
// thread is blocked (a syscall into mpv, WebView2, a lock...).
func (a *App) watchdog(stop chan struct{}) {
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	dumped := false
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		pong := make(chan struct{})
		a.w.Dispatch(func() { close(pong) })
		select {
		case <-pong:
			if dumped {
				log.Print("watchdog: UI thread responsive again")
			}
			dumped = false
		case <-time.After(5 * time.Second):
			if !dumped {
				buf := make([]byte, 1<<20)
				n := runtime.Stack(buf, true)
				lv, pbn := a.Diag.Total()
				log.Printf("watchdog: UI thread STALLED >5s (live=%d playback=%d). goroutines:\n%s", lv, pbn, buf[:n])
				dumped = true
			}
			<-pong
		case <-stop:
			return
		}
	}
}

// setFullscreen switches the main window between a borderless window covering
// its monitor and the normal maximized window. Must run on the UI thread.
// The video popups follow the page layout, so they resize with it.
func (a *App) setFullscreen(on bool) {
	h := win.HWND(uintptr(a.w.Window()))
	style := win.GetWindowLong(h, win.GWL_STYLE)
	if on {
		if a.fsSaved == 0 {
			a.fsSaved = style
		}
		mon := win.MonitorFromWindow(h, win.MONITOR_DEFAULTTONEAREST)
		var mi win.MONITORINFO
		mi.CbSize = uint32(unsafe.Sizeof(mi))
		if !win.GetMonitorInfo(mon, &mi) {
			return
		}
		win.SetWindowLong(h, win.GWL_STYLE, style&^(win.WS_CAPTION|win.WS_THICKFRAME))
		r := mi.RcMonitor
		win.SetWindowPos(h, win.HWND_TOP, r.Left, r.Top, r.Right-r.Left, r.Bottom-r.Top, win.SWP_FRAMECHANGED|win.SWP_NOOWNERZORDER)
		return
	}
	if a.fsSaved != 0 {
		win.SetWindowLong(h, win.GWL_STYLE, a.fsSaved)
		a.fsSaved = 0
		win.SetWindowPos(h, 0, 0, 0, 0, 0, win.SWP_FRAMECHANGED|win.SWP_NOMOVE|win.SWP_NOSIZE|win.SWP_NOZORDER|win.SWP_NOOWNERZORDER)
		win.ShowWindow(h, win.SW_MAXIMIZE)
	}
}
