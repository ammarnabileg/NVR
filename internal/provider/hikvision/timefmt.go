package hikvision

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ammarnabileg/nvr/internal/provider"
)

// wireClock converts between internal UTC and what the device expects.
type wireClock struct {
	utc    bool
	offset time.Duration // device local = UTC + offset
}

func clockFor(cfg provider.DeviceConfig, detected time.Duration, detectedOK bool) wireClock {
	if cfg.Clock.WireIsUTC {
		return wireClock{utc: true}
	}
	if cfg.Clock.AutoOffset && detectedOK {
		return wireClock{offset: detected}
	}
	return wireClock{offset: cfg.Clock.FixedOffset}
}

// ISAPI search format: 2006-01-02T15:04:05Z (Z often means *local* time).
func (w wireClock) isapi(t time.Time) string {
	return w.toWire(t).Format("2006-01-02T15:04:05") + "Z"
}

// RTSP starttime format: 20060102T150405Z.
func (w wireClock) rtsp(t time.Time) string {
	return w.toWire(t).Format("20060102T150405") + "Z"
}

func (w wireClock) toWire(t time.Time) time.Time {
	t = t.UTC()
	if w.utc {
		return t
	}
	return t.Add(w.offset)
}

// parse a device timestamp into UTC. Explicit numeric offsets are trusted;
// a bare or "Z" suffix is interpreted according to the clock config.
func (w wireClock) parse(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if t, err := time.Parse("2006-01-02T15:04:05-07:00", s); err == nil {
		return t.UTC(), nil
	}
	core := strings.TrimSuffix(s, "Z")
	t, err := time.Parse("2006-01-02T15:04:05", core)
	if err != nil {
		return time.Time{}, err
	}
	if w.utc {
		return t, nil
	}
	return t.Add(-w.offset), nil
}

var posixTZ = regexp.MustCompile(`^[A-Za-z]+([+-]?)(\d{1,2})(?::(\d{2}))?(?::(\d{2}))?`)

// parseDeviceOffset reads /ISAPI/System/time. localTime normally carries an
// explicit offset ("2024-05-01T10:00:00+03:00"); otherwise the POSIX timeZone
// string is used ("CST-3:00:00" means UTC+3 — POSIX signs are inverted).
// DST rules inside the POSIX string are NOT applied: field-test DST regions.
func parseDeviceOffset(localTime, tz string) (time.Duration, bool) {
	if t, err := time.Parse("2006-01-02T15:04:05-07:00", strings.TrimSpace(localTime)); err == nil {
		_, off := t.Zone()
		return time.Duration(off) * time.Second, true
	}
	m := posixTZ.FindStringSubmatch(strings.TrimSpace(tz))
	if m == nil {
		return 0, false
	}
	h, _ := strconv.Atoi(m[2])
	min, _ := strconv.Atoi(m[3])
	d := time.Duration(h)*time.Hour + time.Duration(min)*time.Minute
	if m[1] != "-" { // POSIX positive = west of UTC
		d = -d
	}
	return d, true
}
