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

// DiagnoseRecording reads the NVR settings that decide whether a channel
// records and explains what is wrong. Parsing is deliberately tolerant
// (tag search, not a fixed schema): ISAPI layouts differ between firmware
// versions and these endpoints were written from the ISAPI documentation,
// not yet verified on the field firmware — every check therefore returns the
// raw XML it read (passwords removed) so it can be verified.
func (p *Provider) DiagnoseRecording(ctx context.Context, cfg provider.DeviceConfig, ch provider.Channel) []provider.DiagCheck {
	c := newClient(cfg)
	var out []provider.DiagCheck
	// What was actually recorded is read first: it is the verified signal and
	// it disambiguates the settings checks (field: disks reported freeSpace=0
	// on an NVR that was still recording — normal with overwrite enabled).
	recent := p.RecordingStatus(ctx, cfg, ch, time.Now())
	writing := recent.State == provider.RecActive || recent.State == provider.RecIdle
	add := func(id string, st provider.DiagStatus, detail string, raw []byte) {
		out = append(out, provider.DiagCheck{ID: id, Status: st, Detail: detail, Raw: scrub(raw)})
	}

	// 1. is the camera connected to the NVR?
	if raw, err := c.raw(ctx, "GET", "/ISAPI/ContentMgmt/InputProxy/channels/status", nil); err != nil {
		add("camera.online", provider.DiagUnknown, err.Error(), nil)
	} else {
		id := ch.Refs[RefInputProxy]
		online := ""
		for _, blk := range blocks(raw, "InputProxyChannelStatus") {
			if tag(blk, "id") == id {
				online = tag(blk, "online")
				if ex := tag(blk, "chanDetectResult"); ex != "" {
					online += " (" + ex + ")"
				}
			}
		}
		switch {
		case strings.HasPrefix(online, "true"):
			add("camera.online", provider.DiagOK, "", nil)
		case online == "":
			add("camera.online", provider.DiagUnknown, "channel not found in status list", raw)
		default:
			add("camera.online", provider.DiagFail, "camera not connected to the NVR: "+online, raw)
		}
	}

	// 2. storage: disks present, healthy, not full
	if raw, err := c.raw(ctx, "GET", "/ISAPI/ContentMgmt/Storage", nil); err != nil {
		add("storage", provider.DiagUnknown, err.Error(), nil)
	} else {
		disks := blocks(raw, "hdd")
		var bad, full []string
		ok := 0
		for _, d := range disks {
			name := firstNonEmpty(tag(d, "hddName"), "#"+tag(d, "id"))
			st := strings.ToLower(tag(d, "status"))
			free, _ := strconv.Atoi(tag(d, "freeSpace"))
			switch {
			case st != "ok" && st != "":
				bad = append(bad, name+"="+st)
			default:
				ok++
				if tag(d, "freeSpace") != "" && free == 0 {
					full = append(full, name)
				}
			}
		}
		switch {
		case len(disks) == 0:
			add("storage", provider.DiagFail, "no hard disk reported by the NVR", raw)
		case ok == 0:
			add("storage", provider.DiagFail, "no healthy disk: "+strings.Join(bad, ", "), raw)
		case len(bad) > 0:
			add("storage", provider.DiagWarn, fmt.Sprintf("%d healthy, problems: %s", ok, strings.Join(bad, ", ")), raw)
		case len(full) == ok && writing:
			add("storage", provider.DiagOK, fmt.Sprintf("%d disk(s) ok, full and overwriting oldest footage (new recordings are being written)", ok), nil)
		case len(full) == ok:
			add("storage", provider.DiagWarn, "all disks full and nothing recorded recently: check that overwrite is enabled", raw)
		default:
			add("storage", provider.DiagOK, fmt.Sprintf("%d disk(s) ok", ok), nil)
		}
	}

	// 3. recording schedule of the channel's track
	if track := ch.Refs[RefTrack]; track == "" {
		add("schedule", provider.DiagUnknown, "no track id for channel", nil)
	} else if raw, err := c.raw(ctx, "GET", "/ISAPI/ContentMgmt/record/tracks/"+track, nil); err != nil {
		add("schedule", provider.DiagUnknown, err.Error(), nil)
	} else {
		enabled := strings.ToLower(tag(raw, "enableSchedule"))
		modes := uniq(allTags(raw, "ActionRecordingMode"))
		nBlocks := len(blocks(raw, "ScheduleBlock"))
		switch {
		case enabled == "false":
			add("schedule", provider.DiagFail, "recording schedule is DISABLED for this channel", raw)
		case nBlocks == 0:
			add("schedule", provider.DiagFail, "no recording schedule configured", raw)
		case len(modes) > 0 && !contains(modes, "CMR") && !contains(modes, "CONTINUOUS"):
			add("schedule", provider.DiagWarn, "records on events only ("+strings.Join(modes, ", ")+"): nothing is recorded without an event", raw)
		default:
			d := fmt.Sprintf("enabled=%s blocks=%d modes=%s", firstNonEmpty(enabled, "?"), nBlocks, strings.Join(modes, ","))
			add("schedule", provider.DiagOK, d, raw)
		}
	}

	// 4. what actually got recorded (the verified path)
	st := recent
	switch st.State {
	case provider.RecActive:
		add("recent", provider.DiagOK, "recording now", nil)
	case provider.RecIdle:
		add("recent", provider.DiagWarn, "last recording ended "+st.LastEnd.Local().Format("15:04:05"), nil)
	case provider.RecNone:
		add("recent", provider.DiagFail, "nothing recorded in the last 30 minutes", nil)
	default:
		add("recent", provider.DiagUnknown, fmt.Sprint(st.Err), nil)
	}
	return out
}

var _ provider.RecordingDiagnoser = (*Provider)(nil)

var pwRe = regexp.MustCompile(`(?is)<(password|passwd|pwd)>.*?</(password|passwd|pwd)>`)

func scrub(b []byte) string {
	if b == nil {
		return ""
	}
	s := pwRe.ReplaceAllString(string(b), "<$1>***</$1>")
	if len(s) > 8000 {
		s = s[:8000] + "…"
	}
	return s
}

func tagRe(name string) *regexp.Regexp {
	return regexp.MustCompile(`(?is)<` + name + `(?:\s[^>]*)?>(.*?)</` + name + `>`)
}

func tag(b any, name string) string {
	m := tagRe(name).FindStringSubmatch(str(b))
	if m == nil {
		return ""
	}
	return strings.TrimSpace(m[1])
}

func allTags(b any, name string) []string {
	var out []string
	for _, m := range tagRe(name).FindAllStringSubmatch(str(b), -1) {
		out = append(out, strings.TrimSpace(m[1]))
	}
	return out
}

func blocks(b any, name string) []string { return allTags(b, name) }

func str(b any) string {
	switch v := b.(type) {
	case []byte:
		return string(v)
	case string:
		return v
	}
	return ""
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		s = strings.ToUpper(s)
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}
