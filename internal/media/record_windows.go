//go:build windows

package media

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/ammarnabileg/nvr/internal/provider"
)

// ErrClipShort: the recording ended (gap / end of footage) before the
// requested duration. The file holds what was received.
var ErrClipShort = errors.New("recording ended before the requested duration")

// RecordClip saves dur of the stream to out WITHOUT re-encoding (the NVR's
// own H.264/H.265 packets are remuxed into the container chosen by the file
// extension, .mp4). It uses a separate headless player: no window, no sound
// output, no decoding of frames for display. NVR playback streams arrive at
// about real time, so a 10-minute clip takes about 10 minutes.
func RecordClip(ctx context.Context, s provider.Stream, out string, dur time.Duration, progress func(done time.Duration)) error {
	if err := Available(); err != nil {
		return err
	}
	h, _, _ := pCreate.Call()
	if h == 0 {
		return errors.New("mpv_create failed")
	}
	m := &mpv{h: h}
	defer m.destroy()
	lav := "rtsp_transport=tcp"
	if t := s.Options["rtsp-transport"]; t != "" {
		lav = "rtsp_transport=" + t
	}
	for _, o := range [][2]string{
		{"vo", "null"}, {"ao", "null"}, {"aid", "auto"}, {"vid", "auto"},
		{"hwdec", "no"}, {"idle", "yes"}, {"keep-open", "no"},
		{"terminal", "no"}, {"msg-level", "all=error,ffmpeg=fatal"},
		{"untimed", "yes"}, // do not wait in real time if the NVR sends faster
		{"cache", "yes"}, {"cache-on-disk", "no"}, {"demuxer-max-bytes", "64MiB"},
		{"network-timeout", "15"}, {"demuxer-lavf-o", lav},
		{"stream-record", out},
	} {
		if err := m.setOpt(o[0], o[1]); err != nil {
			return err
		}
	}
	if r, _, _ := pInitialize.Call(h); int32(r) < 0 {
		return fmt.Errorf("mpv_initialize: %s", errStr(int32(r)))
	}
	if err := m.command("loadfile", s.URL, "replace"); err != nil { // URL has credentials: never logged
		return err
	}
	started := false
	deadline := time.Now().Add(45 * time.Second) // first frame must arrive by then
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	finish := func() { _ = m.setProp("stream-record", ""); _ = m.command("stop") } // closes the file properly
	for {
		select {
		case <-ctx.Done():
			finish()
			return ctx.Err()
		case <-tick.C:
		}
		pos, perr := strconv.ParseFloat(m.prop("time-pos"), 64)
		idle := m.prop("idle-active") == "yes"
		if perr == nil && pos > 0 {
			started = true
			done := time.Duration(pos * float64(time.Second))
			if progress != nil {
				progress(min(done, dur))
			}
			if done >= dur {
				finish()
				return nil
			}
		}
		if started && idle {
			finish()
			return ErrClipShort
		}
		if !started && (idle && time.Now().After(deadline.Add(-40*time.Second)) || time.Now().After(deadline)) {
			finish()
			_ = os.Remove(out)
			return provider.Errorf(provider.KindNoRecording, nil, "no video received")
		}
	}
}
