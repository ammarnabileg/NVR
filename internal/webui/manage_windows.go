//go:build windows

package webui

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ammarnabileg/nvr/internal/live"
	"github.com/ammarnabileg/nvr/internal/provider"
)

var errNoManage = errors.New("not supported by this device connector")

// recStatus checks every camera of one NVR (4 searches in parallel).
func (a *App) recStatus(deviceID string) (map[string]any, error) {
	d, err := a.Cat.Device(deviceID)
	if err != nil {
		return nil, err
	}
	p, err := provider.Get(d.Vendor)
	if err != nil {
		return nil, err
	}
	rr, ok := p.(provider.RecordingReporter)
	if !ok {
		return nil, provider.Errorf(provider.KindNotSupported, errNoManage, "recording status")
	}
	cfg, err := a.Cat.Config(d)
	if err != nil {
		return nil, err
	}
	cams, err := a.Cat.Search(d.Name, 0)
	if err != nil {
		return nil, err
	}
	// Field: with 4 parallel searches and one 3-minute deadline for all 56
	// cameras, part of them ended "unknown". NVR record search is slow and
	// the NVR limits concurrent searches, so: 2 at a time, each with its own
	// deadline, and one retry.
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	out := map[string]any{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 2)
	now := time.Now()
	for _, c := range cams {
		if c.DeviceID != d.ID || !c.Available {
			continue
		}
		c := c
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			var st provider.RecStatus
			for attempt := 0; attempt < 2; attempt++ {
				one, cancel1 := context.WithTimeout(ctx, 45*time.Second)
				st = rr.RecordingStatus(one, cfg, c.Channel(), now)
				cancel1()
				if st.State != provider.RecUnknown || ctx.Err() != nil {
					break
				}
				logf("recStatus %s/%s attempt %d: %v", d.Name, c.ChannelKey, attempt+1, st.Err)
			}
			m := map[string]any{"state": string(st.State)}
			if !st.LastEnd.IsZero() {
				m["lastEnd"] = st.LastEnd.UnixMilli()
			}
			if st.Err != nil {
				m["err"] = describe(st.Err)
				m["kind"] = provider.KindOf(st.Err).String()
			}
			mu.Lock()
			out[c.ID] = m
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out, nil
}

func (a *App) camManager(cameraID string) (provider.ChannelManager, provider.DeviceConfig, provider.Channel, string, error) {
	tg, err := a.Resolve(cameraID)
	if err != nil {
		return nil, provider.DeviceConfig{}, provider.Channel{}, "", err
	}
	m, ok := tg.Provider.(provider.ChannelManager)
	if !ok {
		return nil, tg.Config, tg.Channel, tg.DeviceID, provider.Errorf(provider.KindNotSupported, errNoManage, "channel management")
	}
	return m, tg.Config, tg.Channel, tg.DeviceID, nil
}

func (a *App) renameOnDevice(cameraID, name string) error {
	m, cfg, ch, devID, err := a.camManager(cameraID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := m.RenameChannel(ctx, cfg, ch, name); err != nil {
		return err
	}
	if d, err := a.Cat.Device(devID); err == nil { // pull the new name back
		_, _ = a.Cat.Sync(ctx, d)
	}
	return nil
}

func (a *App) manualRecord(cameraID string, on bool) error {
	m, cfg, ch, _, err := a.camManager(cameraID)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return m.ManualRecord(ctx, cfg, ch, on)
}

func (a *App) recDiag(cameraID string) ([]provider.DiagCheck, error) {
	tg, err := a.Resolve(cameraID)
	if err != nil {
		return nil, err
	}
	dg, ok := tg.Provider.(provider.RecordingDiagnoser)
	if !ok {
		return nil, provider.Errorf(provider.KindNotSupported, errNoManage, "recording diagnosis")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	res := dg.DiagnoseRecording(ctx, tg.Config, tg.Channel)
	for _, c := range res {
		if c.Raw != "" {
			logf("recDiag %s %s=%s raw:\n%s", cameraID, c.ID, c.Status, c.Raw)
		}
	}
	return res, nil
}

// mediaReport explains, per open video, WHERE stutter comes from:
// decoder drops = CPU/GPU too slow to decode; display drops = rendering
// too slow (no GPU, Remote Desktop); buffering stalls = NVR/network did not
// deliver in time. Counters are cumulative since the stream was opened.
func (a *App) mediaReport() string {
	label := func(key string) string {
		var i int
		if _, err := fmt.Sscanf(key, "live:%d", &i); err == nil {
			a.live.mu.Lock()
			defer a.live.mu.Unlock()
			if t := a.live.tiles[i]; t != nil && t.Label != "" {
				return fmt.Sprintf("%s (%s)", key, t.Label)
			}
		}
		if _, err := fmt.Sscanf(key, "pb:%d", &i); err == nil {
			a.mu.Lock()
			defer a.mu.Unlock()
			if i < len(a.pbCams) {
				return fmt.Sprintf("%s (%s)", key, a.pbCams[i].Label())
			}
		}
		return key
	}
	ps := a.video.players()
	if len(ps) == 0 {
		return ""
	}
	keys := make([]string, 0, len(ps))
	for k := range ps {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	var dec, vo, net int
	b.WriteString("\n" + tr("— جودة التشغيل لكل فيديو —", "— playback health per video —") + "\n")
	for _, k := range keys {
		st := ps[k].Stats()
		if st.Codec == "" && !st.PositionOK {
			continue
		}
		fmt.Fprintf(&b, "%-40s %s %dx%d %.0ffps hw=%s | decodeDrops=%d displayDrops=%d stalls=%d buffer=%.1fs%s\n",
			label(k), st.Codec, st.Width, st.Height, st.FPS, st.Hwdec, st.DecoderDrops, st.VODrops, st.Stalls, st.CacheSecs,
			map[bool]string{true: " BUFFERING", false: ""}[st.Buffering])
		if st.DecoderDrops > 0 {
			dec++
		}
		if st.VODrops > 0 {
			vo++
		}
		if st.Stalls > 0 || st.Buffering {
			net++
		}
	}
	b.WriteString(tr("التشخيص: ", "Verdict: "))
	switch {
	case dec == 0 && vo == 0 && net == 0:
		b.WriteString(tr("لا تقطيع مُسجَّل. إن كان ما تراه متقطعًا فالسبب في نقل الشاشة (Remote Desktop) لا في التشغيل.",
			"no stutter recorded. If what you see stutters, the cause is screen transport (Remote Desktop), not playback."))
	default:
		if net > 0 {
			b.WriteString(tr(fmt.Sprintf("%d فيديو ينتظر البيانات من الجهاز/الشبكة. ", net), fmt.Sprintf("%d video(s) waiting for data from the NVR/network. ", net)))
		}
		if dec > 0 {
			b.WriteString(tr(fmt.Sprintf("%d فيديو لا يُفك بالسرعة الكافية (المعالج/كرت الشاشة). ", dec), fmt.Sprintf("%d video(s) not decoded fast enough (CPU/GPU). ", dec)))
		}
		if vo > 0 {
			b.WriteString(tr(fmt.Sprintf("%d فيديو لا يُعرض بالسرعة الكافية (لا كرت شاشة أو Remote Desktop). ", vo), fmt.Sprintf("%d video(s) not displayed fast enough (no GPU or Remote Desktop). ", vo)))
		}
	}
	b.WriteString("\n")
	return b.String()
}

func (a *App) scheduleTarget(cameraID string) (provider.ScheduleManager, live.Target, error) {
	tg, err := a.Resolve(cameraID)
	if err != nil {
		return nil, tg, err
	}
	sm, ok := tg.Provider.(provider.ScheduleManager)
	if !ok {
		return nil, tg, provider.Errorf(provider.KindNotSupported, errNoManage, "recording schedule")
	}
	return sm, tg, nil
}

// schedules reads the recording mode of every camera of one device.
func (a *App) schedules(deviceID string) (map[string]any, error) {
	cams, err := a.Cat.Search("", 0)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	out := map[string]any{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 2)
	for _, c := range cams {
		if c.DeviceID != deviceID || !c.Available {
			continue
		}
		c := c
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			m := map[string]any{}
			if sm, tg, err := a.scheduleTarget(c.ID); err != nil {
				m["err"] = describe(err)
			} else {
				one, cancel1 := context.WithTimeout(ctx, 30*time.Second)
				s, err := sm.RecordingSchedule(one, tg.Config, tg.Channel)
				cancel1()
				if err != nil {
					m["err"] = describe(err)
					logf("sched.list %s/%s: %v", c.DeviceName, c.ChannelKey, err)
				} else {
					m["mode"], m["modes"] = s.Mode, s.Modes
				}
			}
			if _, ts, err := a.Cat.ScheduleBackup(c.ID); err == nil {
				m["backup"] = ts
			}
			mu.Lock()
			out[c.ID] = m
			mu.Unlock()
		}()
	}
	wg.Wait()
	return out, nil
}

// setModes changes the recording mode of several cameras, one at a time,
// saving each original schedule first. Per-camera results are returned.
func (a *App) setModes(user string, ids []string, mode string) map[string]string {
	res := map[string]string{}
	for _, id := range ids {
		sm, tg, err := a.scheduleTarget(id)
		if err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			var orig string
			orig, err = sm.SetRecordingMode(ctx, tg.Config, tg.Channel, mode)
			cancel()
			if orig != "" {
				_ = a.Cat.SaveScheduleBackup(id, user, orig)
			}
		}
		c, _ := a.Cat.Camera(id)
		if err != nil {
			res[id] = describe(err)
			logf("setMode %s %s/%s -> %s: %v", user, c.DeviceName, c.ChannelKey, mode, err)
		} else {
			res[id] = ""
		}
		detail := fmt.Sprintf("%s/%s %s -> %s", c.DeviceName, c.ChannelKey, c.Label(), mode)
		if err != nil {
			detail += " FAILED: " + err.Error()
		}
		_ = a.Auth.Audit(user, "nvr.recordingMode", detail)
	}
	return res
}

func (a *App) restoreSchedule(user, id string) error {
	raw, ts, err := a.Cat.ScheduleBackup(id)
	if err != nil {
		return provider.Errorf(provider.KindNotSupported, err, "no saved schedule for this camera")
	}
	sm, tg, err := a.scheduleTarget(id)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	err = sm.RestoreSchedule(ctx, tg.Config, tg.Channel, raw)
	c, _ := a.Cat.Camera(id)
	detail := fmt.Sprintf("%s/%s %s restored backup of %s", c.DeviceName, c.ChannelKey, c.Label(), ts)
	if err != nil {
		detail += " FAILED: " + err.Error()
	}
	_ = a.Auth.Audit(user, "nvr.scheduleRestore", detail)
	return err
}
