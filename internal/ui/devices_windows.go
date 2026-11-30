//go:build windows

package ui

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/lxn/walk"
	. "github.com/lxn/walk/declarative"

	"github.com/ammarnabileg/nvr/internal/catalog"
	"github.com/ammarnabileg/nvr/internal/provider"
)

type devRow struct {
	Name, Host, Model, Firmware, LastSync, LastError string
	dev                                              catalog.Device
}

type camRow struct {
	Label, Device, Channel, Status string
	cam                            catalog.Camera
}

func camRows(cs []catalog.Camera) []*camRow {
	out := make([]*camRow, 0, len(cs))
	for _, c := range cs {
		st := "متاحة"
		switch {
		case !c.Available:
			st = "غير متاحة (اختفت من الجهاز)"
		case !c.Online:
			st = "غير متصلة"
		}
		out = append(out, &camRow{Label: c.Label(), Device: c.DeviceName, Channel: c.ChannelKey, Status: st, cam: c})
	}
	return out
}

type devicesTab struct {
	app    *App
	devTV  *walk.TableView
	camTV  *walk.TableView
	search *walk.LineEdit
	devs   []*devRow
	cams   []*camRow
	ready  bool
}

func (t *devicesTab) page() TabPage {
	return TabPage{
		Title:  "الأجهزة والكاميرات",
		Layout: VBox{},
		Children: []Widget{
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				PushButton{Text: "إضافة جهاز", OnClicked: func() { t.edit(nil) }},
				PushButton{Text: "تعديل", OnClicked: func() {
					if r := t.selDev(); r != nil {
						t.edit(&r.dev)
					}
				}},
				PushButton{Text: "اختبار الاتصال", OnClicked: t.test},
				PushButton{Text: "جلب / مزامنة القنوات", OnClicked: t.sync},
				PushButton{Text: "حذف", OnClicked: t.del},
				HSpacer{},
			}},
			TableView{AssignTo: &t.devTV, MaxSize: Size{Height: 220}, Columns: []TableViewColumn{
				{Title: "الاسم", DataMember: "Name", Width: 180},
				{Title: "العنوان", DataMember: "Host", Width: 140},
				{Title: "الموديل", DataMember: "Model", Width: 140},
				{Title: "الـFirmware", DataMember: "Firmware", Width: 180},
				{Title: "آخر مزامنة", DataMember: "LastSync", Width: 160},
				{Title: "آخر خطأ", DataMember: "LastError", Width: 300},
			}},
			Composite{Layout: HBox{MarginsZero: true}, Children: []Widget{
				Label{Text: "بحث (كاميرا / جهاز / مجموعة):"},
				LineEdit{AssignTo: &t.search, OnTextChanged: t.refreshCams},
				PushButton{Text: "اسم عرض…", OnClicked: t.rename},
				PushButton{Text: "مجموعة من المحدد…", OnClicked: t.group},
			}},
			TableView{AssignTo: &t.camTV, MultiSelection: true, Columns: []TableViewColumn{
				{Title: "الكاميرا", DataMember: "Label", Width: 260},
				{Title: "الجهاز", DataMember: "Device", Width: 180},
				{Title: "القناة", DataMember: "Channel", Width: 100},
				{Title: "الحالة", DataMember: "Status", Width: 200},
			}},
		},
	}
}

func (t *devicesTab) init() { t.ready = true; t.refresh() }

func (t *devicesTab) refresh() {
	ds, err := t.app.Cat.Devices()
	if err != nil {
		t.app.errBox("قاعدة البيانات", err)
		return
	}
	t.devs = nil
	for _, d := range ds {
		t.devs = append(t.devs, &devRow{Name: d.Name, Host: d.Host, Model: d.Model, Firmware: d.Firmware,
			LastSync: localTime(d.LastSync), LastError: d.LastError, dev: d})
	}
	t.devTV.SetModel(t.devs)
	t.refreshCams()
}

func (t *devicesTab) refreshCams() {
	if !t.ready {
		return
	}
	cs, err := t.app.Cat.Search(t.search.Text(), 2000)
	if err != nil {
		return
	}
	t.cams = camRows(cs)
	t.camTV.SetModel(t.cams)
}

