package playback

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ammarnabileg/nvr/internal/diag"
	"github.com/ammarnabileg/nvr/internal/live"
	"github.com/ammarnabileg/nvr/internal/media"
	"github.com/ammarnabileg/nvr/internal/provider"
	"github.com/ammarnabileg/nvr/internal/provider/fake"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

var day = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func at(h, m int) time.Time {
	return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute)
}

func setup(t *testing.T, fps map[string]*fake.Provider, cams []string) (*Coordinator, []*media.Fake, *clock, *diag.Registry) {
	ck := &clock{t: time.Unix(1_000_000, 0)}
	d := diag.New()
	res := func(cam string) (live.Target, error) {
		dev := strings.SplitN(cam, "/", 2)[0]
		return live.Target{DeviceID: dev, Provider: fps[dev], Channel: provider.Channel{Key: cam}}, nil
	}
	c := New(res, d, Options{Now: ck.Now, SeekDebounce: 30 * time.Millisecond})
	var specs []LaneSpec
	var ps []*media.Fake
	for _, cam := range cams {
		p := media.NewFake()
		ps = append(ps, p)
		specs = append(specs, LaneSpec{CameraID: cam, Player: p})
	}
	if err := c.Load(specs, day, day.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	return c, ps, ck, d
}

func waitState(t *testing.T, c *Coordinator, i int, s LaneState) {
	t.Helper()
	for k := 0; k < 200; k++ {
		if c.Lanes()[i].State == s {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("lane %d: want %v got %v (%v)", i, s, c.Lanes()[i].State, c.Lanes()[i].Err)
}

func TestGapThenResumeAtCorrectTime(t *testing.T) {
	a, b := fake.New(), fake.New()
	a.Segments["nvr1/a"] = []provider.Segment{{Start: at(10, 0), End: at(11, 0)}}
	b.Segments["nvr2/b"] = []provider.Segment{{Start: at(10, 17), End: at(11, 0)}}
	c, ps, ck, d := setup(t, map[string]*fake.Provider{"nvr1": a, "nvr2": b}, []string{"nvr1/a", "nvr2/b"})
	c.SeekNow(at(10, 15))
	c.Play()
	waitState(t, c, 0, Playing)
	if v := c.Lanes()[1]; v.State != Gap || !v.NextStart.Equal(at(10, 17)) {
		t.Fatalf("lane b: %+v", v)
	}
	ck.Add(2 * time.Minute)
	c.Tick()
	waitState(t, c, 1, Playing)
	cur, _ := ps[1].Snapshot()
	if cur == nil || !cur.StartUTC.Equal(at(10, 17)) {
		t.Fatalf("b resumed at %v", cur)
	}
	c.Close()
	if _, pb := d.Total(); pb != 0 || a.Open()+b.Open() != 0 {
		t.Fatal("sessions leaked on close")
	}
}

func TestRapidScrubExecutesLatestOnly(t *testing.T) {
	a := fake.New()
	a.Segments["nvr1/a"] = []provider.Segment{{Start: at(0, 0), End: at(23, 0)}}
	a.Delay = func(provider.Channel) time.Duration { return 20 * time.Millisecond }
	c, ps, _, _ := setup(t, map[string]*fake.Provider{"nvr1": a}, []string{"nvr1/a"})
	for m := 0; m < 30; m++ {
		c.Seek(at(9, m))
		time.Sleep(2 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	cur, n := ps[0].Snapshot()
	if cur == nil || !cur.StartUTC.Equal(at(9, 29)) {
		t.Fatalf("final position %v", cur)
	}
	if n > 2 {
		t.Fatalf("debounce failed: %d loads", n)
	}
	c.Close()
}

func TestOfflineDeviceDoesNotBlockOthers(t *testing.T) {
	a, b := fake.New(), fake.New()
	a.Segments["nvr1/a"] = []provider.Segment{{Start: at(10, 0), End: at(11, 0)}}
	b.SetFail("nvr2/b", provider.Errorf(provider.KindOffline, nil, "timeout"))
	c, _, _, _ := setup(t, map[string]*fake.Provider{"nvr1": a, "nvr2": b}, []string{"nvr1/a", "nvr2/b"})
	c.SeekNow(at(10, 30))
	waitState(t, c, 0, Playing)
	if c.Lanes()[1].State != Offline {
		t.Fatal(c.Lanes()[1])
	}
	c.Close()
}

func TestNoRecordingVsPermission(t *testing.T) {
	a, b := fake.New(), fake.New()
	b.SetFail("nvr2/b", provider.Errorf(provider.KindPermission, nil, "lowPrivilege"))
	c, _, _, _ := setup(t, map[string]*fake.Provider{"nvr1": a, "nvr2": b}, []string{"nvr1/a", "nvr2/b"})
	c.SeekNow(at(10, 0))
	if l := c.Lanes(); l[0].State != NoRecording || l[1].State != NoPermission {
		t.Fatalf("%v / %v", l[0].State, l[1].State)
	}
	c.Close()
}

func TestRunningPastSegmentEndParksLane(t *testing.T) {
	a := fake.New()
	a.Segments["nvr1/a"] = []provider.Segment{{Start: at(10, 0), End: at(10, 1)}, {Start: at(10, 5), End: at(10, 6)}}
	c, _, ck, _ := setup(t, map[string]*fake.Provider{"nvr1": a}, []string{"nvr1/a"})
	c.SeekNow(at(10, 0))
	c.Play()
	waitState(t, c, 0, Playing)
	ck.Add(90 * time.Second)
	c.Tick()
	if v := c.Lanes()[0]; v.State != Gap || !v.NextStart.Equal(at(10, 5)) {
		t.Fatalf("%+v", v)
	}
	c.Close()
}

func TestDriftReseekRespectsGraceAndCooldown(t *testing.T) {
	a := fake.New()
	a.Segments["nvr1/a"] = []provider.Segment{{Start: at(9, 0), End: at(12, 0)}}
	c, ps, ck, _ := setup(t, map[string]*fake.Provider{"nvr1": a}, []string{"nvr1/a"})
	c.SeekNow(at(10, 0))
	c.Play()
	waitState(t, c, 0, Playing)
	_, loads := ps[0].Snapshot()
	// engine reports a wildly wrong position (e.g. still buffering at 0)
	ck.Add(5 * time.Second) // inside grace: must not reseek
	c.Tick()
	time.Sleep(50 * time.Millisecond)
	if _, n := ps[0].Snapshot(); n != loads {
		t.Fatalf("reseeked inside grace period: %d -> %d", loads, n)
	}
	ck.Add(10 * time.Second) // past grace, drift ~15s: one reseek
	c.Tick()
	waitState(t, c, 0, Playing)
	time.Sleep(50 * time.Millisecond)
	_, n1 := ps[0].Snapshot()
	if n1 != loads+1 {
		t.Fatalf("want exactly one reseek, loads %d -> %d", loads, n1)
	}
	ck.Add(12 * time.Second) // past grace of the new load, still inside cooldown
	c.Tick()
	time.Sleep(50 * time.Millisecond)
	if _, n2 := ps[0].Snapshot(); n2 != n1 {
		t.Fatalf("reseek loop: %d -> %d", n1, n2)
	}
	c.Close()
}
