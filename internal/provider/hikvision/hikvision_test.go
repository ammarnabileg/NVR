package hikvision

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ammarnabileg/nvr/internal/provider"
)

func TestClockLocalWithZ(t *testing.T) {
	clk := wireClock{offset: 3 * time.Hour}
	utc := time.Date(2026, 1, 1, 22, 30, 0, 0, time.UTC) // 01:30 next day local
	if got := clk.isapi(utc); got != "2026-01-02T01:30:00Z" {
		t.Fatal(got)
	}
	if got := clk.rtsp(utc); got != "20260102T013000Z" {
		t.Fatal(got)
	}
	back, err := clk.parse("2026-01-02T01:30:00Z")
	if err != nil || !back.Equal(utc) {
		t.Fatal(back, err)
	}
	// explicit offsets are trusted regardless of config
	back, _ = clk.parse("2026-01-02T01:30:00+03:00")
	if !back.Equal(utc) {
		t.Fatal(back)
	}
}

func TestParseDeviceOffset(t *testing.T) {
	if d, ok := parseDeviceOffset("2026-01-01T10:00:00+03:00", ""); !ok || d != 3*time.Hour {
		t.Fatal(d, ok)
	}
	if d, ok := parseDeviceOffset("2026-01-01T10:00:00", "CST-3:00:00"); !ok || d != 3*time.Hour {
		t.Fatal(d, ok)
	}
	if d, ok := parseDeviceOffset("", "EST+5:00:00"); !ok || d != -5*time.Hour {
		t.Fatal(d, ok)
	}
}

