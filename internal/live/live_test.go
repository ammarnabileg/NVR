package live

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ammarnabileg/nvr/internal/diag"
	"github.com/ammarnabileg/nvr/internal/media"
	"github.com/ammarnabileg/nvr/internal/provider"
	"github.com/ammarnabileg/nvr/internal/provider/fake"
)

func setup(t *testing.T, fp *fake.Provider, tiles int) (*Manager, []*media.Fake, *diag.Registry) {
	d := diag.New()
	res := func(cam string) (Target, error) {
		dev := strings.SplitN(cam, "/", 2)[0]
		return Target{DeviceID: dev, Provider: fp, Channel: provider.Channel{Key: cam}}, nil
	}
	m := New(res, d, Options{PerDeviceConcurrency: 2, MaxBackoff: 50 * time.Millisecond})
	var ps []*media.Fake
	for i := 0; i < tiles; i++ {
		p := media.NewFake()
		ps = append(ps, p)
		m.Bind(i, p)
	}
	return m, ps, d
}

func eventually(t *testing.T, f func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if f() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met")
}

func TestStaleOpenNeverShownInReassignedTile(t *testing.T) {
	fp := fake.New()
	fp.Delay = func(ch provider.Channel) time.Duration {
		if ch.Key == "nvr1/slow" {
			return 150 * time.Millisecond
		}
		return 0
	}
	m, ps, _ := setup(t, fp, 1)
	m.Assign(0, "nvr1/slow", provider.SubStream)
	time.Sleep(10 * time.Millisecond)
	m.Assign(0, "nvr1/fast", provider.SubStream)
	time.Sleep(250 * time.Millisecond)
	cur, n := ps[0].Snapshot()
	if cur == nil || !strings.Contains(cur.URL, "fast") || n != 1 {
		t.Fatalf("tile shows %v after %d loads", cur, n)
	}
	if fp.Open() != 1 {
		t.Fatalf("stale session not closed: open=%d", fp.Open())
	}
	m.Close()
	if fp.Open() != 0 {
		t.Fatalf("sessions leaked: %d", fp.Open())
	}
}

func TestBoundedConcurrencyAndRelease64(t *testing.T) {
	fp := fake.New()
	fp.Delay = func(provider.Channel) time.Duration { return 10 * time.Millisecond }
	m, _, d := setup(t, fp, 64)
	assign := map[int]string{}
	for i := 0; i < 64; i++ {
		assign[i] = "nvr1/c" + string(rune('A'+i%26)) + string(rune('a'+i/26))
	}
	m.Apply(assign, 64, provider.SubStream)
	eventually(t, func() bool { l, _ := d.Total(); return l == 64 })
	if fp.MaxConcurrent.Load() > 2 {
		t.Fatalf("per-device concurrency exceeded: %d", fp.MaxConcurrent.Load())
	}
	// switching to a group that shares the first 16 cameras keeps them
	opensBefore := fp.Opens.Load()
	keep := map[int]string{}
	for i := 0; i < 16; i++ {
		keep[i] = assign[i]
	}
	m.Apply(keep, 16, provider.SubStream)
	eventually(t, func() bool { return fp.Open() == 16 })
	if fp.Opens.Load() != opensBefore {
		t.Fatal("shared sessions were reopened")
	}
	m.Close()
	if l, _ := d.Total(); l != 0 || fp.Open() != 0 {
		t.Fatalf("leak: diag=%d provider=%d", l, fp.Open())
	}
}

func TestRetryStopsWhenTileCleared(t *testing.T) {
	fp := fake.New()
	fp.SetFail("nvr1/x", provider.Errorf(provider.KindOffline, nil, "down"))
	var mu sync.Mutex
	var states []State
	d := diag.New()
	m := New(func(cam string) (Target, error) {
		return Target{DeviceID: "nvr1", Provider: fp, Channel: provider.Channel{Key: cam}}, nil
	}, d, Options{MaxBackoff: 20 * time.Millisecond, OnStatus: func(s TileStatus) { mu.Lock(); states = append(states, s.State); mu.Unlock() }})
	m.Bind(0, media.NewFake())
	m.Assign(0, "nvr1/x", provider.SubStream)
	time.Sleep(100 * time.Millisecond)
	m.Clear(0)
	mu.Lock()
	n := len(states)
	mu.Unlock()
	time.Sleep(100 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(states) != n {
		t.Fatal("retries continued after clear")
	}
	m.Close()
}

func TestZoomSwitchesToMainAndBack(t *testing.T) {
	fp := fake.New()
	m, ps, _ := setup(t, fp, 1)
	m.Assign(0, "nvr1/a", provider.SubStream)
	eventually(t, func() bool { c, _ := ps[0].Snapshot(); return c != nil && strings.HasSuffix(c.URL, "/0") })
	m.SetQuality(0, provider.MainStream)
	eventually(t, func() bool { c, _ := ps[0].Snapshot(); return c != nil && strings.HasSuffix(c.URL, "/1") })
	m.SetQuality(0, provider.SubStream)
	eventually(t, func() bool { c, _ := ps[0].Snapshot(); return c != nil && strings.HasSuffix(c.URL, "/0") })
	m.Close()
	if fp.Open() != 0 {
		t.Fatal("leak")
	}
}
