package hikvision

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ammarnabileg/nvr/internal/provider"
)

func mgmtNVR(t *testing.T, search string) (provider.DeviceConfig, *[]string, *sync.Mutex) {
	var mu sync.Mutex
	var puts []string
	mux := http.NewServeMux()
	mux.HandleFunc("/ISAPI/ContentMgmt/InputProxy/channels/7", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "PUT" {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			puts = append(puts, string(b))
			mu.Unlock()
			return
		}
		io.WriteString(w, `<InputProxyChannel><id>7</id><name>Camera 01</name><sourceInputPortDescriptor><ipAddress>10.0.0.7</ipAddress><password>keep</password></sourceInputPortDescriptor><x>y</x></InputProxyChannel>`)
	})
	mux.HandleFunc("/ISAPI/ContentMgmt/record/control/manual/start/tracks/701", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		puts = append(puts, r.Method+" start")
		mu.Unlock()
	})
	mux.HandleFunc("/ISAPI/ContentMgmt/search", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, search) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	p, _ := strconv.Atoi(port)
	return provider.DeviceConfig{ID: "m", Host: host, HTTPPort: p, Clock: provider.ClockConfig{WireIsUTC: true}}, &puts, &mu
}

func TestRenamePreservesOtherFields(t *testing.T) {
	cfg, puts, mu := mgmtNVR(t, "")
	ch := provider.Channel{Key: "ip:7", Refs: map[string]string{RefInputProxy: "7"}}
	if err := New().RenameChannel(context.Background(), cfg, ch, "Gate <A> & B"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := `<InputProxyChannel><id>7</id><name>Gate &lt;A&gt; &amp; B</name><sourceInputPortDescriptor><ipAddress>10.0.0.7</ipAddress><password>keep</password></sourceInputPortDescriptor><x>y</x></InputProxyChannel>`
	if len(*puts) != 1 || (*puts)[0] != want {
		t.Fatalf("PUT body:\n%v", *puts)
	}
}

func TestRecordingStatusFromSearch(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	f := func(t time.Time) string { return t.Format("2006-01-02T15:04:05") + "Z" }
	mk := func(s, e time.Time) string {
		return `<CMSearchResult><responseStatusStrg>OK</responseStatusStrg><matchList><searchMatchItem><timeSpan><startTime>` +
			f(s) + `</startTime><endTime>` + f(e) + `</endTime></timeSpan></searchMatchItem></matchList></CMSearchResult>`
	}
	ch := provider.Channel{Key: "ip:7", Refs: map[string]string{RefTrack: "701"}}

	cfg, _, _ := mgmtNVR(t, mk(now.Add(-20*time.Minute), now.Add(-time.Minute)))
	if st := New().RecordingStatus(context.Background(), cfg, ch, now); st.State != provider.RecActive {
		t.Fatalf("want recording, got %+v", st)
	}
	cfg, _, _ = mgmtNVR(t, mk(now.Add(-20*time.Minute), now.Add(-10*time.Minute)))
	if st := New().RecordingStatus(context.Background(), cfg, ch, now); st.State != provider.RecIdle || !st.LastEnd.Equal(now.Add(-10*time.Minute)) {
		t.Fatalf("want idle, got %+v", st)
	}
	cfg, _, _ = mgmtNVR(t, `<CMSearchResult><responseStatusStrg>NO MATCHES</responseStatusStrg></CMSearchResult>`)
	if st := New().RecordingStatus(context.Background(), cfg, ch, now); st.State != provider.RecNone {
		t.Fatalf("want none, got %+v", st)
	}
}

func TestManualRecordPath(t *testing.T) {
	cfg, puts, mu := mgmtNVR(t, "")
	ch := provider.Channel{Key: "ip:7", Refs: map[string]string{RefTrack: "701"}}
	if err := New().ManualRecord(context.Background(), cfg, ch, true); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(*puts) != 1 || (*puts)[0] != "PUT start" {
		t.Fatal(*puts)
	}
}

func TestChannelsCarryCameraIP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ISAPI/ContentMgmt/InputProxy/channels" {
			io.WriteString(w, `<InputProxyChannelList><InputProxyChannel><id>1</id><name>Gate</name><sourceInputPortDescriptor><proxyProtocol>HIKVISION</proxyProtocol><ipAddress>192.168.1.64</ipAddress><managePortNo>8000</managePortNo><password>secret</password></sourceInputPortDescriptor></InputProxyChannel></InputProxyChannelList>`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	p, _ := strconv.Atoi(port)
	chs, _, err := New().Channels(context.Background(), provider.DeviceConfig{Host: host, HTTPPort: p})
	if err != nil || len(chs) != 1 {
		t.Fatal(chs, err)
	}
	r := chs[0].Refs
	if r[RefCamIP] != "192.168.1.64" || r[RefCamPort] != "8000" || r[RefCamProtocol] != "HIKVISION" {
		t.Fatal(r)
	}
	for _, v := range r {
		if v == "secret" {
			t.Fatal("camera password leaked into refs")
		}
	}
}