func fakeNVR(t *testing.T) (*httptest.Server, provider.DeviceConfig, *[]string) {
	var searches []string
	mux := http.NewServeMux()
	mux.HandleFunc("/ISAPI/System/time", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<Time><localTime>2026-01-01T10:00:00+03:00</localTime><timeZone>CST-3:00:00</timeZone></Time>`)
	})
	mux.HandleFunc("/ISAPI/ContentMgmt/InputProxy/channels", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<InputProxyChannelList xmlns="http://www.hikvision.com/ver20/XMLSchema">
<InputProxyChannel><id>1</id><name>Gate A</name></InputProxyChannel>
<InputProxyChannel><id>2</id><name>Gate B</name></InputProxyChannel></InputProxyChannelList>`)
	})
	mux.HandleFunc("/ISAPI/ContentMgmt/InputProxy/channels/status", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<InputProxyChannelStatusList><InputProxyChannelStatus><id>1</id><online>true</online><chanDetectResult>connect</chanDetectResult><SecurityStatus><PasswordStatus>risk</PasswordStatus></SecurityStatus></InputProxyChannelStatus>
<InputProxyChannelStatus><id>2</id><online>false</online></InputProxyChannelStatus></InputProxyChannelStatusList>`)
	})
	mux.HandleFunc("/ISAPI/ContentMgmt/StreamingProxy/channels", func(w http.ResponseWriter, r *http.Request) {
		// channel 1 has non-conventional ids to prove we use the device mapping
		io.WriteString(w, `<StreamingChannelList><StreamingChannel><id>3302</id><Video><dynVideoInputChannelID>1</dynVideoInputChannelID></Video></StreamingChannel>
<StreamingChannel><id>3301</id><Video><dynVideoInputChannelID>1</dynVideoInputChannelID></Video></StreamingChannel></StreamingChannelList>`)
	})
	mux.HandleFunc("/ISAPI/ContentMgmt/search", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		searches = append(searches, string(b))
		if strings.Contains(string(b), "<searchResultPostion>0<") {
			io.WriteString(w, `<CMSearchResult><responseStatusStrg>MORE</responseStatusStrg><matchList>
<searchMatchItem><timeSpan><startTime>2026-01-01T23:50:00Z</startTime><endTime>2026-01-02T00:05:00Z</endTime></timeSpan></searchMatchItem>
</matchList></CMSearchResult>`)
			return
		}
		io.WriteString(w, `<CMSearchResult><responseStatusStrg>OK</responseStatusStrg><matchList>
<searchMatchItem><timeSpan><startTime>2026-01-02T00:05:00Z</startTime><endTime>2026-01-02T00:30:00Z</endTime></timeSpan></searchMatchItem>
</matchList></CMSearchResult>`)
	})
	mux.HandleFunc("/ISAPI/System/deviceInfo", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `<ResponseStatus><statusCode>4</statusCode><subStatusCode>lowPrivilege</subStatusCode></ResponseStatus>`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	p, _ := strconv.Atoi(port)
	cfg := provider.DeviceConfig{ID: "d1", Host: host, HTTPPort: p, Username: "u", Password: "secret",
		Clock: provider.ClockConfig{AutoOffset: true}}
	return srv, cfg, &searches
}

func TestChannelsUseDeviceStreamMapping(t *testing.T) {
	_, cfg, _ := fakeNVR(t)
	chs, complete, err := New().Channels(context.Background(), cfg)
	if err != nil || !complete || len(chs) != 2 {
		t.Fatal(chs, complete, err)
	}
	if chs[0].Refs[RefMainStream] != "3301" || chs[0].Refs[RefSubStream] != "3302" || chs[0].Refs[RefStreamSource] != "device" {
		t.Fatalf("mapping: %v", chs[0].Refs)
	}
	if chs[0].Refs[provider.RefCamPasswordStatus] != "risk" || chs[1].Refs[provider.RefCamPasswordStatus] != "" {
		t.Fatalf("password status (format from DS-9664NI-I16 V4.61.000): %v / %v", chs[0].Refs, chs[1].Refs)
	}
	if chs[1].Refs[RefMainStream] != "201" || chs[1].Refs[RefStreamSource] != "derived" || chs[1].Online {
		t.Fatalf("fallback: %+v", chs[1])
	}
}

func TestSearchPaginatesAndConvertsMidnight(t *testing.T) {
	_, cfg, searches := fakeNVR(t)
	ch := provider.Channel{Key: "ip:1", Refs: map[string]string{RefTrack: "101"}}
	from := time.Date(2026, 1, 1, 20, 0, 0, 0, time.UTC)
	to := time.Date(2026, 1, 1, 22, 0, 0, 0, time.UTC)
	segs, err := New().SearchRecordings(context.Background(), cfg, ch, from, to)
	if err != nil {
		t.Fatal(err)
	}
	if len(*searches) != 2 {
		t.Fatalf("pages: %d", len(*searches))
	}
	if !strings.Contains((*searches)[0], "<startTime>2026-01-01T23:00:00Z</startTime>") {
		t.Fatalf("UTC->device local conversion: %s", (*searches)[0])
	}
	// 23:50..00:30 local (+3) == 20:50..21:30 UTC, merged across pages/midnight
	if len(segs) != 1 || !segs[0].Start.Equal(time.Date(2026, 1, 1, 20, 50, 0, 0, time.UTC)) ||
		!segs[0].End.Equal(time.Date(2026, 1, 1, 21, 30, 0, 0, time.UTC)) {
		t.Fatalf("segs: %v", segs)
	}
}

func TestPermissionClassified(t *testing.T) {
	_, cfg, _ := fakeNVR(t)
	_, _, err := New().TestConnection(context.Background(), cfg)
	if provider.KindOf(err) != provider.KindPermission {
		t.Fatal(err)
	}
}

func TestRTSPURLsRedacted(t *testing.T) {
	cfg := provider.DeviceConfig{Host: "10.0.0.5", Username: "op", Password: "p@ss", Clock: provider.ClockConfig{FixedOffset: 3 * time.Hour}}
	ch := provider.Channel{Key: "ip:1", Refs: map[string]string{RefMainStream: "101", RefSubStream: "102", RefTrack: "101"}}
	ls, _ := New().OpenLive(context.Background(), cfg, ch, provider.SubStream)
	if ls.Stream().Redacted != "rtsp://10.0.0.5:554/Streaming/Channels/102" || strings.Contains(ls.Stream().Redacted, "p@ss") {
		t.Fatal(ls.Stream().Redacted)
	}
	pb, _ := New().OpenPlayback(context.Background(), cfg, ch, time.Date(2026, 1, 1, 7, 15, 0, 0, time.UTC))
	if pb.Stream().Redacted != "rtsp://10.0.0.5:554/Streaming/tracks/101?starttime=20260101T101500Z" {
		t.Fatal(pb.Stream().Redacted)
	}
}

func TestPlaybackSubTrack(t *testing.T) {
	cfg := provider.DeviceConfig{Host: "10.0.0.5", RTSPPort: 554, Username: "u", Password: "p", Clock: provider.ClockConfig{FixedOffset: 3 * time.Hour}}
	ch := provider.Channel{Key: "ip:1", Refs: map[string]string{RefTrack: "101", RefMainStream: "101", RefSubStream: "102"}}
	at := time.Date(2026, 12, 9, 7, 0, 0, 0, time.UTC)
	pb, err := New().OpenPlayback(context.Background(), cfg, ch, at)
	if err != nil || !strings.Contains(pb.Stream().Redacted, "/tracks/101?") {
		t.Fatal(err, pb.Stream().Redacted)
	}
	ch.Refs[provider.RefPlaybackQuality] = "sub"
	pb, _ = New().OpenPlayback(context.Background(), cfg, ch, at)
	if !strings.Contains(pb.Stream().Redacted, "/tracks/102?") {
		t.Fatal(pb.Stream().Redacted)
	}
}
