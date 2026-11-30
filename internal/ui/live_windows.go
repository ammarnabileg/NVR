//go:build windows

package ui

import (
	"fmt"
	"math"
	"time"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"
	"github.com/lxn/win"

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
	msg       *walk.Label // centred status text, covered by video once playing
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
	gridBar *walk.Composite
	slot    *walk.CustomWidget
	tree    *walk.TreeView
	srcCB   *walk.ComboBox
	search  *walk.LineEdit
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
	var gridBtns []Widget
	for _, g := range catalog.Grids {
		g := g
		gridBtns = append(gridBtns, PushButton{MaxSize: Size{Width: 44}, MinSize: Size{Width: 44}, Text: fmt.Sprint(g),
			OnClicked: func() { t.setGrid(g) }})
	}
	toolbar := append([]Widget{
		PushButton{Text: "ملء الشاشة", OnClicked: func() { t.toggleZoom(t.sel) }},
		PushButton{Text: "حفظ التوزيع", OnClicked: t.saveLayout},
		PushButton{Text: "تفريغ المربع", OnClicked: func() { t.assign(t.sel, "") }},
		HSpacer{},
	}, gridBtns...)
	toolbar = append(toolbar, Label{Text: "التوزيع:"})
	return TabPage{
		Title:  "اللايف",
		Layout: HBox{MarginsZero: true, Spacing: 0},
		Children: []Widget{
			Composite{StretchFactor: 4, Layout: VBox{Margins: Margins{Left: 8, Top: 8, Right: 8, Bottom: 8}}, Children: []Widget{
				Composite{AssignTo: &t.gridBar, Layout: HBox{MarginsZero: true}, Children: toolbar},
				// walk gives no space to a container without a layout, so a greedy
				// placeholder takes the space and the tile host is pinned onto it.
				CustomWidget{AssignTo: &t.slot, StretchFactor: 4, Paint: paintDark},
				Composite{AssignTo: &t.host, Background: SolidColorBrush{Color: walk.RGB(18, 18, 20)}},
			}},
			Composite{MinSize: Size{Width: 300}, MaxSize: Size{Width: 300}, Layout: VBox{}, Children: []Widget{
				Label{Text: "بحث", TextColor: walk.RGB(90, 96, 110)},
				LineEdit{AssignTo: &t.search, CueBanner: "كاميرا، جهاز أو مجموعة", OnTextChanged: t.refreshCams},
				Label{Text: "المجموعات والتوزيعات", TextColor: walk.RGB(90, 96, 110)},
				ComboBox{AssignTo: &t.srcCB, OnCurrentIndexChanged: t.onSource},
				Label{Text: "الأجهزة — نقر مزدوج يضع الكاميرا في المربع المحدد", TextColor: walk.RGB(90, 96, 110)},
				TreeView{AssignTo: &t.tree, OnItemActivated: t.onCamActivated},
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
		vt.msg, _ = walk.NewLabel(vt.video)
		vt.msg.SetTextColor(walk.RGB(160, 165, 175))
		vt.msg.SetTextAlignment(walk.AlignCenter)
		vt.title.MouseDown().Attach(func(x, y int, b walk.MouseButton) { t.onTileClick(i) })
		vt.outer.SetVisible(false)
		t.tiles[i] = vt
	}
	t.host.SizeChanged().Attach(t.layoutTiles)
	pinToSlot(t.slot, t.host)
	t.ready = true
	t.markGrid()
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
	switch s.State {
	case live.Playing:
		vt.msg.SetText("")
	case live.Failed:
		vt.msg.SetText(Describe(s.Err))
	default:
		vt.msg.SetText(st)
	}
	vt.msg.SetTextColor(stateColor(s.State))
}

func (t *liveTab) refreshCams() {
	if !t.ready {
		return
	}
	loadTree(t.tree, t.app.Cat, t.search.Text())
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

func (t *liveTab) setGrid(n int) {
	if n == t.grid {
		return
	}
	for i := n; i < t.grid; i++ { // shrink: release players and GPU resources
		t.release(i)
	}
	t.grid = n
	t.zoomed = -1
	t.markGrid()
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
	if c, ok := selectedCamera(t.tree); ok {
		t.assign(t.sel, c.ID)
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
		vt.msg.SetBoundsPixels(walk.Rectangle{Y: (r.Height-18)/2 - 12, Width: r.Width, Height: 24})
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
	if cam == "" {
		vt.msg.SetText("اختر كاميرا من القائمة")
	} else {
		vt.msg.SetText("")
	}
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

// markGrid bolds the active layout button.
func (t *liveTab) markGrid() {
	if t.gridBar == nil {
		return
	}
	bold, _ := walk.NewFont("Segoe UI", 10, walk.FontBold)
	norm, _ := walk.NewFont("Segoe UI", 9, 0)
	ch := t.gridBar.Children()
	for i := 0; i < ch.Len(); i++ {
		if b, ok := ch.At(i).(*walk.PushButton); ok {
			if b.Text() == fmt.Sprint(t.grid) {
				b.SetFont(bold)
			} else if _, err := fmt.Sscan(b.Text(), new(int)); err == nil {
				b.SetFont(norm)
			}
		}
	}
}

func paintDark(c *walk.Canvas, r walk.Rectangle) error {
	b, err := walk.NewSolidColorBrush(walk.RGB(18, 18, 20))
	if err != nil {
		return err
	}
	defer b.Dispose()
	return c.FillRectanglePixels(b, c.BoundsPixels())
}

// pinToSlot keeps host exactly over slot (same parent), on top of it.
func pinToSlot(slot *walk.CustomWidget, host *walk.Composite) {
	sync := func() {
		host.SetBoundsPixels(slot.BoundsPixels())
		win.SetWindowPos(host.Handle(), win.HWND_TOP, 0, 0, 0, 0, win.SWP_NOMOVE|win.SWP_NOSIZE|win.SWP_NOACTIVATE)
	}
	slot.BoundsChanged().Attach(sync)
	sync()
}
