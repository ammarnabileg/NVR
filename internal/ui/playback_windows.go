//go:build windows

package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"

	"github.com/ammarnabileg/nvr/internal/catalog"
	"github.com/ammarnabileg/nvr/internal/playback"
)

var spans = []time.Duration{24 * time.Hour, 6 * time.Hour, time.Hour, 15 * time.Minute}

type playbackTab struct {
	app      *App
	search   *walk.LineEdit
	camTV    *walk.TableView
	cams     []*camRow
	chosen   []catalog.Camera
	chosenL  *walk.Label
	date     *walk.DateEdit
	clock    *walk.LineEdit
	spanCB   *walk.ComboBox
	cursorL  *walk.Label
	host     *walk.Composite
	tl       *walk.CustomWidget
	tiles    [playback.MaxLanes]*videoTile
	coord    *playback.Coordinator
	day      time.Time // local midnight of the reviewed day
	labels   []string
	dragging bool
	ready    bool
}

func (t *playbackTab) page() TabPage {
	return TabPage{
		Title:  "المراجعة (Playback)",
		Layout: HBox{MarginsZero: true},
		Children: []Widget{
			Composite{StretchFactor: 4, Layout: VBox{MarginsZero: true}, Children: []Widget{
				Composite{AssignTo: &t.host, StretchFactor: 4, MinSize: Size{Height: 320}, Background: SolidColorBrush{Color: walk.RGB(18, 18, 20)}},
				Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
					PushButton{Text: "تشغيل", OnClicked: func() {
						if t.coord != nil {
							t.coord.Play()
						}
					}},
					PushButton{Text: "إيقاف مؤقت", OnClicked: func() {
						if t.coord != nil {
							t.coord.Pause()
						}
					}},
					Label{Text: "نطاق الخط الزمني:"},
					ComboBox{AssignTo: &t.spanCB, Model: []string{"24 ساعة", "6 ساعات", "ساعة", "15 دقيقة"}, CurrentIndex: 1,
						OnCurrentIndexChanged: func() {
							if t.ready {
								t.tl.Invalidate()
							}
						}},
					Label{AssignTo: &t.cursorL, Font: Font{PointSize: 12, Bold: true}},
					HSpacer{},
				}},
				CustomWidget{AssignTo: &t.tl, MinSize: Size{Height: 8*22 + 24}, MaxSize: Size{Height: 8*22 + 24},
					DoubleBuffering: true, Paint: t.paint},
			}},
			Composite{MaxSize: Size{Width: 300}, Layout: VBox{}, Children: []Widget{
				Label{Text: "بحث عن كاميرا:"},
				LineEdit{AssignTo: &t.search, OnTextChanged: t.refreshCams},
				TableView{AssignTo: &t.camTV, MultiSelection: true, Columns: []TableViewColumn{
					{Title: "الكاميرا", DataMember: "Label", Width: 150},
					{Title: "الجهاز", DataMember: "Device", Width: 110},
				}},
				Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
					PushButton{Text: "إضافة المحدد", OnClicked: t.add},
					PushButton{Text: "مسح القائمة", OnClicked: func() { t.chosen = nil; t.showChosen() }},
				}},
				Label{AssignTo: &t.chosenL, Text: "لم تُختر كاميرات (حتى 8)"},
				Label{Text: "التاريخ:"},
				DateEdit{AssignTo: &t.date},
				Label{Text: "الوقت (HH:MM أو HH:MM:SS):"},
				LineEdit{AssignTo: &t.clock, Text: "10:15"},
				PushButton{Text: "فتح المراجعة", OnClicked: t.open},
			}},
		},
	}
}

func (t *playbackTab) init() {
	noMirror(t.host)
	noMirror(t.tl)
	black, _ := walk.NewSolidColorBrush(walk.RGB(0, 0, 0))
	for i := range t.tiles {
		vt := &videoTile{}
		vt.outer, _ = walk.NewComposite(t.host)
		noMirror(vt.outer)
		vt.title, _ = walk.NewLabel(vt.outer)
		styleTitle(vt.title)
		vt.video, _ = walk.NewComposite(vt.outer)
		vt.video.SetBackground(black)
		noMirror(vt.video)
		vt.outer.SetVisible(false)
		t.tiles[i] = vt
	}
	t.host.SizeChanged().Attach(t.layout)
	t.tl.MouseDown().Attach(func(x, y int, b walk.MouseButton) {
		if b == walk.LeftButton {
			t.dragging = true
			t.seekAt(x)
		}
	})
	t.tl.MouseMove().Attach(func(x, y int, b walk.MouseButton) {
		if t.dragging {
			t.seekAt(x)
		}
	})
	t.tl.MouseUp().Attach(func(x, y int, b walk.MouseButton) { t.dragging = false })
	t.ready = true
	t.refreshCams()
}

