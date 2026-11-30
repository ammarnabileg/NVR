//go:build windows

package ui

import (
	"fmt"
	"math"
	"time"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"

	"github.com/ammarnabileg/nvr/internal/catalog"
	"github.com/ammarnabileg/nvr/internal/live"
	"github.com/ammarnabileg/nvr/internal/media"
	"github.com/ammarnabileg/nvr/internal/provider"
)

const maxTiles = 64

type videoTile struct {
	outer     *walk.Composite
	title     *walk.Label
	video     *walk.Composite
	player    media.Player
	label     string
	lastClick time.Time
}

type source struct {
	name   string
	group  *catalog.Group
	layout *catalog.Layout
}

type liveTab struct {
	app     *App
	host    *walk.Composite
	gridCB  *walk.ComboBox
	srcCB   *walk.ComboBox
	search  *walk.LineEdit
	camTV   *walk.TableView
	cams    []*camRow
	tiles   [maxTiles]*videoTile
	mgr     *live.Manager
	grid    int
	cells   map[int]string
	sel     int
	zoomed  int
	active  bool
	sources []source
	ready   bool // set after init; walk fires change events during Create
}

func (t *liveTab) page() TabPage {
	grids := []string{}
	for _, g := range catalog.Grids {
		grids = append(grids, fmt.Sprint(g))
	}
	return TabPage{
		Title:  "اللايف",
		Layout: HBox{MarginsZero: true},
		Children: []Widget{
			Composite{AssignTo: &t.host, StretchFactor: 4, Background: SolidColorBrush{Color: walk.RGB(18, 18, 20)}},
			Composite{MaxSize: Size{Width: 300}, Layout: VBox{}, Children: []Widget{
				Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
					Label{Text: "عدد المربعات:"},
					ComboBox{AssignTo: &t.gridCB, Model: grids, CurrentIndex: 3, OnCurrentIndexChanged: t.onGrid},
				}},
				Label{Text: "مجموعة / توزيع محفوظ:"},
				ComboBox{AssignTo: &t.srcCB, OnCurrentIndexChanged: t.onSource},
				PushButton{Text: "حفظ التوزيع الحالي…", OnClicked: t.saveLayout},
				PushButton{Text: "تفريغ المربع المحدد", OnClicked: func() { t.assign(t.sel, "") }},
				Label{Text: "بحث ثم نقر مزدوج لوضع الكاميرا في المربع المحدد:"},
				LineEdit{AssignTo: &t.search, OnTextChanged: t.refreshCams},
				TableView{AssignTo: &t.camTV, OnItemActivated: t.onCamActivated, Columns: []TableViewColumn{
					{Title: "الكاميرا", DataMember: "Label", Width: 150},
					{Title: "الجهاز", DataMember: "Device", Width: 110},
				}},
			}},
		},
	}
}

func (t *liveTab) init() {
	noMirror(t.host)
	t.cells = map[int]string{}
	t.grid = 16
	t.zoomed = -1
	t.mgr = t.newMgr()
	black, _ := walk.NewSolidColorBrush(walk.RGB(0, 0, 0))
	for i := 0; i < maxTiles; i++ {
		i := i
		vt := &videoTile{}
		vt.outer, _ = walk.NewComposite(t.host)
		noMirror(vt.outer)
		vt.title, _ = walk.NewLabel(vt.outer)
		styleTitle(vt.title)
		vt.title.SetText(fmt.Sprintf("%d", i+1))
		vt.video, _ = walk.NewComposite(vt.outer)
		vt.video.SetBackground(black)
		noMirror(vt.video)
		vt.title.MouseDown().Attach(func(x, y int, b walk.MouseButton) { t.onTileClick(i) })
		vt.outer.SetVisible(false)
		t.tiles[i] = vt
	}
	t.host.SizeChanged().Attach(t.layoutTiles)
	t.ready = true
	t.reloadSources()
	t.refreshCams()
	t.layoutTiles()
}

func (t *liveTab) newMgr() *live.Manager {
	return live.New(t.app.Resolve, t.app.Diag, live.Options{
		PerDeviceConcurrency: 4,
		OnStatus: func(s live.TileStatus) {
			t.app.mw.Synchronize(func() { t.showStatus(s) })
		},
	})
}

