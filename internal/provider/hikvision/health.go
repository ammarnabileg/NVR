package hikvision

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ammarnabileg/nvr/internal/provider"
)

// DeviceHealth gathers device-level facts for the health report.
func (p *Provider) DeviceHealth(ctx context.Context, cfg provider.DeviceConfig) provider.DeviceHealth {
	h := provider.DeviceHealth{HTTPS: cfg.HTTPS, DefaultAdminUser: strings.EqualFold(cfg.Username, "admin")}
	c := newClient(cfg)
	var di deviceInfoXML
	if err := c.do(ctx, "GET", "/ISAPI/System/deviceInfo", nil, &di); err != nil {
		h.Err = err
		return h
	}
	h.Reachable = true
	h.Model, h.Firmware = di.Model, strings.TrimSpace(di.FirmwareVersion+" "+di.FirmwareDate)
	h.FirmwareDate = firmwareDate(h.Firmware)

	// clock drift: device local time (with its own offset) vs this PC (UTC)
	var t timeXML
	before := time.Now()
	if err := c.do(ctx, "GET", "/ISAPI/System/time", nil, &t); err == nil {
		after := time.Now()
		if dt, err := time.Parse("2006-01-02T15:04:05-07:00", strings.TrimSpace(t.LocalTime)); err == nil {
			mid := before.Add(after.Sub(before) / 2)
			h.ClockDrift = dt.Sub(mid).Round(time.Second)
			h.ClockKnown = true
		}
	}
	// disks (parser per ISAPI docs; field verification pending)
	if raw, err := c.raw(ctx, "GET", "/ISAPI/ContentMgmt/Storage", nil); err == nil {
		h.DisksKnown = true
		for _, d := range blocks(raw, "hdd") {
			capMB, _ := strconv.ParseInt(tag(d, "capacity"), 10, 64)
			freeMB, _ := strconv.ParseInt(tag(d, "freeSpace"), 10, 64)
			h.Disks = append(h.Disks, provider.Disk{Name: firstNonEmpty(tag(d, "hddName"), "#"+tag(d, "id")),
				Status: strings.ToLower(tag(d, "status")), CapacityMB: capMB, FreeMB: freeMB})
		}
	}
	return h
}

var buildRe = regexp.MustCompile(`build\s*(\d{6})`)

// firmwareDate reads "V4.61.025 build 220905" → 2022-09-05.
func firmwareDate(fw string) time.Time {
	m := buildRe.FindStringSubmatch(fw)
	if m == nil {
		return time.Time{}
	}
	t, err := time.Parse("060102", m[1])
	if err != nil {
		return time.Time{}
	}
	return t
}

// CameraHealth: recording in the last 24h and how far back footage goes.
func (p *Provider) CameraHealth(ctx context.Context, cfg provider.DeviceConfig, ch provider.Channel, now time.Time) provider.CameraHealth {
	var h provider.CameraHealth
	segs, err := p.SearchRecordings(ctx, cfg, ch, now.Add(-24*time.Hour), now.Add(time.Minute))
	if err != nil {
		h.Err = err
		return h
	}
	h.Checked = true
	for _, s := range segs {
		h.Recorded24h += s.End.Sub(s.Start)
		if s.End.After(h.LastEnd) {
			h.LastEnd = s.End
		}
	}
	if o, err := p.oldestRecording(ctx, cfg, ch, now); err == nil {
		h.Oldest = o
	} else {
		h.Err = err
	}
	return h
}

// oldestRecording asks for the first few matches over a long window; the
// earliest start among them is the start of the retained footage.
func (p *Provider) oldestRecording(ctx context.Context, cfg provider.DeviceConfig, ch provider.Channel, now time.Time) (time.Time, error) {
	track := ch.Refs[RefTrack]
	if track == "" {
		return time.Time{}, provider.Errorf(provider.KindNotSupported, errNoRefs, "channel %s", ch.Key)
	}
	c := newClient(cfg)
	clk := p.clock(ctx, cfg, c)
	body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<CMSearchDescription><searchID>%s</searchID><trackList><trackID>%s</trackID></trackList>
<timeSpanList><timeSpan><startTime>%s</startTime><endTime>%s</endTime></timeSpan></timeSpanList>
<maxResults>5</maxResults><searchResultPostion>0</searchResultPostion></CMSearchDescription>`,
		newUUID(), xmlEsc(track), clk.isapi(now.AddDate(-2, 0, 0)), clk.isapi(now))
	var res searchResultXML
	if err := c.do(ctx, "POST", "/ISAPI/ContentMgmt/search", []byte(body), &res); err != nil {
		return time.Time{}, err
	}
	var oldest time.Time
	for _, it := range res.Items {
		if s, err := clk.parse(it.Start); err == nil && (oldest.IsZero() || s.Before(oldest)) {
			oldest = s
		}
	}
	return oldest, nil
}

var _ provider.HealthReporter = (*Provider)(nil)