func (t *devicesTab) selDev() *devRow {
	i := t.devTV.CurrentIndex()
	if i < 0 || i >= len(t.devs) {
		walk.MsgBox(t.app.mw, "الأجهزة", "اختر جهازًا أولًا", walk.MsgBoxIconInformation)
		return nil
	}
	return t.devs[i]
}

func (t *devicesTab) selCams() []catalog.Camera {
	var out []catalog.Camera
	for _, i := range t.camTV.SelectedIndexes() {
		if i < len(t.cams) {
			out = append(out, t.cams[i].cam)
		}
	}
	return out
}

func (t *devicesTab) test() {
	r := t.selDev()
	if r == nil {
		return
	}
	d := r.dev
	p, err := provider.Get(d.Vendor)
	if err == nil {
		var cfg provider.DeviceConfig
		if cfg, err = t.app.Cat.Config(d); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			var info provider.DeviceInfo
			info, _, err = p.TestConnection(ctx, cfg)
			cancel()
			if err == nil {
				d.Model, d.Serial, d.Firmware, d.LastError = info.Model, info.Serial, info.Firmware, ""
				_ = t.app.Cat.SaveDevice(&d, "")
				walk.MsgBox(t.app.mw, "اختبار الاتصال", fmt.Sprintf("تم الاتصال.\r\nالموديل: %s\r\nالرقم التسلسلي: %s\r\nالـFirmware: %s\r\nفرق توقيت الجهاز عن UTC: %s",
					info.Model, info.Serial, info.Firmware, info.UTCOffset), walk.MsgBoxIconInformation)
			}
		}
	}
	if err != nil {
		t.app.Cat.SetDeviceError(d.ID, err)
		t.app.errBox("اختبار الاتصال", err)
	}
	t.refresh()
}

func (t *devicesTab) sync() {
	r := t.selDev()
	if r == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	res, err := t.app.Cat.Sync(ctx, r.dev)
	cancel()
	if err != nil {
		t.app.errBox("جلب القنوات (لم يُحذف أي شيء)", err)
	} else {
		walk.MsgBox(t.app.mw, "جلب القنوات", fmt.Sprintf("جديدة: %d\r\nمحدّثة: %d\r\nعُلّمت غير متاحة: %d", res.Added, res.Updated, res.MarkedUnavailable), walk.MsgBoxIconInformation)
	}
	t.refresh()
}

func (t *devicesTab) del() {
	r := t.selDev()
	if r == nil {
		return
	}
	if walk.MsgBox(t.app.mw, "حذف", "حذف الجهاز "+r.Name+" وكل قنواته من الدليل؟", walk.MsgBoxYesNo|walk.MsgBoxIconQuestion) != walk.DlgCmdYes {
		return
	}
	if err := t.app.Cat.DeleteDevice(r.dev.ID); err != nil {
		t.app.errBox("حذف", err)
	}
	t.refresh()
}

func (t *devicesTab) rename() {
	cs := t.selCams()
	if len(cs) != 1 {
		walk.MsgBox(t.app.mw, "اسم عرض", "اختر كاميرا واحدة", walk.MsgBoxIconInformation)
		return
	}
	if name, ok := prompt(t.app.mw, "اسم العرض (فارغ = اسم الجهاز)", cs[0].DisplayName); ok {
		_ = t.app.Cat.SetDisplayName(cs[0].ID, name)
		t.refreshCams()
	}
}

func (t *devicesTab) group() {
	cs := t.selCams()
	if len(cs) == 0 {
		walk.MsgBox(t.app.mw, "مجموعة", "حدّد الكاميرات أولًا (Ctrl/Shift)", walk.MsgBoxIconInformation)
		return
	}
	name, ok := prompt(t.app.mw, "اسم المجموعة (اسم موجود = استبدال أعضائها)", "")
	if !ok || name == "" {
		return
	}
	var ids []string
	for _, c := range cs {
		ids = append(ids, c.ID)
	}
	if _, err := t.app.Cat.SaveGroup(name, ids); err != nil {
		t.app.errBox("مجموعة", err)
	}
	t.app.lv.reloadSources()
}