func (t *liveTab) showStatus(s live.TileStatus) {
	vt := t.tiles[s.Tile]
	st := map[live.State]string{live.Idle: "", live.Connecting: "جارٍ الاتصال…", live.Playing: "",
		live.Retrying: fmt.Sprintf("انقطع — إعادة المحاولة (%d)", s.Attempt), live.Failed: "فشل"}[s.State]
	txt := fmt.Sprintf("%d  %s", s.Tile+1, vt.label)
	if st != "" {
		txt += "  — " + st
	}
	if s.Err != nil && s.State == live.Failed {
		txt += ": " + Describe(s.Err)
	}
	vt.title.SetText(txt)
	vt.title.SetTextColor(stateColor(s.State))
}

func (t *liveTab) refreshCams() {
	if !t.ready {
		return
	}
	cs, err := t.app.Cat.Search(t.search.Text(), 500)
	if err == nil {
		t.cams = camRows(cs)
		t.camTV.SetModel(t.cams)
	}
}

func (t *liveTab) reloadSources() {
	t.sources = []source{{name: "— يدوي —"}}
	if gs, err := t.app.Cat.Groups(); err == nil {
		for i := range gs {
			t.sources = append(t.sources, source{name: "مجموعة: " + gs[i].Name, group: &gs[i]})
		}
	}
	if ls, err := t.app.Cat.Layouts(); err == nil {
		for i := range ls {
			t.sources = append(t.sources, source{name: "توزيع: " + ls[i].Name, layout: &ls[i]})
		}
	}
	names := make([]string, len(t.sources))
	for i, s := range t.sources {
		names[i] = s.name
	}
	t.srcCB.SetModel(names)
}

func (t *liveTab) onGrid() {
	if !t.ready {
		return
	}
	i := t.gridCB.CurrentIndex()
	if i < 0 {
		return
	}
	t.setGrid(catalog.Grids[i])
}

func (t *liveTab) setGrid(n int) {
	if n == t.grid {
		return
	}
	for i := n; i < t.grid; i++ { // shrink: release players and GPU resources
		t.release(i)
	}
	t.grid = n
	t.zoomed = -1
	t.layoutTiles()
	t.applyAll()
}

func (t *liveTab) onSource() {
	if !t.ready {
		return
	}
	i := t.srcCB.CurrentIndex()
	if i <= 0 || i >= len(t.sources) {
		return
	}
	s := t.sources[i]
	cells := map[int]string{}
	grid := t.grid
	if s.group != nil {
		cs, err := t.app.Cat.GroupCameras(s.group.ID)
		if err != nil {
			return
		}
		grid = fitGrid(len(cs))
		for k, c := range cs {
			if k < grid {
				cells[k] = c.ID
			}
		}
	} else if s.layout != nil {
		grid = s.layout.Grid
		for k, v := range s.layout.Cells {
			cells[k] = v
		}
	}
	t.cells = cells
	for gi, g := range catalog.Grids {
		if g == grid {
			t.gridCB.SetCurrentIndex(gi)
		}
	}
	t.setGrid(grid)
	t.applyAll()
}

func fitGrid(n int) int {
	for _, g := range catalog.Grids {
		if g >= n {
			return g
		}
	}
	return 64
}

func (t *liveTab) saveLayout() {
	name, ok := prompt(t.app.mw, "اسم التوزيع", "")
	if !ok || name == "" {
		return
	}
	l := &catalog.Layout{Name: name, Grid: t.grid, Cells: t.cells}
	if err := t.app.Cat.SaveLayout(l); err != nil {
		t.app.errBox("حفظ التوزيع", err)
	}
	t.reloadSources()
}

func (t *liveTab) onCamActivated() {
	i := t.camTV.CurrentIndex()
	if i >= 0 && i < len(t.cams) {
		t.assign(t.sel, t.cams[i].cam.ID)
	}
}

func (t *liveTab) onTileClick(i int) {
	vt := t.tiles[i]
	if time.Since(vt.lastClick) < 400*time.Millisecond { // double click = zoom toggle
		t.toggleZoom(i)
	}
	vt.lastClick = time.Now()
	t.sel = i
}

func (t *liveTab) toggleZoom(i int) {
	if !t.active {
		return
	}
	if t.zoomed == i {
		t.zoomed = -1
		t.mgr.SetQuality(i, provider.SubStream)
	} else {
		if t.zoomed >= 0 {
			t.mgr.SetQuality(t.zoomed, provider.SubStream)
		}
		t.zoomed = i
		t.mgr.SetQuality(i, provider.MainStream)
	}
	t.layoutTiles()
}

