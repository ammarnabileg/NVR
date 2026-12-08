package hikvision

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/ammarnabileg/nvr/internal/provider"
)

// Recording schedule of a channel's track (/ISAPI/ContentMgmt/record/tracks/<id>).
// Layout confirmed on a field device (DS-9664NI-I16, V4.61.025): see
// testdata/track_*.xml. The writing path is still to be field-tested. Writes are minimal edits of the
// device's own XML (every other byte is sent back unchanged), always read
// back to verify, and the caller keeps the original for one-click restore.

var modeRe = regexp.MustCompile(`(?s)(<ActionRecordingMode>)(.*?)(</ActionRecordingMode>)`)
var enableRe = regexp.MustCompile(`(?s)(<enableSchedule>)(.*?)(</enableSchedule>)`)

func trackPath(ch provider.Channel) (string, error) {
	t := ch.Refs[RefTrack]
	if t == "" {
		return "", provider.Errorf(provider.KindNotSupported, errNoRefs, "channel %s", ch.Key)
	}
	return "/ISAPI/ContentMgmt/record/tracks/" + t, nil
}

func parseSchedule(raw []byte) provider.Schedule {
	// Count only blocks that hold actions: the field device also carries an
	// empty <HolidaySchedule><ScheduleBlock> (DS-9664NI-I16, V4.61.025).
	n := 0
	for _, b := range blocks(raw, "ScheduleBlock") {
		if strings.Contains(b, "<ScheduleAction>") {
			n++
		}
	}
	s := provider.Schedule{Blocks: n, Raw: string(raw)}
	if e := strings.ToLower(tag(raw, "enableSchedule")); e != "" {
		v := e == "true"
		s.Enabled = &v
	}
	s.Modes = uniq(allTags(raw, "ActionRecordingMode"))
	s.Mode = classifySchedule(s)
	return s
}

// classifySchedule reduces the device's modes to what an operator cares about.
func classifySchedule(s provider.Schedule) provider.RecMode {
	switch {
	case s.Enabled != nil && !*s.Enabled:
		return provider.ModeOff
	case s.Blocks == 0 || len(s.Modes) == 0:
		return provider.ModeNone
	}
	cont, event := false, false
	for _, m := range s.Modes {
		if m == "CMR" || m == "CONTINUOUS" {
			cont = true
		} else {
			event = true
		}
	}
	switch {
	case cont && event:
		return provider.ModeMixed
	case cont:
		return provider.ModeContinuous
	}
	return provider.ModeEvent
}

func (p *Provider) RecordingSchedule(ctx context.Context, cfg provider.DeviceConfig, ch provider.Channel) (provider.Schedule, error) {
	path, err := trackPath(ch)
	if err != nil {
		return provider.Schedule{}, err
	}
	raw, err := newClient(cfg).raw(ctx, "GET", path, nil)
	if err != nil {
		return provider.Schedule{}, err
	}
	return parseSchedule(raw), nil
}

// SetRecordingMode switches every time block of the schedule to one mode
// ("CMR" continuous or "MOTION"), enabling the schedule if it was off. The
// time blocks themselves are not changed. Returns the original XML.
func (p *Provider) SetRecordingMode(ctx context.Context, cfg provider.DeviceConfig, ch provider.Channel, mode string) (string, error) {
	if mode != "CMR" && mode != "MOTION" {
		return "", provider.Errorf(provider.KindNotSupported, nil, "unsupported mode %q", mode)
	}
	path, err := trackPath(ch)
	if err != nil {
		return "", err
	}
	c := newClient(cfg)
	orig, err := c.raw(ctx, "GET", path, nil)
	if err != nil {
		return "", err
	}
	if parseSchedule(orig).Blocks == 0 || !modeRe.Match(orig) {
		return "", provider.Errorf(provider.KindNotSupported, nil, "no recording schedule on the device: create one in the NVR interface first")
	}
	body := modeRe.ReplaceAll(orig, []byte("${1}"+mode+"${3}"))
	body = enableRe.ReplaceAll(body, []byte("${1}true${3}"))
	if _, err := c.raw(ctx, "PUT", path, body); err != nil {
		return string(orig), err
	}
	got, err := c.raw(ctx, "GET", path, nil)
	if err != nil {
		return string(orig), fmt.Errorf("written but could not verify: %w", err)
	}
	s := parseSchedule(got)
	if len(s.Modes) != 1 || s.Modes[0] != mode {
		return string(orig), fmt.Errorf("device did not apply the change (now: %s)", strings.Join(s.Modes, ","))
	}
	return string(orig), nil
}

// RestoreSchedule writes a previously saved schedule back unchanged.
func (p *Provider) RestoreSchedule(ctx context.Context, cfg provider.DeviceConfig, ch provider.Channel, raw string) error {
	path, err := trackPath(ch)
	if err != nil {
		return err
	}
	_, err = newClient(cfg).raw(ctx, "PUT", path, []byte(raw))
	return err
}

var _ provider.ScheduleManager = (*Provider)(nil)