func (t *playbackTab) refreshCams() {
	if !t.ready {
		return
	}
	cs, err := t.app.Cat.Search(t.search.Text(), 500)
	if err == nil {
		t.cams = camRows(cs)
		t.camTV.SetModel(t.cams)
	}
}

func (t *playbackTab) add() {
	for _, i := range t.camTV.SelectedIndexes() {
		if i >= len(t.cams) || len(t.chosen) >= playback.MaxLanes {
			continue
		}
		dup := false
		for _, c := range t.chosen {
			dup = dup || c.ID == t.cams[i].cam.ID
		}
		if !dup {
			t.chosen = append(t.chosen, t.cams[i].cam)
		}
	}
	t.showChosen()
}

func (t *playbackTab) showChosen() {
	if len(t.chosen) == 0 {
		t.chosenL.SetText("لم تُختر كاميرات (حتى 8)")
		return
	}
	var n []string
	for _, c := range t.chosen {
		n = append(n, c.Label())
	}
	t.chosenL.SetText(fmt.Sprintf("%d/8: %s", len(t.chosen), strings.Join(n, "، ")))
}

func parseClock(s string) (time.Duration, error) {
	for _, f := range []string{"15:04:05", "15:04"} {
		if tm, err := time.Parse(f, strings.TrimSpace(s)); err == nil {
			return time.Duration(tm.Hour())*time.Hour + time.Duration(tm.Minute())*time.Minute + time.Duration(tm.Second())*time.Second, nil
		}
	}
	return 0, fmt.Errorf("صيغة الوقت غير صحيحة: %q", s)
}

func (t *playbackTab) open() {
	if len(t.chosen) == 0 {
		walk.MsgBox(t.app.mw, "المراجعة", "اختر كاميرا واحدة على الأقل", walk.MsgBoxIconInformation)
		return
	}
	if t.app.MediaErr != nil {
		t.app.errBox("المراجعة", t.app.MediaErr)
		return
	}
	off, err := parseClock(t.clock.Text())
	if err != nil {
		walk.MsgBox(t.app.mw, "المراجعة", err.Error(), walk.MsgBoxIconWarning)
		return
	}
	d := t.date.Date()
	t.day = time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, time.Local) // operator local day
	at := t.day.Add(off)
	t.leave()
	t.coord = playback.New(t.app.Resolve, t.app.Diag, playback.Options{})
	var specs []playback.LaneSpec
	t.labels = nil
	for i, c := range t.chosen {
		vt := t.tiles[i]
		p, err := t.app.NewVideo(uintptr(vt.video.Handle()))
		if err != nil {
			t.app.errBox("محرك الفيديو", err)
			t.leave()
			return
		}
		vt.player = p
		vt.label = c.Label()
		t.labels = append(t.labels, c.Label())
		specs = append(specs, playback.LaneSpec{CameraID: c.ID, Player: p})
	}
	t.layout()
	// search window: the selected local day plus 1h margin either side so a
	// recording crossing midnight is shown continuous.
	from, to := t.day.Add(-time.Hour).UTC(), t.day.Add(25*time.Hour).UTC()
	if err := t.coord.Load(specs, from, to); err != nil {
		t.app.errBox("المراجعة", err)
		return
	}
	t.coord.SeekNow(at)
	t.coord.Play()
}

func (t *playbackTab) layout() {
	b := t.host.ClientBoundsPixels()
	n := len(t.labels)
	cols, rows := 1, 1
	switch {
	case n > 4:
		cols, rows = 4, 2
	case n > 2:
		cols, rows = 2, 2
	case n == 2:
		cols = 2
	}
	w, h := b.Width/cols, b.Height/rows
	for i, vt := range t.tiles {
		vis := i < n
		vt.outer.SetVisible(vis)
		if !vis {
			continue
		}
		r := walk.Rectangle{X: (i % cols) * w, Y: (i / cols) * h, Width: w - 2, Height: h - 2}
		vt.outer.SetBoundsPixels(r)
		vt.title.SetBoundsPixels(walk.Rectangle{Width: r.Width, Height: 18})
		vt.video.SetBoundsPixels(walk.Rectangle{Y: 18, Width: r.Width, Height: r.Height - 18})
	}
}

func (t *playbackTab) window() (time.Time, time.Time) {
	span := spans[0]
	if i := t.spanCB.CurrentIndex(); i >= 0 {
		span = spans[i]
	}
	start, end := t.day, t.day.Add(24*time.Hour)
	if t.coord != nil && span < 24*time.Hour {
		cur := t.coord.Now().In(time.Local)
		start = cur.Add(-span / 2)
		end = start.Add(span)
	}
	return start, end
}

const tlLabelW = 140