func (t *devicesTab) edit(existing *catalog.Device) {
	d := catalog.Device{Vendor: "hikvision", HTTPPort: 80, RTSPPort: 554, ClockAuto: true, ClockOffsetMin: 180} // Kuwait UTC+3, no DST
	if existing != nil {
		d = *existing
	}
	var dlg *walk.Dialog
	var name, host, user, pass, httpPort, rtspPort, offset *walk.LineEdit
	var https, auto, wireUTC *walk.CheckBox
	var ok, cancel *walk.PushButton
	_, err := Dialog{
		AssignTo: &dlg, Title: "جهاز NVR", DefaultButton: &ok, CancelButton: &cancel,
		RightToLeftLayout: true, RightToLeftReading: true, MinSize: Size{Width: 460},
		Layout: Grid{Columns: 2},
		Children: []Widget{
			Label{Text: "اسم وصفي"}, LineEdit{AssignTo: &name, Text: d.Name},
			Label{Text: "IP / Hostname"}, LineEdit{AssignTo: &host, Text: d.Host},
			Label{Text: "منفذ HTTP (ISAPI)"}, LineEdit{AssignTo: &httpPort, Text: strconv.Itoa(d.HTTPPort)},
			Label{Text: "HTTPS"}, CheckBox{AssignTo: &https, Checked: d.HTTPS},
			Label{Text: "منفذ RTSP"}, LineEdit{AssignTo: &rtspPort, Text: strconv.Itoa(d.RTSPPort)},
			Label{Text: "اسم المستخدم"}, LineEdit{AssignTo: &user, Text: d.Username},
			Label{Text: "كلمة المرور (فارغة = بدون تغيير)"}, LineEdit{AssignTo: &pass, PasswordMode: true},
			Label{Text: "اكتشاف فرق التوقيت من الجهاز"}, CheckBox{AssignTo: &auto, Checked: d.ClockAuto},
			Label{Text: "فرق التوقيت اليدوي (دقائق، +180 = UTC+3)"}, LineEdit{AssignTo: &offset, Text: strconv.Itoa(d.ClockOffsetMin)},
			Label{Text: "الجهاز يرسل UTC فعليًا"}, CheckBox{AssignTo: &wireUTC, Checked: d.ClockWireUTC},
			PushButton{AssignTo: &ok, Text: "حفظ", OnClicked: func() {
				d.Name, d.Host, d.Username = name.Text(), host.Text(), user.Text()
				d.HTTPPort, _ = strconv.Atoi(httpPort.Text())
				d.RTSPPort, _ = strconv.Atoi(rtspPort.Text())
				d.ClockOffsetMin, _ = strconv.Atoi(offset.Text())
				d.HTTPS, d.ClockAuto, d.ClockWireUTC = https.Checked(), auto.Checked(), wireUTC.Checked()
				if d.Name == "" || d.Host == "" || d.Username == "" || (existing == nil && pass.Text() == "") {
					walk.MsgBox(dlg, "جهاز NVR", "الاسم والعنوان واسم المستخدم وكلمة المرور مطلوبة", walk.MsgBoxIconWarning)
					return
				}
				if err := t.app.Cat.SaveDevice(&d, pass.Text()); err != nil {
					t.app.errBox("حفظ", err)
					return
				}
				dlg.Accept()
			}},
			PushButton{AssignTo: &cancel, Text: "إلغاء", OnClicked: func() { dlg.Cancel() }},
		},
	}.Run(t.app.mw)
	if err != nil {
		t.app.errBox("نافذة", err)
	}
	t.refresh()
}

func prompt(owner walk.Form, label, initial string) (string, bool) {
	var dlg *walk.Dialog
	var le *walk.LineEdit
	var ok, cancel *walk.PushButton
	res := false
	Dialog{
		AssignTo: &dlg, Title: label, DefaultButton: &ok, CancelButton: &cancel,
		RightToLeftLayout: true, RightToLeftReading: true, MinSize: Size{Width: 360},
		Layout: VBox{},
		Children: []Widget{
			Label{Text: label},
			LineEdit{AssignTo: &le, Text: initial},
			Composite{Layout: HBox{}, Children: []Widget{
				PushButton{AssignTo: &ok, Text: "موافق", OnClicked: func() { res = true; dlg.Accept() }},
				PushButton{AssignTo: &cancel, Text: "إلغاء", OnClicked: func() { dlg.Cancel() }},
			}},
		},
	}.Run(owner)
	if !res {
		return "", false
	}
	return le.Text(), true
}

// localTime shows stored UTC RFC3339 timestamps in operator local time.
func localTime(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return s
	}
	return t.Local().Format("2006-01-02 15:04:05")
}
