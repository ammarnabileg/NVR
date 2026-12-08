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

func TestFirmwareDate(t *testing.T) {
	if d := firmwareDate("V4.61.025 build 220905"); !d.Equal(time.Date(2022, 9, 5, 0, 0, 0, 0, time.UTC)) {
		t.Fatal(d)
	}
	if !firmwareDate("V5").IsZero() {
		t.Fatal("no build date should be zero")
	}
}

func TestDeviceHealthClockAndDisks(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/ISAPI/System/deviceInfo", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<DeviceInfo><model>DS-9664NI-I16</model><firmwareVersion>V4.61.025</firmwareVersion><firmwareReleasedDate>build 220905</firmwareReleasedDate></DeviceInfo>`)
	})
	mux.HandleFunc("/ISAPI/System/time", func(w http.ResponseWriter, r *http.Request) {
		dev := time.Now().Add(2 * time.Minute).In(time.FixedZone("", 3*3600)) // device 2 min fast, UTC+3
		io.WriteString(w, `<Time><localTime>`+dev.Format("2006-01-02T15:04:05-07:00")+`</localTime></Time>`)
	})
	mux.HandleFunc("/ISAPI/ContentMgmt/Storage", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `<storage><hddList><hdd><id>1</id><hddName>hdd1</hddName><status>ok</status><capacity>3815447</capacity><freeSpace>0</freeSpace></hdd></hddList></storage>`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	p, _ := strconv.Atoi(port)
	h := New().DeviceHealth(context.Background(), provider.DeviceConfig{Host: host, HTTPPort: p, Username: "admin"})
	if !h.Reachable || !h.ClockKnown || h.ClockDrift < 119*time.Second || h.ClockDrift > 121*time.Second {
		t.Fatalf("clock: %+v", h)
	}
	if len(h.Disks) != 1 || h.Disks[0].CapacityMB != 3815447 || !h.DefaultAdminUser || h.FirmwareDate.Year() != 2022 {
		t.Fatalf("%+v", h)
	}
}
