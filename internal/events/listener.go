package events

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/ammarnabileg/nvr/internal/catalog"
	"github.com/ammarnabileg/nvr/internal/provider"
)

// Listener keeps one event stream open per NVR, reconnecting with backoff,
// and records connection loss/restore as events of its own.
type Listener struct {
	Cat     *catalog.Service
	Store   *Store
	MapChan func(vendor, ch string) string // device event channel → catalog key
	Logf    func(string, ...any)

	mu      sync.Mutex
	running map[string]context.CancelFunc
	state   map[string]string // deviceID → "connected" | "error: ..."
}

func (l *Listener) Status() map[string]string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := map[string]string{}
	for k, v := range l.state {
		out[k] = v
	}
	return out
}

// Sync starts listeners for new devices and stops removed ones.
func (l *Listener) Sync(ctx context.Context) {
	devs, err := l.Cat.Devices()
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.running == nil {
		l.running, l.state = map[string]context.CancelFunc{}, map[string]string{}
	}
	seen := map[string]bool{}
	for _, d := range devs {
		seen[d.ID] = true
		if _, ok := l.running[d.ID]; ok {
			continue
		}
		c, cancel := context.WithCancel(ctx)
		l.running[d.ID] = cancel
		go l.run(c, d.ID)
	}
	for id, cancel := range l.running {
		if !seen[id] {
			cancel()
			delete(l.running, id)
			delete(l.state, id)
		}
	}
}

func (l *Listener) set(id, st string) {
	l.mu.Lock()
	l.state[id] = st
	l.mu.Unlock()
}

func (l *Listener) run(ctx context.Context, deviceID string) {
	backoff := 5 * time.Second
	wasUp := true
	var started time.Time
	for ctx.Err() == nil {
		got := 0 // events received on this connection
		d, err := l.Cat.Device(deviceID)
		if err != nil {
			return
		}
		p, err := provider.Get(d.Vendor)
		var es provider.EventSource
		if err == nil {
			var ok bool
			if es, ok = p.(provider.EventSource); !ok {
				l.set(deviceID, "not supported")
				return
			}
		}
		var cfg provider.DeviceConfig
		if err == nil {
			cfg, err = l.Cat.Config(d)
		}
		if err == nil {
			ch := make(chan provider.DeviceEvent, 64)
			done := make(chan error, 1)
			started = time.Now()
			go func() { done <- es.Events(ctx, cfg, ch) }()
			l.set(deviceID, "connected")
			if !wasUp {
				l.record(d, provider.DeviceEvent{Time: time.Now().UTC(), Type: "device.online", Active: true})
				wasUp = true
			}
		loop:
			for {
				select {
				case e := <-ch:
					got++
					if !e.Active || e.Type == "heartbeat" {
						continue // ends of conditions and keep-alives are not new events
					}
					l.record(d, e)
				case err = <-done:
					break loop
				}
			}
			if time.Since(started) > time.Minute {
				backoff = 5 * time.Second // it had been working
			}
		}
		if ctx.Err() != nil {
			return
		}
		if got > 0 && errors.Is(err, io.ErrUnexpectedEOF) {
			// Some firmwares (DS-9664NI-I16 V4.61.025) close the stream after
			// a burst of events. That is normal: reconnect at once so the next
			// event is not missed, and keep showing the device as connected.
			backoff = 5 * time.Second
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
			continue
		}
		if errors.Is(err, io.ErrUnexpectedEOF) && time.Since(started) < 15*time.Second {
			// device answers 200 then closes at once: it is refusing to push
			// events (alarm connection limit reached, or alerts not enabled)
			l.set(deviceID, "refused")
		} else {
			l.set(deviceID, "error: "+err.Error())
		}
		if wasUp && provider.KindOf(err) == provider.KindOffline {
			l.record(d, provider.DeviceEvent{Time: time.Now().UTC(), Type: "device.offline", Active: true, Detail: err.Error()})
			wasUp = false
		}
		if l.Logf != nil {
			l.Logf("events %s: %v (retry in %s)", d.Name, err, backoff)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > 5*time.Minute {
			backoff = 5 * time.Minute
		}
	}
}

func (l *Listener) record(d catalog.Device, e provider.DeviceEvent) {
	ev := Event{TS: e.Time.UTC().Format(time.RFC3339), DeviceID: d.ID, DeviceName: d.Name, Channel: e.Channel, Type: e.Type, Detail: e.Detail}
	if l.MapChan != nil && e.Channel != "" {
		if key := l.MapChan(d.Vendor, e.Channel); key != "" {
			if cams, err := l.Cat.Search(d.Name, 0); err == nil {
				for _, c := range cams {
					if c.DeviceID == d.ID && c.ChannelKey == key {
						ev.CameraID, ev.CameraName = c.ID, c.Label()
					}
				}
			}
		}
	}
	_, _, _ = l.Store.Add(ev)
}