func (t *playbackTab) seekAt(x int) {
	if t.coord == nil {
		return
	}
	b := t.tl.ClientBoundsPixels()
	start, end := t.window()
	w := b.Width - tlLabelW
	if w <= 0 {
		return
	}
	if x < tlLabelW {
		x = tlLabelW
	}
	frac := float64(x-tlLabelW) / float64(w)
	if frac > 1 {
		frac = 1
	}
	t.coord.Seek(start.Add(time.Duration(frac * float64(end.Sub(start)))))
	t.tl.Invalidate()
}

func (t *playbackTab) paint(c *walk.Canvas, _ walk.Rectangle) error {
	b := t.tl.ClientBoundsPixels()
	bg, _ := walk.NewSolidColorBrush(walk.RGB(30, 30, 30))
	defer bg.Dispose()
	rec, _ := walk.NewSolidColorBrush(walk.RGB(46, 160, 67))
	defer rec.Dispose()
	gap, _ := walk.NewSolidColorBrush(walk.RGB(70, 70, 70))
	defer gap.Dispose()
	cursor, _ := walk.NewCosmeticPen(walk.PenSolid, walk.RGB(230, 40, 40))
	defer cursor.Dispose()
	font, _ := walk.NewFont("Segoe UI", 8, 0)
	defer font.Dispose()
	c.FillRectanglePixels(bg, b)
	if t.coord == nil {
		return nil
	}
	start, end := t.window()
	w := b.Width - tlLabelW
	span := end.Sub(start)
	xOf := func(tm time.Time) int {
		return tlLabelW + int(float64(w)*float64(tm.Sub(start))/float64(span))
	}
	// hour ticks
	for h := start.Truncate(time.Hour); h.Before(end); h = h.Add(time.Hour) {
		if h.Before(start) {
			continue
		}
		c.DrawTextPixels(h.Format("15:04"), font, walk.RGB(200, 200, 200), walk.Rectangle{X: xOf(h), Y: 2, Width: 50, Height: 16}, walk.TextLeft)
	}
	for i, l := range t.coord.Lanes() {
		y := 22 + i*22
		name := ""
		if i < len(t.labels) {
			name = t.labels[i]
		}
		c.DrawTextPixels(name, font, walk.RGB(230, 230, 230), walk.Rectangle{X: 2, Y: y, Width: tlLabelW - 4, Height: 18}, walk.TextLeft|walk.TextEndEllipsis)
		c.FillRectanglePixels(gap, walk.Rectangle{X: tlLabelW, Y: y + 2, Width: w, Height: 16})
		for _, s := range l.Segments {
			if !s.End.After(start) || !s.Start.Before(end) {
				continue
			}
			x0, x1 := xOf(maxT(s.Start, start)), xOf(minT(s.End, end))
			if x1 <= x0 {
				x1 = x0 + 1
			}
			c.FillRectanglePixels(rec, walk.Rectangle{X: x0, Y: y + 2, Width: x1 - x0, Height: 16})
		}
	}
	cx := xOf(t.coord.Now())
	c.DrawLinePixels(cursor, walk.Point{X: cx, Y: 0}, walk.Point{X: cx, Y: b.Height})
	return nil
}

func maxT(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
func minT(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (t *playbackTab) tick() {
	if !t.ready || t.coord == nil {
		return
	}
	t.coord.Tick()
	t.cursorL.SetText(t.coord.Now().In(time.Local).Format("2006-01-02 15:04:05"))
	for i, l := range t.coord.Lanes() {
		if i >= len(t.tiles) {
			break
		}
		vt := t.tiles[i]
		txt := vt.label + " — " + l.State.String()
		switch l.State {
		case playback.Gap:
			txt += " حتى " + l.NextStart.In(time.Local).Format("15:04:05")
		case playback.Playing:
			if l.DriftOK {
				txt += fmt.Sprintf(" (انحراف ≈ %.1fث)", l.Drift.Seconds())
			}
		}
		if l.Err != nil && l.State != playback.Playing {
			txt += ": " + strings.SplitN(Describe(l.Err), "\r\n", 2)[0]
		}
		if vt.title.Text() != txt {
			vt.title.SetText(txt)
			vt.title.SetTextColor(laneColor(l.State))
		}
	}
	t.tl.Invalidate()
}

func (t *playbackTab) enter() {}

// leave cancels searches/seeks and releases every playback session/player.
func (t *playbackTab) leave() {
	if t.coord != nil {
		t.coord.Close()
		t.coord = nil
	}
	for _, vt := range t.tiles {
		if vt != nil && vt.player != nil {
			vt.player.Close()
			vt.player = nil
		}
	}
}

func laneColor(s playback.LaneState) walk.Color {
	switch s {
	case playback.Playing:
		return walk.RGB(120, 220, 140)
	case playback.Loading, playback.Gap:
		return walk.RGB(240, 200, 90)
	case playback.NoRecording:
		return walk.RGB(180, 185, 195)
	}
	return walk.RGB(255, 110, 110)
}
