//go:build windows

package webui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ammarnabileg/nvr/internal/catalog"
	"github.com/ammarnabileg/nvr/internal/live"
	"github.com/ammarnabileg/nvr/internal/media"
	"github.com/ammarnabileg/nvr/internal/playback"
	"github.com/ammarnabileg/nvr/internal/provider"
)

type rect struct {
	I          int
	X, Y, W, H int
}

func (a *App) handle(method string, raw json.RawMessage) (any, error) {
	var args map[string]json.RawMessage
	_ = json.Unmarshal(raw, &args)
	str := func(k string) string { var s string; _ = json.Unmarshal(args[k], &s); return s }
	num := func(k string) int { var n int; _ = json.Unmarshal(args[k], &n); return n }
	ctx := func(d time.Duration) (context.Context, context.CancelFunc) {
		return context.WithTimeout(context.Background(), d)
	}

	switch method {
	case "init":
		me := ""
		if a.MediaErr != nil {
			me = describe(a.MediaErr)
		}
		return map[string]any{"mediaErr": me, "grids": catalog.Grids}, nil

	// ---- devices ----
	case "devices":
		ds, err := a.Cat.Devices()
		if err != nil {
			return nil, err
		}
		out := []map[string]any{}
		for _, d := range ds {
			out = append(out, map[string]any{"id": d.ID, "name": d.Name, "host": d.Host, "httpPort": d.HTTPPort,
				"rtspPort": d.RTSPPort, "https": d.HTTPS, "username": d.Username, "clockAuto": d.ClockAuto,
				"clockOffsetMin": d.ClockOffsetMin, "clockWireUTC": d.ClockWireUTC, "model": d.Model,
				"firmware": d.Firmware, "lastSync": localTime(d.LastSync), "lastError": d.LastError, "tlsPin": d.TLSPin})
		}
		return out, nil
	case "saveDevice":
		var in struct {
			ID, Name, Host, Username, Password string
			HTTPPort, RTSPPort, ClockOffsetMin int
			HTTPS, ClockAuto, ClockWireUTC     bool
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		d := catalog.Device{Vendor: "hikvision"}
		if in.ID != "" {
			old, err := a.Cat.Device(in.ID)
			if err != nil {
				return nil, err
			}
			d = old
		}
		if strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.Host) == "" || in.Username == "" || (in.ID == "" && in.Password == "") {
			return nil, errors.New(tr("الاسم والعنوان واسم المستخدم وكلمة المرور مطلوبة", "Name, address, username and password are required"))
		}
		endpointChanged := d.ID != "" && (d.Host != strings.TrimSpace(in.Host) || d.HTTPPort != in.HTTPPort || d.HTTPS != in.HTTPS)
		d.Name, d.Host, d.Username = strings.TrimSpace(in.Name), strings.TrimSpace(in.Host), in.Username
		d.HTTPPort, d.RTSPPort, d.HTTPS = in.HTTPPort, in.RTSPPort, in.HTTPS
		d.ClockAuto, d.ClockOffsetMin, d.ClockWireUTC = in.ClockAuto, in.ClockOffsetMin, in.ClockWireUTC
		if err := a.Cat.SaveDevice(&d, in.Password); err != nil {
			return nil, err
		}
		if endpointChanged { // a different endpoint has a different certificate
			_ = a.Cat.SetTLSPin(d.ID, "")
		}
		return d.ID, nil
	case "resetPin":
		return nil, a.Cat.SetTLSPin(str("id"), "")
	case "deleteDevice":
		return nil, a.Cat.DeleteDevice(str("id"))
	case "testDevice":
		d, err := a.Cat.Device(str("id"))
		if err != nil {
			return nil, err
		}
		p, err := provider.Get(d.Vendor)
		if err != nil {
			return nil, err
		}
		cfg, err := a.Cat.Config(d)
		if err != nil {
			return nil, err
		}
		c, cancel := ctx(20 * time.Second)
		defer cancel()
		info, _, err := p.TestConnection(c, cfg)
		if err != nil {
			a.Cat.SetDeviceError(d.ID, err)
			return nil, err
		}
		d.Model, d.Serial, d.Firmware, d.LastError = info.Model, info.Serial, info.Firmware, ""
		_ = a.Cat.SaveDevice(&d, "")
		pinned := ""
		if d.HTTPS && d.TLSPin == "" && info.TLSFingerprint != "" {
			_ = a.Cat.SetTLSPin(d.ID, info.TLSFingerprint) // trust on first use
			pinned = info.TLSFingerprint
		}
		return map[string]any{"model": info.Model, "serial": info.Serial, "firmware": info.Firmware,
			"offset": info.UTCOffset.String(), "pinned": pinned}, nil
	case "syncDevice":
		d, err := a.Cat.Device(str("id"))
		if err != nil {
			return nil, err
		}
		c, cancel := ctx(60 * time.Second)
		defer cancel()
		return a.Cat.Sync(c, d)

	// ---- catalog ----
	case "tree":
		cs, err := a.Cat.Search(str("q"), 3000)
		if err != nil {
			return nil, err
		}
		type cam struct {
			ID, Label, Channel, DevName string
			IP, Port, Protocol, Model   string
			Serial, Firmware, MAC       string
			PTZ                         bool // judged from the model name only
			Online, Available           bool
		}
		type dev struct {
			ID, Name string
			Cams     []cam
		}
		var out []*dev
		idx := map[string]*dev{}
		marked := a.ptzModels() // read once, not per camera
		for _, c := range cs {
			d := idx[c.DeviceID]
			if d == nil {
				d = &dev{ID: c.DeviceID, Name: c.DeviceName}
				idx[c.DeviceID] = d
				out = append(out, d)
			}
			d.Cams = append(d.Cams, cam{ID: c.ID, Label: c.Label(), Channel: c.ChannelKey, DevName: c.NameFromDev,
				IP: c.Refs["cam.ip"], Port: c.Refs["cam.port"], Protocol: c.Refs["cam.protocol"], Model: c.Refs["cam.model"],
				Serial: c.Refs["cam.serial"], Firmware: c.Refs["cam.firmware"], MAC: c.Refs["cam.mac"], PTZ: isPTZModel(c.Refs["cam.model"]) || marked[strings.ToUpper(strings.TrimSpace(c.Refs["cam.model"]))],
				Online: c.Online, Available: c.Available})
		}
		return out, nil
	case "models": // every camera model across all devices, with counts
		cs, err := a.Cat.Search("", 0)
		if err != nil {
			return nil, err
		}
		type row struct {
			Model               string
			Count               int
			Devices             []string
			PTZ, Marked, ByName bool
		}
		idx := map[string]*row{}
		var out []*row
		marked := a.ptzModels()
		for _, c := range cs {
			if !c.Available {
				continue
			}
			m := strings.TrimSpace(c.Refs["cam.model"])
			r := idx[m]
			if r == nil {
				r = &row{Model: m, ByName: isPTZModel(m), Marked: marked[strings.ToUpper(m)]}
				r.PTZ = r.ByName || r.Marked
				idx[m] = r
				out = append(out, r)
			}
			r.Count++
			if !slices.Contains(r.Devices, c.DeviceName) {
				r.Devices = append(r.Devices, c.DeviceName)
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Count > out[j].Count })
		return out, nil
	case "setPTZModel":
		var in struct {
			Model string
			PTZ   bool
		}
		_ = json.Unmarshal(raw, &in)
		m := a.ptzModels()
		k := strings.ToUpper(strings.TrimSpace(in.Model))
		if k == "" {
			return nil, nil
		}
		if in.PTZ {
			m[k] = true
		} else {
			delete(m, k)
		}
		b, _ := json.Marshal(m)
		return nil, a.HealthStore.SetSetting("ptz.models", string(b))
	case "duplicates":
		gs, err := a.Cat.Duplicates()
		if err != nil {
			return nil, err
		}
		type cam struct{ ID, Label, Device, Channel, IP, MAC, Serial string }
		type grp struct {
			Kind, Value string
			Cams        []cam
		}
		out := []grp{}
		withMAC := 0
		all, _ := a.Cat.Search("", 0)
		for _, c := range all {
			if c.Refs["cam.mac"] != "" || c.Refs["cam.serial"] != "" {
				withMAC++
			}
		}
		for _, g := range gs {
			x := grp{Kind: g.Kind, Value: g.Value}
			for _, c := range g.Cameras {
				x.Cams = append(x.Cams, cam{c.ID, c.Label(), c.DeviceName, c.ChannelKey, c.Refs["cam.ip"], c.Refs["cam.mac"], c.Refs["cam.serial"]})
			}
			out = append(out, x)
		}
		return map[string]any{"groups": out, "total": len(all), "identified": withMAC}, nil
	case "health.status":
		return a.healthStatus(), nil
	case "health.list":
		return a.HealthStore.List(60)
	case "health.get":
		var id int64
		_ = json.Unmarshal(args["id"], &id)
		r, err := a.HealthStore.Get(id)
		if err != nil {
			return nil, nil // no report yet
		}
		return r, nil
	case "health.export":
		var id int64
		_ = json.Unmarshal(args["id"], &id)
		return a.exportHealthHTML(id)
	case "health.settings":
		if d := num("requiredDays"); d > 0 && d <= 3650 {
			_ = a.HealthStore.SetSetting("health.requiredDays", fmt.Sprint(d))
		}
		var h *int
		_ = json.Unmarshal(args["dailyHour"], &h)
		if h != nil && *h >= -1 && *h <= 23 {
			_ = a.HealthStore.SetSetting("health.dailyHour", fmt.Sprint(*h))
		}
		return a.healthStatus(), nil
	case "perf":
		return a.perf(), nil
	case "dash":
		cams, _ := a.Cat.Search("", 0)
		devs, _ := a.Cat.Devices()
		online, gone := 0, 0
		for _, c := range cams {
			if !c.Available {
				gone++
			} else if c.Online {
				online++
			}
		}
		lv, pbn := a.Diag.Total()
		out := map[string]any{"cameras": len(cams) - gone, "online": online, "devices": len(devs), "live": lv, "playback": pbn,
			"vendors": map[string]int{}}
		for _, d := range devs {
			out["vendors"].(map[string]int)[d.Vendor]++
		}
		if r, err := a.HealthStore.Get(0); err == nil {
			out["report"] = r
		}
		hist, _ := a.HealthStore.List(14)
		out["history"] = hist
		return out, nil
	case "mediaHealth":
		return a.mediaReport(), nil
	case "recDiag":
		return a.recDiag(str("id"))
	case "recStatus":
		return a.recStatus(str("id"))
	case "renameOnDevice":
		return nil, a.renameOnDevice(str("id"), str("name"))
	case "manualRecord":
		var on bool
		_ = json.Unmarshal(args["on"], &on)
		return nil, a.manualRecord(str("id"), on)
	case "renameCamera":
		return nil, a.Cat.SetDisplayName(str("id"), str("name"))
	case "groups":
		gs, err := a.Cat.Groups()
		if err != nil {
			return nil, err
		}
		out := []map[string]any{}
		for _, g := range gs {
			cs, _ := a.Cat.GroupCameras(g.ID)
			ids := []string{}
			for _, c := range cs {
				ids = append(ids, c.ID)
			}
			out = append(out, map[string]any{"id": g.ID, "name": g.Name, "cams": ids})
		}
		ls, err := a.Cat.Layouts()
		if err != nil {
			return nil, err
		}
		lo := []map[string]any{}
		for _, l := range ls {
			lo = append(lo, map[string]any{"id": l.ID, "name": l.Name, "grid": l.Grid, "cells": l.Cells})
		}
		return map[string]any{"groups": out, "layouts": lo}, nil
	case "saveGroup":
		var in struct {
			Name string
			Ids  []string
		}
		_ = json.Unmarshal(raw, &in)
		_, err := a.Cat.SaveGroup(in.Name, in.Ids)
		return nil, err
	case "saveLayout":
		var in struct {
			Name  string
			Grid  int
			Cells map[int]string
		}
		_ = json.Unmarshal(raw, &in)
		return nil, a.Cat.SaveLayout(&catalog.Layout{Name: in.Name, Grid: in.Grid, Cells: in.Cells})

	// ---- live ----
	case "live.apply":
		var in struct {
			Grid   int
			Cells  map[int]string
			Zoom   int
			Stream string // auto | main | sub
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		a.live.mu.Lock()
		a.live.stream = in.Stream
		a.live.mu.Unlock()
		return nil, a.live.apply(in.Grid, in.Cells, in.Zoom)
	case "live.rects":
		var in struct{ Rects []rect }
		_ = json.Unmarshal(raw, &in)
		a.live.place(in.Rects)
		return nil, nil
	case "live.state":
		return a.live.snapshot(), nil
	case "live.leave":
		a.live.close()
		a.live = newLiveState(a)
		return nil, nil
	case "live.audio": // one tile at a time has sound
		var in struct {
			Idx    int
			On     bool
			Volume int
		}
		_ = json.Unmarshal(raw, &in)
		return nil, a.live.audio(in.Idx, in.On, in.Volume)
	case "live.dzoom":
		var in struct {
			Idx        int
			Zoom, X, Y float64
		}
		_ = json.Unmarshal(raw, &in)
		if c, ok := a.tilePlayer(fmt.Sprintf("live:%d", in.Idx)).(media.Controls); ok {
			return nil, c.SetDigitalZoom(in.Zoom, in.X, in.Y)
		}
		return nil, nil
	case "snapshot":
		var in struct {
			Kind string
			Idx  int
		}
		_ = json.Unmarshal(raw, &in)
		return a.snapshot(in.Kind, in.Idx)
	case "snapshot.open":
		d, err := snapshotDir()
		if err == nil {
			err = openFolder(d)
		}
		return nil, err
	case "window.fullscreen":
		var in struct{ On bool }
		_ = json.Unmarshal(raw, &in)
		a.onUI(func() { a.setFullscreen(in.On) })
		return nil, nil
	case "video.hidden":
		var in struct{ Hidden bool }
		_ = json.Unmarshal(raw, &in)
		a.video.setHidden(in.Hidden)
		return nil, nil

	// ---- playback ----
	case "pb.open":
		var in struct {
			Cams       []string
			Date, Time string
			Stream     string // main (default) | sub
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		return a.pbOpen(in.Cams, in.Date, in.Time, in.Stream == "sub")
	case "pb.rects":
		var in struct{ Rects []rect }
		_ = json.Unmarshal(raw, &in)
		for _, r := range in.Rects {
			a.video.place(fmt.Sprintf("pb:%d", r.I), r.X, r.Y, r.W, r.H, a.pbShow(r.I))
		}
		return nil, nil
	case "pb.state":
		return a.pbState(), nil
	case "pb.seek":
		var ms int64
		_ = json.Unmarshal(args["t"], &ms)
		if pb := a.coord(); pb != nil {
			pb.Seek(time.UnixMilli(ms))
		}
		return nil, nil
	case "pb.play":
		if pb := a.coord(); pb != nil {
			pb.Play()
		}
		return nil, nil
	case "pb.pause":
		if pb := a.coord(); pb != nil {
			pb.Pause()
		}
		return nil, nil
	case "pb.leave":
		a.pbClose()
		return nil, nil

	case "exportDiag":
		rep, _ := a.handle("diag", nil)
		return a.exportDiagnostics(fmt.Sprint(rep))
	case "diag":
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
		eng := "libmpv (hwdec=" + media.EffectiveHWDec() + ")"
		if a.MediaErr != nil {
			eng = tr("غير متوفر — ", "unavailable — ") + a.MediaErr.Error()
		}
		return tr("محرك الفيديو: ", "Video engine: ") + eng + "\n" + strings.ReplaceAll(rep, "\r\n", "\n") + a.mediaReport(), nil
	}
	_ = num
	return nil, fmt.Errorf("unknown method %q", method)
}

func localTime(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return s
	}
	return t.Local().Format("2006-01-02 15:04")
}

// ---------------- live ----------------

type tileInfo struct {
	Cam   string `json:"cam"`
	Label string `json:"label"`
	Dev   string `json:"dev"`
	State string `json:"state"` // idle|connecting|playing|retrying|failed
	Msg   string `json:"msg"`
}

type liveState struct {
	a     *App
	mgr   *live.Manager
	mu    sync.Mutex
	tiles map[int]*tileInfo
	bound map[int]bool
	grid  int
	// stream: "main", "sub", or ""/"auto" = sub in the grid, main when a
	// tile is enlarged (64 main streams would overload a PC without GPU)
	stream string
}

func newLiveState(a *App) *liveState {
	ls := &liveState{a: a, tiles: map[int]*tileInfo{}, bound: map[int]bool{}}
	ls.mgr = live.New(a.Resolve, a.Diag, live.Options{PerDeviceConcurrency: 4, OnStatus: ls.onStatus})
	return ls
}

func (ls *liveState) onStatus(s live.TileStatus) {
	ls.mu.Lock()
	t := ls.tiles[s.Tile]
	if t == nil || t.Cam != s.CameraID && s.CameraID != "" {
		ls.mu.Unlock()
		return
	}
	t.State = [...]string{"idle", "connecting", "playing", "retrying", "failed"}[s.State]
	t.Msg = ""
	switch s.State {
	case live.Connecting:
		t.Msg = tr("جارٍ الاتصال…", "Connecting…")
	case live.Retrying:
		t.Msg = fmt.Sprintf(tr("انقطع البث — إعادة المحاولة (%d)", "Stream lost — retrying (%d)"), s.Attempt)
	case live.Failed:
		t.Msg = describe(s.Err)
	}
	playing := s.State == live.Playing
	ls.mu.Unlock()
	key := fmt.Sprintf("live:%d", s.Tile)
	go ls.a.video.setShow(key, playing)
}

func (ls *liveState) apply(grid int, cells map[int]string, zoom int) error {
	if ls.a.MediaErr != nil {
		return ls.a.MediaErr
	}
	ls.mu.Lock()
	old := ls.grid
	ls.grid = grid
	ls.mu.Unlock()
	for i := grid; i < old; i++ { // shrink: free decoders/GPU
		ls.unbind(i)
	}
	for i := 0; i < grid; i++ {
		cam := cells[i]
		ls.mu.Lock()
		t := ls.tiles[i]
		if t == nil {
			t = &tileInfo{}
			ls.tiles[i] = t
		}
		if t.Cam != cam {
			t.Cam, t.State, t.Msg, t.Label, t.Dev = cam, "idle", "", "", ""
			if c, err := ls.a.Cat.Camera(cam); err == nil {
				t.Label, t.Dev = c.Label(), c.DeviceName
			}
		}
		bound := ls.bound[i]
		ls.mu.Unlock()
		if cam == "" {
			ls.mgr.Clear(i)
			ls.a.video.setShow(fmt.Sprintf("live:%d", i), false)
			continue
		}
		if !bound {
			p, err := ls.a.videoPlayer(fmt.Sprintf("live:%d", i))
			if err != nil {
				return err
			}
			ls.mgr.Bind(i, p)
			ls.mu.Lock()
			ls.bound[i] = true
			ls.mu.Unlock()
		}
		ls.mu.Lock()
		mode := ls.stream
		ls.mu.Unlock()
		q := provider.SubStream
		if mode == "main" || (mode != "sub" && zoom == i) {
			q = provider.MainStream
		}
		ls.mgr.Assign(i, cam, q)
	}
	return nil
}

func (ls *liveState) unbind(i int) {
	ls.mgr.Unbind(i) // stops the session before the player is destroyed
	ls.mu.Lock()
	delete(ls.bound, i)
	delete(ls.tiles, i)
	ls.mu.Unlock()
	ls.a.video.releaseKey(fmt.Sprintf("live:%d", i))
}

func (ls *liveState) place(rs []rect) {
	for _, r := range rs {
		ls.mu.Lock()
		t := ls.tiles[r.I]
		show := t != nil && t.State == "playing"
		ls.mu.Unlock()
		ls.a.video.place(fmt.Sprintf("live:%d", r.I), r.X, r.Y, r.W, r.H, show)
	}
}

func (ls *liveState) snapshot() map[string]any {
	ls.mu.Lock()
	tiles := map[int]tileInfo{}
	for i, t := range ls.tiles {
		tiles[i] = *t
	}
	ls.mu.Unlock()
	devs := ls.a.Diag.Devices()
	online := 0
	for _, d := range devs {
		if d.Connected {
			online++
		}
	}
	all, _ := ls.a.Cat.Devices()
	return map[string]any{"tiles": tiles, "devices": len(all), "offline": func() int {
		n := 0
		for _, d := range devs {
			if !d.Connected {
				n++
			}
		}
		return n
	}()}
}

func (ls *liveState) close() {
	ls.mgr.Close()
	ls.mu.Lock()
	var idx []int
	for i := range ls.bound {
		idx = append(idx, i)
	}
	ls.bound = map[int]bool{}
	ls.tiles = map[int]*tileInfo{}
	ls.mu.Unlock()
	for _, i := range idx {
		ls.a.video.releaseKey(fmt.Sprintf("live:%d", i))
	}
}

// ---------------- playback ----------------

func (a *App) coord() *playback.Coordinator {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pb
}

func (a *App) pbClose() {
	a.mu.Lock()
	pb, n := a.pb, len(a.pbCams)
	a.pb, a.pbCams = nil, nil
	a.mu.Unlock()
	if pb != nil {
		pb.Close()
	}
	for i := 0; i < n; i++ {
		a.video.releaseKey(fmt.Sprintf("pb:%d", i))
	}
}

func (a *App) pbOpen(ids []string, date, clock string, sub bool) (any, error) {
	if a.MediaErr != nil {
		return nil, a.MediaErr
	}
	if len(ids) == 0 || len(ids) > playback.MaxLanes {
		return nil, errors.New(tr("اختر من 1 إلى 8 كاميرات", "Choose 1 to 8 cameras"))
	}
	day, err := time.ParseInLocation("2006-01-02", date, time.Local)
	if err != nil {
		return nil, errors.New(tr("تاريخ غير صحيح", "Invalid date"))
	}
	var off time.Duration
	for _, f := range []string{"15:04:05", "15:04"} {
		if t, e := time.Parse(f, strings.TrimSpace(clock)); e == nil {
			off = time.Duration(t.Hour())*time.Hour + time.Duration(t.Minute())*time.Minute + time.Duration(t.Second())*time.Second
			err = nil
			break
		} else {
			err = e
		}
	}
	if err != nil {
		return nil, errors.New(tr("صيغة الوقت غير صحيحة", "Invalid time"))
	}
	a.pbClose()
	var cams []catalog.Camera
	var specs []playback.LaneSpec
	for i, id := range ids {
		c, err := a.Cat.Camera(id)
		if err != nil {
			return nil, err
		}
		p, err := a.videoPlayer(fmt.Sprintf("pb:%d", i))
		if err != nil {
			return nil, err
		}
		cams = append(cams, c)
		specs = append(specs, playback.LaneSpec{CameraID: id, Player: p})
	}
	resolve := a.Resolve
	if sub {
		resolve = func(id string) (live.Target, error) {
			t, err := a.Resolve(id)
			if err == nil {
				refs := make(map[string]string, len(t.Channel.Refs)+1)
				for k, v := range t.Channel.Refs {
					refs[k] = v
				}
				refs[provider.RefPlaybackQuality] = "sub"
				t.Channel.Refs = refs
			}
			return t, err
		}
	}
	pb := playback.New(resolve, a.Diag, playback.Options{Logf: logf})
	a.mu.Lock()
	a.pb, a.pbCams = pb, cams
	a.mu.Unlock()
	from, to := day.Add(-time.Hour).UTC(), day.Add(25*time.Hour).UTC()
	if err := pb.Load(specs, from, to); err != nil {
		return nil, err
	}
	pb.SeekNow(day.Add(off))
	pb.Play()
	return map[string]any{"from": day.UnixMilli(), "to": day.Add(24 * time.Hour).UnixMilli()}, nil
}

func (a *App) pbShow(i int) bool {
	pb := a.coord()
	if pb == nil {
		return false
	}
	ls := pb.Lanes()
	return i < len(ls) && ls[i].State == playback.Playing
}

func (a *App) pbState() map[string]any {
	pb := a.coord()
	if pb == nil {
		return map[string]any{"open": false}
	}
	a.mu.Lock()
	cams := a.pbCams
	a.mu.Unlock()
	pb.Tick()
	lanes := []map[string]any{}
	for i, l := range pb.Lanes() {
		segs := [][2]int64{}
		for _, s := range l.Segments {
			segs = append(segs, [2]int64{s.Start.UnixMilli(), s.End.UnixMilli()})
		}
		m := map[string]any{"state": l.State.String(), "code": int(l.State), "segs": segs,
			"driftOK": l.DriftOK, "drift": l.Drift.Seconds()}
		if i < len(cams) {
			m["label"], m["dev"] = cams[i].Label(), cams[i].DeviceName
		}
		if !l.NextStart.IsZero() {
			m["next"] = l.NextStart.UnixMilli()
		}
		if l.Err != nil {
			m["err"] = describe(l.Err)
		}
		lanes = append(lanes, m)
		key := fmt.Sprintf("pb:%d", i)
		show := l.State == playback.Playing
		go a.video.setShow(key, show)
	}
	return map[string]any{"open": true, "now": pb.Now().UnixMilli(), "playing": pb.Playing(), "lanes": lanes}
}

// videoPlayer: window created on the UI thread, player created off it.
func (a *App) videoPlayer(key string) (media.Player, error) {
	w, err := a.video.window(key)
	if err != nil {
		return nil, err
	}
	return a.video.attach(w)
}

// isPTZModel: Hikvision PTZ / speed-dome families are DS-2DE, DS-2DF, DS-2DY
// (and their "iDS-2D" AI variants). Model name only: the camera's own PTZ
// capability is not queried, so a fixed camera can never be flagged by this
// but an unusual PTZ model could be missed.
func isPTZModel(m string) bool {
	m = strings.ToUpper(strings.TrimSpace(m))
	m = strings.TrimPrefix(m, "I")
	return strings.HasPrefix(m, "DS-2DE") || strings.HasPrefix(m, "DS-2DF") || strings.HasPrefix(m, "DS-2DY")
}

func (a *App) tilePlayer(key string) media.Player {
	w := a.video.lookup(key)
	if w == nil {
		return nil
	}
	a.video.mu.Lock()
	defer a.video.mu.Unlock()
	return w.player
}

func (ls *liveState) audio(idx int, on bool, vol int) error {
	ls.mu.Lock()
	var keys []int
	for i := range ls.bound {
		keys = append(keys, i)
	}
	ls.mu.Unlock()
	var err error
	for _, i := range keys {
		c, ok := ls.a.tilePlayer(fmt.Sprintf("live:%d", i)).(media.Controls)
		if !ok {
			continue
		}
		if e := c.SetAudio(on && i == idx, vol); e != nil && i == idx {
			err = e
		}
	}
	return err
}

// ptzModels: models the operator marked as PTZ (rebranded cameras are not
// recognisable by name).
func (a *App) ptzModels() map[string]bool {
	m := map[string]bool{}
	if a.HealthStore != nil {
		_ = json.Unmarshal([]byte(a.HealthStore.Setting("ptz.models", "{}")), &m)
	}
	return m
}
