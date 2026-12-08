//go:build windows

package webui

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/ammarnabileg/nvr/internal/events"
	"github.com/ammarnabileg/nvr/internal/provider/hikvision"
)

func mapEventChannel(vendor, ch string) string {
	if vendor == "hikvision" {
		return hikvision.ChannelKeyForEvent(ch)
	}
	return ""
}

func (a *App) evList(raw json.RawMessage) (any, error) {
	var in struct {
		Hours                               int
		Severity, Type, DeviceID, Status, Q string
		HideMotion                          bool
		Page                                int
	}
	_ = json.Unmarshal(raw, &in)
	f := events.Filter{Severity: in.Severity, Type: in.Type, DeviceID: in.DeviceID, Status: in.Status, Q: in.Q, HideMotion: in.HideMotion, Limit: 50, Offset: in.Page * 50}
	if in.Hours > 0 {
		f.From = time.Now().Add(-time.Duration(in.Hours) * time.Hour)
	}
	es, total, err := a.Events.Query(f)
	if err != nil {
		return nil, err
	}
	return map[string]any{"events": es, "total": total}, nil
}

func (a *App) evStats() (any, error) {
	since := time.Now().Truncate(time.Hour).Add(-23 * time.Hour)
	m, hist, err := a.Events.Stats(since)
	if err != nil {
		return nil, err
	}
	conn := map[string]string{}
	if a.evl != nil {
		conn = a.evl.Status()
	}
	return map[string]any{"stats": m, "hist": hist, "since": since.UnixMilli(), "listeners": conn}, nil
}

func (a *App) evUpdate(user string, raw json.RawMessage) error {
	var in struct {
		ID                     int64
		Status, Assignee, Note string
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return err
	}
	if in.Assignee == "@me" {
		in.Assignee = user
	}
	if err := a.Events.Update(in.ID, user, in.Status, in.Assignee, in.Note); err != nil {
		return err
	}
	_ = a.Auth.Audit(user, "event.update", fmt.Sprintf("#%d status=%s assignee=%s note=%q", in.ID, in.Status, in.Assignee, in.Note))
	return nil
}
