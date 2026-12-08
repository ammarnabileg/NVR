package hikvision

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/ammarnabileg/nvr/internal/provider"
)

const trackXML = `<Track><id>101</id><Channel>101</Channel><Enable>true</Enable><TrackSchedule>` +
	`<ScheduleBlock><ScheduleBlockGUID>1</ScheduleBlockGUID><ScheduleBlockType>www.std-cgi.com/racm/schedule/ver10</ScheduleBlockType>` +
	`<ScheduleAction><id>1</id><ScheduleActionStartTime><DayOfWeek>Monday</DayOfWeek><TimeOfDay>00:00:00</TimeOfDay></ScheduleActionStartTime>` +
	`<ScheduleActionEndTime><DayOfWeek>Monday</DayOfWeek><TimeOfDay>24:00:00</TimeOfDay></ScheduleActionEndTime><ScheduleDSTEnable>false</ScheduleDSTEnable>` +
	`<Actions><Record>true</Record><ActionRecordingMode>MOTION</ActionRecordingMode></Actions></ScheduleAction>` +
	`<ScheduleAction><id>2</id><Actions><Record>true</Record><ActionRecordingMode>MOTION</ActionRecordingMode></Actions></ScheduleAction>` +
	`</ScheduleBlock></TrackSchedule><CustomExtensionList><CustomExtension><enableSchedule>false</enableSchedule><SaveAudio>false</SaveAudio></CustomExtension></CustomExtensionList></Track>`

func schedNVR(t *testing.T, initial string, ignorePut bool) (provider.DeviceConfig, *string) {
	var mu sync.Mutex
	cur := initial
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ISAPI/ContentMgmt/record/tracks/101" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if r.Method == "PUT" {
			b, _ := io.ReadAll(r.Body)
			if !ignorePut {
				cur = string(b)
			}
			return
		}
		io.WriteString(w, cur)
	}))
	t.Cleanup(srv.Close)
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	p, _ := strconv.Atoi(port)
	return provider.DeviceConfig{Host: host, HTTPPort: p}, &cur
}

var chT = provider.Channel{Key: "ip:1", Refs: map[string]string{RefTrack: "101"}}

func TestScheduleReadSetRestore(t *testing.T) {
	cfg, cur := schedNVR(t, trackXML, false)
	p := New()
	s, err := p.RecordingSchedule(context.Background(), cfg, chT)
	if err != nil || s.Mode != provider.ModeOff || s.Blocks != 1 || s.Modes[0] != "MOTION" {
		t.Fatalf("%+v %v", s, err)
	}
	orig, err := p.SetRecordingMode(context.Background(), cfg, chT, "CMR")
	if err != nil {
		t.Fatal(err)
	}
	if orig != trackXML {
		t.Fatal("backup is not the original")
	}
	want := strings.ReplaceAll(strings.ReplaceAll(trackXML, "MOTION", "CMR"), "<enableSchedule>false", "<enableSchedule>true")
	if *cur != want {
		t.Fatalf("only the mode and enable flag may change:\n%s", *cur)
	}
	if s, _ = p.RecordingSchedule(context.Background(), cfg, chT); s.Mode != provider.ModeContinuous {
		t.Fatal(s.Mode)
	}
	if err := p.RestoreSchedule(context.Background(), cfg, chT, orig); err != nil || *cur != trackXML {
		t.Fatal("restore failed")
	}
}

func TestSetModeDetectsIgnoredWrite(t *testing.T) {
	cfg, _ := schedNVR(t, trackXML, true)
	if _, err := New().SetRecordingMode(context.Background(), cfg, chT, "CMR"); err == nil || !strings.Contains(err.Error(), "did not apply") {
		t.Fatalf("silent failure not detected: %v", err)
	}
}

func TestSetModeRefusesWithoutSchedule(t *testing.T) {
	cfg, _ := schedNVR(t, `<Track><id>101</id><TrackSchedule></TrackSchedule></Track>`, false)
	if _, err := New().SetRecordingMode(context.Background(), cfg, chT, "CMR"); err == nil {
		t.Fatal("should refuse when no schedule exists")
	}
}

func TestClassifyMixed(t *testing.T) {
	x := strings.Replace(trackXML, "MOTION", "CMR", 1)
	x = strings.Replace(x, "<enableSchedule>false", "<enableSchedule>true", 1)
	if m := parseSchedule([]byte(x)).Mode; m != provider.ModeMixed {
		t.Fatal(m)
	}
}

// Real answer of a field device (DS-9664NI-I16, firmware V4.61.025, ch 9).
func TestScheduleFieldFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/track_DS-9664NI-I16_V4.61.025.xml")
	if err != nil {
		t.Fatal(err)
	}
	s := parseSchedule(raw)
	if s.Mode != provider.ModeContinuous || s.Blocks != 1 || len(s.Modes) != 1 || s.Enabled == nil || !*s.Enabled {
		t.Fatalf("%+v", s)
	}
	cfg, cur := schedNVR(t, string(raw), false)
	ch := provider.Channel{Key: "ip:9", Refs: map[string]string{RefTrack: "101"}}
	orig, err := New().SetRecordingMode(context.Background(), cfg, ch, "MOTION")
	if err != nil || orig != string(raw) {
		t.Fatal(err)
	}
	// exactly seven mode values change; everything else (holiday block,
	// pre/post record, DefaultRecordingMode, namespace) is byte-identical
	if strings.Count(*cur, "<ActionRecordingMode>MOTION<") != 7 || strings.Replace(*cur, "<ActionRecordingMode>MOTION<", "<ActionRecordingMode>CMR<", -1) != string(raw) {
		t.Fatal("unexpected changes in written schedule")
	}
}
