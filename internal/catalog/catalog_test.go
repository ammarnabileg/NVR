package catalog

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/ammarnabileg/nvr/internal/credentials"
	"github.com/ammarnabileg/nvr/internal/provider"
	"github.com/ammarnabileg/nvr/internal/store"
)

func newSvc(t *testing.T) *Service {
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return New(db, credentials.NewMemory())
}

func chans(keys ...string) []provider.Channel {
	var out []provider.Channel
	for _, k := range keys {
		out = append(out, provider.Channel{Key: k, Name: "dev-" + k, Online: true, Refs: map[string]string{"x": k}})
	}
	return out
}

func TestResyncPreservesNamesAndNoDuplicates(t *testing.T) {
	s := newSvc(t)
	d := &Device{Name: "NVR-1", Host: "10.0.0.1", Username: "u"}
	if err := s.SaveDevice(d, "pw"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.MergeChannels(d.ID, chans("ip:1", "ip:2", "ip:3"), true); err != nil {
		t.Fatal(err)
	}
	cams, _ := s.Search("", 0)
	id1 := cams[0].ID
	s.SetDisplayName(id1, "مدخل رئيسي")
	s.SaveGroup("مداخل الجمعية", []string{id1})

	// duplicate key in the same response + resync
	if _, err := s.MergeChannels(d.ID, chans("ip:1", "ip:1", "ip:2", "ip:3"), true); err != nil {
		t.Fatal(err)
	}
	cams, _ = s.Search("", 0)
	if len(cams) != 3 {
		t.Fatalf("duplicates created: %d", len(cams))
	}
	c, _ := s.Camera(id1)
	if c.ID != id1 || c.DisplayName != "مدخل رئيسي" {
		t.Fatalf("display name lost: %+v", c)
	}
	if g, _ := s.Search("الجمعية", 0); len(g) != 1 || g[0].ID != id1 {
		t.Fatalf("group search: %v", g)
	}

	// partial inventory: nothing marked unavailable
	res, _ := s.MergeChannels(d.ID, chans("ip:1"), false)
	if res.MarkedUnavailable != 0 {
		t.Fatal("partial sync must not mark missing channels")
	}
	// complete inventory without ip:3: marked, not deleted
	res, _ = s.MergeChannels(d.ID, chans("ip:1", "ip:2"), true)
	cams, _ = s.Search("", 0)
	if res.MarkedUnavailable != 1 || len(cams) != 3 {
		t.Fatalf("res=%+v cams=%d", res, len(cams))
	}
	for _, c := range cams {
		if c.ChannelKey == "ip:3" && c.Available {
			t.Fatal("ip:3 should be unavailable")
		}
	}
	// it comes back with the same id
	s.MergeChannels(d.ID, chans("ip:1", "ip:2", "ip:3"), true)
	cams, _ = s.Search("", 0)
	for _, c := range cams {
		if !c.Available {
			t.Fatal("ip:3 should be back")
		}
	}
}

func TestPasswordNotInSQLite(t *testing.T) {
	s := newSvc(t)
	d := &Device{Name: "N", Host: "h", Username: "u"}
	s.SaveDevice(d, "TopSecret!")
	var n int
	s.db.QueryRow(`SELECT count(*) FROM devices WHERE secret_ref LIKE '%TopSecret%' OR username LIKE '%TopSecret%'`).Scan(&n)
	if n != 0 {
		t.Fatal("password leaked")
	}
	cfg, _ := s.Config(*d)
	if cfg.Password != "TopSecret!" {
		t.Fatal("credential not resolved")
	}
}

// Synthetic scale test (no video): 16 NVRs x 94 channels = 1504 cameras.
func TestSyntheticCatalog1500(t *testing.T) {
	s := newSvc(t)
	for n := 0; n < 16; n++ {
		d := &Device{Name: fmt.Sprintf("NVR-%02d", n+1), Host: fmt.Sprintf("10.0.%d.1", n), Username: "u"}
		s.SaveDevice(d, "pw")
		var keys []string
		for c := 1; c <= 94; c++ {
			keys = append(keys, fmt.Sprintf("ip:%d", c))
		}
		if _, err := s.MergeChannels(d.ID, chans(keys...), true); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now()
	all, _ := s.Search("", 0)
	if len(all) != 1504 {
		t.Fatal(len(all))
	}
	hits, _ := s.Search("NVR-07", 0)
	if len(hits) != 94 {
		t.Fatal(len(hits))
	}
	t.Logf("SYNTHETIC: list+search over %d cameras took %s", len(all), time.Since(start))
	l := &Layout{Name: "8x8", Grid: 64, Cells: map[int]string{}}
	for i := 0; i < 64; i++ {
		l.Cells[i] = all[i].ID
	}
	if err := s.SaveLayout(l); err != nil {
		t.Fatal(err)
	}
	ls, _ := s.Layouts()
	if len(ls) != 1 || len(ls[0].Cells) != 64 {
		t.Fatal("layout not persisted")
	}
}

func TestTLSPinSurvivesSaveAndCanBeCleared(t *testing.T) {
	s := newSvc(t)
	d := &Device{Name: "N", Host: "h", Username: "u", HTTPS: true}
	s.SaveDevice(d, "pw")
	if err := s.SetTLSPin(d.ID, "abc"); err != nil {
		t.Fatal(err)
	}
	d.Name = "renamed"
	s.SaveDevice(d, "") // ordinary edits must not drop the pin
	got, _ := s.Device(d.ID)
	if got.TLSPin != "abc" {
		t.Fatalf("pin lost: %q", got.TLSPin)
	}
	cfg, _ := s.Config(got)
	if cfg.TLSPin != "abc" {
		t.Fatal("pin not passed to connector")
	}
	s.SetTLSPin(d.ID, "")
	if got, _ = s.Device(d.ID); got.TLSPin != "" {
		t.Fatal("pin not cleared")
	}
}

func TestDuplicatesAcrossNVRs(t *testing.T) {
	s := newSvc(t)
	a := &Device{Name: "NVR-A", Host: "10.0.0.1", Username: "u"}
	b := &Device{Name: "NVR-B", Host: "10.0.0.2", Username: "u"}
	s.SaveDevice(a, "pw")
	s.SaveDevice(b, "pw")
	ch := func(k, mac, ip string) provider.Channel {
		return provider.Channel{Key: k, Online: true, Refs: map[string]string{"cam.mac": mac, "cam.ip": ip, "cam.port": "8000"}}
	}
	s.MergeChannels(a.ID, []provider.Channel{ch("ip:1", "aa:bb:cc:00:00:01", "192.168.1.10"), ch("ip:2", "aa:bb:cc:00:00:02", "192.168.1.11")}, true)
	s.MergeChannels(b.ID, []provider.Channel{ch("ip:1", "aa:bb:cc:00:00:01", "192.168.1.10"), ch("ip:2", "", "192.168.1.11")}, true)
	gs, err := s.Duplicates()
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, g := range gs {
		kinds[g.Kind]++
		if len(g.Cameras) != 2 {
			t.Fatalf("group %+v", g)
		}
	}
	// same MAC on both NVRs (definite); .11 shares only the IP (possible);
	// the .10 IP group is not repeated because MAC already proves it.
	if kinds["mac"] != 1 || kinds["ip"] != 1 || len(gs) != 2 {
		t.Fatalf("%+v", gs)
	}
}

func TestScheduleBackup(t *testing.T) {
	s := newSvc(t)
	s.SaveScheduleBackup("cam1", "admin", "<old/>")
	s.SaveScheduleBackup("cam1", "admin", "<older-than-new/>")
	raw, ts, err := s.ScheduleBackup("cam1")
	if err != nil || raw != "<older-than-new/>" || ts == "" {
		t.Fatal(raw, ts, err)
	}
	if _, _, err := s.ScheduleBackup("nope"); err == nil {
		t.Fatal("expected no rows")
	}
}
