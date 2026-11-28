// Package fake is a test-only connector. It is never registered in the
// shipped application.
package fake

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ammarnabileg/nvr/internal/provider"
)

type Provider struct {
	mu            sync.Mutex
	Delay         func(ch provider.Channel) time.Duration
	Fail          map[string]error // channel key -> error
	Segments      map[string][]provider.Segment
	Inventory     []provider.Channel
	Complete      bool
	open          atomic.Int64
	Opens         atomic.Int64
	MaxConcurrent atomic.Int64
	inflight      atomic.Int64
}

func New() *Provider {
	return &Provider{Fail: map[string]error{}, Segments: map[string][]provider.Segment{}, Complete: true}
}

func (p *Provider) Vendor() string { return "fake" }
func (p *Provider) Open() int64    { return p.open.Load() }

func (p *Provider) TestConnection(context.Context, provider.DeviceConfig) (provider.DeviceInfo, provider.Capabilities, error) {
	return provider.DeviceInfo{Model: "FAKE"}, provider.Capabilities{}, nil
}
func (p *Provider) Channels(context.Context, provider.DeviceConfig) ([]provider.Channel, bool, error) {
	return p.Inventory, p.Complete, nil
}

func (p *Provider) wait(ctx context.Context, ch provider.Channel) error {
	n := p.inflight.Add(1)
	defer p.inflight.Add(-1)
	for {
		m := p.MaxConcurrent.Load()
		if n <= m || p.MaxConcurrent.CompareAndSwap(m, n) {
			break
		}
	}
	p.mu.Lock()
	d := time.Duration(0)
	if p.Delay != nil {
		d = p.Delay(ch)
	}
	err := p.Fail[ch.Key]
	p.mu.Unlock()
	select {
	case <-time.After(d):
	case <-ctx.Done():
		return ctx.Err()
	}
	return err
}

func (p *Provider) SetFail(key string, err error) { p.mu.Lock(); p.Fail[key] = err; p.mu.Unlock() }

type sess struct {
	p      *Provider
	s      provider.Stream
	closed atomic.Bool
}

func (s *sess) Stream() provider.Stream { return s.s }
func (s *sess) Close() error {
	if s.closed.CompareAndSwap(false, true) {
		s.p.open.Add(-1)
	}
	return nil
}
func (s *sess) SeekTo(_ context.Context, t time.Time) (provider.Stream, error) {
	s.s.StartUTC = t
	s.s.URL = fmt.Sprintf("%s@%d", s.s.Redacted, t.Unix())
	return s.s, nil
}

func (p *Provider) OpenLive(ctx context.Context, _ provider.DeviceConfig, ch provider.Channel, q provider.Quality) (provider.LiveSession, error) {
	if err := p.wait(ctx, ch); err != nil {
		return nil, err
	}
	p.open.Add(1)
	p.Opens.Add(1)
	u := fmt.Sprintf("fake://%s/%d", ch.Key, q)
	return &sess{p: p, s: provider.Stream{URL: u, Redacted: u}}, nil
}

func (p *Provider) SearchRecordings(ctx context.Context, _ provider.DeviceConfig, ch provider.Channel, from, to time.Time) ([]provider.Segment, error) {
	if err := p.wait(ctx, ch); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return provider.NormalizeSegments(append([]provider.Segment(nil), p.Segments[ch.Key]...), from, to), nil
}

func (p *Provider) OpenPlayback(ctx context.Context, _ provider.DeviceConfig, ch provider.Channel, at time.Time) (provider.PlaybackSession, error) {
	if err := p.wait(ctx, ch); err != nil {
		return nil, err
	}
	p.open.Add(1)
	p.Opens.Add(1)
	u := "fake://pb/" + ch.Key
	return &sess{p: p, s: provider.Stream{URL: fmt.Sprintf("%s@%d", u, at.Unix()), Redacted: u, StartUTC: at}}, nil
}
