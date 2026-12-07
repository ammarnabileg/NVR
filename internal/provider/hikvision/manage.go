package hikvision

import (
	"context"
	"fmt"
	"html"
	"regexp"
	"strings"
	"time"

	"github.com/ammarnabileg/nvr/internal/provider"
)

// ---- rename a channel on the NVR itself ----

var nameRe = regexp.MustCompile(`(?s)<name>.*?</name>`)

// RenameChannel changes the channel name stored on the NVR. The channel XML
// is read, only its first <name> element replaced, and written back, so every
// other setting the firmware has is preserved byte for byte. Requires an NVR
// account with configuration rights (a Live View/Playback account gets 403).
func (p *Provider) RenameChannel(ctx context.Context, cfg provider.DeviceConfig, ch provider.Channel, name string) error {
	id := ch.Refs[RefInputProxy]
	name = strings.TrimSpace(name)
	if id == "" {
		return provider.Errorf(provider.KindNotSupported, errNoRefs, "channel %s", ch.Key)
	}
	if name == "" || len([]rune(name)) > 32 {
		return provider.Errorf(provider.KindNotSupported, nil, "name must be 1-32 characters")
	}
	c := newClient(cfg)
	path := "/ISAPI/ContentMgmt/InputProxy/channels/" + id
	raw, err := c.raw(ctx, "GET", path, nil)
	if err != nil {
		return err
	}
	loc := nameRe.FindIndex(raw)
	if loc == nil {
		return provider.Errorf(provider.KindNotSupported, nil, "channel XML has no <name>")
	}
	body := append(append(append([]byte{}, raw[:loc[0]]...), []byte("<name>"+html.EscapeString(name)+"</name>")...), raw[loc[1]:]...)
	_, err = c.raw(ctx, "PUT", path, body)
	return err
}

// ---- recording state ----

// RecordingStatus derives "is it recording now" from the recording search
// (the API already verified on the field devices) rather than from status
// endpoints whose shape differs per firmware: a channel is recording when its
// newest segment ends within `slack` of now. Motion/event-only recording
// therefore shows as idle between events, which is the truth.
func (p *Provider) RecordingStatus(ctx context.Context, cfg provider.DeviceConfig, ch provider.Channel, now time.Time) provider.RecStatus {
	const window, slack = 30 * time.Minute, 3 * time.Minute
	segs, err := p.SearchRecordings(ctx, cfg, ch, now.Add(-window), now.Add(time.Minute))
	if err != nil {
		return provider.RecStatus{State: provider.RecUnknown, Err: err}
	}
	if len(segs) == 0 {
		return provider.RecStatus{State: provider.RecNone}
	}
	last := segs[len(segs)-1].End
	if now.Sub(last) <= slack {
		return provider.RecStatus{State: provider.RecActive, LastEnd: last}
	}
	return provider.RecStatus{State: provider.RecIdle, LastEnd: last}
}

// ManualRecord starts or stops manual recording on the NVR for the channel's
// main track. NOT YET FIELD-TESTED on the target firmware; manual recording
// typically does not survive an NVR reboot and does not replace a schedule.
func (p *Provider) ManualRecord(ctx context.Context, cfg provider.DeviceConfig, ch provider.Channel, start bool) error {
	track := ch.Refs[RefTrack]
	if track == "" {
		return provider.Errorf(provider.KindNotSupported, errNoRefs, "channel %s", ch.Key)
	}
	verb := "stop"
	if start {
		verb = "start"
	}
	_, err := newClient(cfg).raw(ctx, "PUT", fmt.Sprintf("/ISAPI/ContentMgmt/record/control/manual/%s/tracks/%s", verb, track), nil)
	return err
}

var (
	_ provider.RecordingReporter = (*Provider)(nil)
	_ provider.ChannelManager    = (*Provider)(nil)
)

// NormalizeMAC returns aa:bb:cc:dd:ee:ff, or "" for anything that is not a
// usable MAC (empty, all zeros, broadcast).
func NormalizeMAC(s string) string {
	var hexd []rune
	for _, r := range strings.ToLower(s) {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') {
			hexd = append(hexd, r)
		}
	}
	if len(hexd) != 12 {
		return ""
	}
	h := string(hexd)
	if h == "000000000000" || h == "ffffffffffff" {
		return ""
	}
	return h[0:2] + ":" + h[2:4] + ":" + h[4:6] + ":" + h[6:8] + ":" + h[8:10] + ":" + h[10:12]
}

// RawGET returns a device answer with passwords scrubbed (diagnostics only).
func RawGET(ctx context.Context, cfg provider.DeviceConfig, path string) (string, error) {
	b, err := newClient(cfg).raw(ctx, "GET", path, nil)
	return scrub(b), err
}