func (t *liveTab) layoutTiles() {
	if !t.ready {
		return
	}
	b := t.host.ClientBoundsPixels()
	cols := int(math.Sqrt(float64(t.grid)))
	if cols < 1 {
		cols = 1
	}
	w, h := b.Width/cols, b.Height/cols
	for i, vt := range t.tiles {
		vis := i < t.grid && (t.zoomed < 0 || t.zoomed == i)
		vt.outer.SetVisible(vis)
		if !vis {
			continue
		}
		r := walk.Rectangle{X: (i % cols) * w, Y: (i / cols) * h, Width: w - 2, Height: h - 2}
		if t.zoomed == i {
			r = walk.Rectangle{Width: b.Width, Height: b.Height}
		}
		vt.outer.SetBoundsPixels(r)
		vt.title.SetBoundsPixels(walk.Rectangle{Width: r.Width, Height: 18})
		vt.video.SetBoundsPixels(walk.Rectangle{Y: 18, Width: r.Width, Height: r.Height - 18})
	}
}

func (t *liveTab) ensurePlayer(i int) bool {
	vt := t.tiles[i]
	if vt.player != nil {
		return true
	}
	if t.app.MediaErr != nil {
		vt.title.SetText(fmt.Sprintf("%d  محرك الفيديو غير متوفر", i+1))
		return false
	}
	p, err := t.app.NewVideo(uintptr(vt.video.Handle()))
	if err != nil {
		vt.title.SetText(fmt.Sprintf("%d  %v", i+1, err))
		return false
	}
	vt.player = p
	t.mgr.Bind(i, p)
	return true
}

func (t *liveTab) release(i int) {
	vt := t.tiles[i]
	if p := t.mgr.Unbind(i); p != nil {
		p.Close()
	}
	vt.player = nil
}

func (t *liveTab) assign(i int, cam string) {
	if i < 0 || i >= t.grid {
		return
	}
	if cam == "" {
		delete(t.cells, i)
	} else {
		t.cells[i] = cam
	}
	t.applyTile(i)
}

func (t *liveTab) applyTile(i int) {
	vt := t.tiles[i]
	cam := t.cells[i]
	vt.label = ""
	if c, err := t.app.Cat.Camera(cam); err == nil {
		vt.label = c.Label()
	}
	vt.title.SetText(fmt.Sprintf("%d  %s", i+1, vt.label))
	if !t.active {
		return
	}
	if cam == "" {
		t.mgr.Clear(i)
		return
	}
	if !t.ensurePlayer(i) {
		return
	}
	q := provider.SubStream
	if t.zoomed == i {
		q = provider.MainStream
	}
	t.mgr.Assign(i, cam, q)
}

func (t *liveTab) applyAll() {
	for i := 0; i < t.grid; i++ {
		t.applyTile(i)
	}
}

func (t *liveTab) enter() {
	if t.active {
		return
	}
	t.active = true
	t.applyAll()
}

// leave closes every live session and destroys every mpv instance, so no
// decoder, GPU context or socket survives leaving the screen.
func (t *liveTab) leave() {
	if !t.active {
		return
	}
	t.active = false
	t.mgr.Close()
	for i := range t.tiles {
		if t.tiles[i].player != nil {
			t.tiles[i].player.Close()
			t.tiles[i].player = nil
		}
	}
	t.mgr = t.newMgr()
}

var titleBrush, _ = walk.NewSolidColorBrush(walk.RGB(38, 40, 46))

func styleTitle(l *walk.Label) {
	l.SetBackground(titleBrush)
	l.SetTextColor(walk.RGB(225, 228, 235))
	if f, err := walk.NewFont("Segoe UI", 9, walk.FontBold); err == nil {
		l.SetFont(f)
	}
}

func stateColor(s live.State) walk.Color {
	switch s {
	case live.Playing:
		return walk.RGB(120, 220, 140)
	case live.Connecting, live.Retrying:
		return walk.RGB(240, 200, 90)
	case live.Failed:
		return walk.RGB(255, 110, 110)
	}
	return walk.RGB(225, 228, 235)
}
