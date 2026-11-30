//go:build windows

package webui

import (
	"context"
	"errors"
	"sync"
	"time"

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
