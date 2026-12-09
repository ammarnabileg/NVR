package health

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/ammarnabileg/nvr/internal/catalog"
	"github.com/ammarnabileg/nvr/internal/provider"
	"github.com/ammarnabileg/nvr/internal/store"
)

func codes(r *Report) map[string]Severity {
	m := map[string]Severity{}
	for _, f := range r.Findings {
		m[f.Code+"/"+f.Camera+f.Device] = f.Severity
	}
	return m
}

func TestEvaluateRules(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	r := &Report{Policy: DefaultPolicy(),
		Devices: []DeviceRow{
			{Name: "A", Health: provider.DeviceHealth{Reachable: true, DisksKnown: true, ClockKnown: true, ClockDrift: 90 * time.Second,
				Disks:        []provider.Disk{{Name: "hdd1", Status: "ok"}, {Name: "hdd2", Status: "error"}},
				FirmwareDate: now.AddDate(-3, 0, 0), Firmware: "V4 build 231205", DefaultAdminUser: true}},
			{Name: "B", Error: "timeout"},
		},
		Cameras: []CameraRow{
			{ID: "1", Name: "gate", Device: "A", Online: true, Health: provider.CameraHealth{Checked: true, Recorded24h: 20 * time.Hour, Oldest: now.AddDate(0, 0, -45)}},
			{ID: "2", Name: "cash", Device: "A", Online: true, Health: provider.CameraHealth{Checked: true, Recorded24h: 0, Oldest: now.AddDate(0, 0, -10)}},
			{ID: "3", Name: "store", Device: "A", Online: false},
			{ID: "4", Name: "x", Device: "B", Online: false}, // device-level only
		}}
	Evaluate(r, nil, now)
	c := codes(r)
	want := map[string]Severity{
		"disk.fault/A": Critical, "clock.drift/A": High, "firmware.old/A": Warn, "security.adminAccount/A": Warn,
		"security.http/A": Info, "device.unreachable/B": Critical,
		"camera.noRecording24h/cashA": Critical, "retention.short/cashA": High, "camera.offline/storeA": High,
	}
	for k, s := range want {
		if c[k] != s {
			t.Errorf("%s: want %s got %q", k, s, c[k])
		}
	}
	if _, ok := c["camera.offline/xB"]; ok {
		t.Error("camera of an unreachable device reported twice")
	}
	if _, ok := c["retention.short/gateA"]; ok {
		t.Error("45 days flagged short against 30")
	}
	if r.Summary["recNone"] != 1 || r.Summary["offline"] != 2 || r.Summary["recPartial"] != 1 || len(r.PerDevice) != 2 || r.PerDevice[0].NoRec != 1 {
		t.Fatalf("rollup: %v %+v", r.Summary, r.PerDevice)
	}
	if r.Findings[0].Severity != Critical || r.Summary["critical"] != 3 || r.Summary["retentionMinDays"] != 10 {
		t.Fatalf("order/summary wrong: %+v %v", r.Findings[0], r.Summary)
	}
}

func TestStoreRoundTrip(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := NewStore(db)
	r := &Report{GeneratedAt: time.Now().UTC(), Policy: DefaultPolicy(), Summary: map[string]int{"critical": 2}}
	id, err := s.Save(r)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(0)
	if err != nil || got.Summary["critical"] != 2 {
		t.Fatal(got, err)
	}
	if l, _ := s.List(10); len(l) != 1 || l[0].ID != id {
		t.Fatal(l)
	}
	s.SetSetting("health.requiredDays", "90")
	if s.Policy().RequiredDays != 90 {
		t.Fatal("setting not applied")
	}
	_ = catalog.DupGroup{}
}

func TestDiskIdleIsHealthy(t *testing.T) {
	for _, s := range []string{"ok", "idle", "IDLE", "sleep", "standby", ""} {
		if !diskHealthy(s) {
			t.Fatal(s)
		}
	}
	for _, s := range []string{"error", "unformatted", "smartFailed", "offline", "notexist"} {
		if diskHealthy(s) {
			t.Fatal(s)
		}
	}
}

func TestPCClockSkew(t *testing.T) {
	mk := func(ds ...time.Duration) []DeviceRow {
		var r []DeviceRow
		for _, d := range ds {
			r = append(r, DeviceRow{Health: provider.DeviceHealth{Reachable: true, ClockKnown: true, ClockDrift: d}})
		}
		return r
	}
	m := time.Minute
	// field values 2026-12-08: all devices 2.5-5.5 min behind this PC
	if _, ok := pcClockSkew(mk(-155*time.Second, -318*time.Second, -325*time.Second, -232*time.Second, -302*time.Second, -209*time.Second), m); !ok {
		t.Fatal("same-direction drift on all devices must point at the PC")
	}
	if _, ok := pcClockSkew(mk(-5*m, 4*m, 0, 10*time.Second), m); ok {
		t.Fatal("mixed drift is per-device")
	}
	if _, ok := pcClockSkew(mk(-5*m, -5*m), m); ok {
		t.Fatal("too few devices")
	}
}

func TestMotionOnlyNoRecordingIsWarn(t *testing.T) {
	now := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	r := &Report{Policy: DefaultPolicy(), Devices: []DeviceRow{{Name: "n", Health: provider.DeviceHealth{Reachable: true}}}}
	old := provider.CameraHealth{Checked: true, Oldest: now.AddDate(0, 0, -40), Recorded24h: 0}
	r.Cameras = []CameraRow{
		{Name: "motion", Device: "n", Online: true, Health: old, RecMode: provider.ModeEvent},
		{Name: "cont", Device: "n", Online: true, Health: old, RecMode: provider.ModeContinuous},
		{Name: "off", Device: "n", Online: true, Health: old, RecMode: provider.ModeOff},
		{Name: "partial-motion", Device: "n", Online: true, Health: provider.CameraHealth{Checked: true, Oldest: now.AddDate(0, 0, -40), Recorded24h: 3 * time.Hour}, RecMode: provider.ModeEvent},
	}
	Evaluate(r, nil, now)
	got := map[string]string{}
	for _, f := range r.Findings {
		if f.Camera != "" {
			got[f.Camera] = f.Code + "/" + string(f.Severity)
		}
	}
	if got["motion"] != "camera.noMotion24h/warn" || got["cont"] != "camera.noRecording24h/critical" || got["off"] != "camera.recDisabled/critical" {
		t.Fatalf("%v", got)
	}
	if _, bad := got["partial-motion"]; bad || r.Summary["recPartial"] != 0 {
		t.Fatalf("3h of motion is not 'partial': %v %v", got, r.Summary)
	}
}

func TestCameraPasswordRiskAggregated(t *testing.T) {
	r := &Report{Policy: DefaultPolicy(), Devices: []DeviceRow{{Name: "n", Health: provider.DeviceHealth{Reachable: true}}}}
	ok := provider.CameraHealth{Checked: true, Recorded24h: 24 * time.Hour}
	for i := 0; i < 3; i++ {
		r.Cameras = append(r.Cameras, CameraRow{Name: "c", Device: "n", Online: true, Health: ok, PasswordRisk: i < 2})
	}
	Evaluate(r, nil, time.Now())
	n := 0
	for _, f := range r.Findings {
		if f.Code == "security.cameraPassword" {
			n++
			if f.Detail != "2" || f.Severity != High {
				t.Fatal(f)
			}
		}
	}
	if n != 1 {
		t.Fatal("want one finding per device", r.Findings)
	}
}
