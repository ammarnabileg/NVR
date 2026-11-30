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

// Schema below follows the ISAPI documentation; field verification pending.
func diagNVR(t *testing.T, status, storage, track string) provider.DeviceConfig {
	mux := http.NewServeMux()
	mux.HandleFunc("/ISAPI/ContentMgmt/InputProxy/channels/status", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, status) })
	mux.HandleFunc("/ISAPI/ContentMgmt/Storage", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, storage) })
	mux.HandleFunc("/ISAPI/ContentMgmt/record/tracks/101", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, track) })
	mux.HandleFunc("/ISAPI/ContentMgmt/search", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<CMSearchResult><responseStatusStrg>NO MATCHES</responseStatusStrg></CMSearchResult>`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	p, _ := strconv.Atoi(port)
	return provider.DeviceConfig{Host: host, HTTPPort: p, Clock: provider.ClockConfig{WireIsUTC: true}}
}

func byID(cs []provider.DiagCheck) map[string]provider.DiagCheck {
	m := map[string]provider.DiagCheck{}
	for _, c := range cs {
		m[c.ID] = c
	}
	return m
}

var ch1 = provider.Channel{Key: "ip:1", Refs: map[string]string{RefInputProxy: "1", RefTrack: "101"}}

func TestDiagnoseFindsDisabledScheduleAndBadDisk(t *testing.T) {
	cfg := diagNVR(t,
		`<InputProxyChannelStatusList><InputProxyChannelStatus><id>1</id><online>true</online></InputProxyChannelStatus></InputProxyChannelStatusList>`,
		`<storage><hddList><hdd><id>1</id><hddName>hdd1</hddName><status>error</status><capacity>4000</capacity><freeSpace>0</freeSpace></hdd></hddList></storage>`,
		`<Track><id>101</id><TrackSchedule><ScheduleBlock><ScheduleAction><ActionRecordingMode>CMR</ActionRecordingMode></ScheduleAction></ScheduleBlock></TrackSchedule><CustomExtensionList><CustomExtension><enableSchedule>false</enableSchedule></CustomExtension></CustomExtensionList><password>x</password></Track>`)
	m := byID(New().DiagnoseRecording(context.Background(), cfg, ch1))
	if m["camera.online"].Status != provider.DiagOK || m["storage"].Status != provider.DiagFail ||
		m["schedule"].Status != provider.DiagFail || m["recent"].Status != provider.DiagFail {
		t.Fatalf("%+v", m)
	}
	if strings.Contains(m["schedule"].Raw, "<password>x") {
		t.Fatal("password not scrubbed")
	}
}

func TestDiagnoseOfflineCameraAndMotionOnly(t *testing.T) {
	cfg := diagNVR(t,
		`<InputProxyChannelStatusList><InputProxyChannelStatus><id>1</id><online>false</online><chanDetectResult>connectFail</chanDetectResult></InputProxyChannelStatus></InputProxyChannelStatusList>`,
		`<storage><hddList><hdd><id>1</id><status>ok</status><freeSpace>1200</freeSpace></hdd></hddList></storage>`,
		`<Track><TrackSchedule><ScheduleBlock><ScheduleAction><ActionRecordingMode>MOTION</ActionRecordingMode></ScheduleAction></ScheduleBlock></TrackSchedule><CustomExtensionList><CustomExtension><enableSchedule>true</enableSchedule></CustomExtension></CustomExtensionList></Track>`)
	m := byID(New().DiagnoseRecording(context.Background(), cfg, ch1))
	if m["camera.online"].Status != provider.DiagFail || !strings.Contains(m["camera.online"].Detail, "connectFail") ||
		m["storage"].Status != provider.DiagOK || m["schedule"].Status != provider.DiagWarn {
		t.Fatalf("%+v", m)
	}
}

func TestFullDisksAreOKWhileStillRecording(t *testing.T) {
	now := time.Now().UTC()
	f := func(t time.Time) string { return t.Format("2006-01-02T15:04:05") + "Z" }
	mux := http.NewServeMux()
	mux.HandleFunc("/ISAPI/ContentMgmt/InputProxy/channels/status", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<InputProxyChannelStatus><id>1</id><online>true</online></InputProxyChannelStatus>`)
	})
	mux.HandleFunc("/ISAPI/ContentMgmt/Storage", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<hddList><hdd><id>1</id><status>ok</status><freeSpace>0</freeSpace></hdd></hddList>`)
	})
	mux.HandleFunc("/ISAPI/ContentMgmt/search", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<CMSearchResult><responseStatusStrg>OK</responseStatusStrg><matchList><searchMatchItem><timeSpan><startTime>`+
			f(now.Add(-5*time.Minute))+`</startTime><endTime>`+f(now)+`</endTime></timeSpan></searchMatchItem></matchList></CMSearchResult>`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	p, _ := strconv.Atoi(port)
	m := byID(New().DiagnoseRecording(context.Background(), provider.DeviceConfig{Host: host, HTTPPort: p, Clock: provider.ClockConfig{WireIsUTC: true}}, ch1))
	if m["storage"].Status != provider.DiagOK || m["recent"].Status != provider.DiagOK {
		t.Fatalf("%+v", m)
	}
}
