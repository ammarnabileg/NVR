// Command nvrprobe exercises the Hikvision connector without the GUI, for the
// Phase-1 field test (works on Windows and Linux). The password is read from
// the NVR_PASSWORD environment variable or from stdin; it is never printed.
//
//	nvrprobe -host 10.0.0.5 -user viewer info
//	nvrprobe -host 10.0.0.5 -user viewer channels
//	nvrprobe -host 10.0.0.5 -user viewer -channel ip:1 search -from "2026-11-27 23:00" -to "2026-11-28 01:00"
//	nvrprobe -host 10.0.0.5 -user viewer -channel ip:1 urls -at "2026-11-28 10:15"
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/ammarnabileg/nvr/internal/provider"
	"github.com/ammarnabileg/nvr/internal/provider/hikvision"
)

func main() {
	host := flag.String("host", "", "NVR IP/hostname")
	user := flag.String("user", "", "account with Live View + Remote Playback")
	httpPort := flag.Int("http", 80, "ISAPI HTTP port")
	rtspPort := flag.Int("rtsp", 554, "RTSP port")
	https := flag.Bool("https", false, "use HTTPS for ISAPI")
	offset := flag.Int("offset", 0, "manual device UTC offset in minutes (used if -auto=false)")
	auto := flag.Bool("auto", true, "detect device UTC offset from /ISAPI/System/time")
	wireUTC := flag.Bool("wire-utc", false, "device timestamps are real UTC")
	verbose := flag.Bool("v", false, "print ISAPI request bodies (no credentials)")
	timeout := flag.Duration("timeout", 120*time.Second, "overall timeout")
	chKey := flag.String("channel", "ip:1", "channel key from 'channels'")
	flag.Parse()
	if *host == "" || *user == "" || flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: nvrprobe -host H -user U [flags] info|channels|search|urls [-from T -to T | -at T]")
		os.Exit(2)
	}
	pw := os.Getenv("NVR_PASSWORD")
	if pw == "" {
		fmt.Fprint(os.Stderr, "password (hidden): ")
		if b, err := term.ReadPassword(int(os.Stdin.Fd())); err == nil {
			pw = string(b)
			fmt.Fprintln(os.Stderr)
		} else { // not a terminal (piped input)
			pw, _ = bufio.NewReader(os.Stdin).ReadString('\n')
			pw = strings.TrimRight(pw, "\r\n")
		}
	}
	if *verbose {
		hikvision.Debug = func(s string) { fmt.Fprintln(os.Stderr, s) }
	}
	cfg := provider.DeviceConfig{ID: *host, Vendor: "hikvision", Host: *host, HTTPPort: *httpPort, RTSPPort: *rtspPort,
		HTTPS: *https, Username: *user, Password: pw,
		Clock: provider.ClockConfig{AutoOffset: *auto, FixedOffset: time.Duration(*offset) * time.Minute, WireIsUTC: *wireUTC}}
	p := hikvision.New()
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	sub := flag.NewFlagSet(flag.Arg(0), flag.ExitOnError)
	from := sub.String("from", "", "local time YYYY-MM-DD HH:MM")
	to := sub.String("to", "", "local time YYYY-MM-DD HH:MM")
	at := sub.String("at", "", "local time YYYY-MM-DD HH:MM[:SS]")
	_ = sub.Parse(flag.Args()[1:])

	findCh := func() provider.Channel {
		chs, _, err := p.Channels(ctx, cfg)
		check(err)
		for _, c := range chs {
			if c.Key == *chKey {
				return c
			}
		}
		check(fmt.Errorf("channel %s not found", *chKey))
		return provider.Channel{}
	}

	switch flag.Arg(0) {
	case "info":
		info, caps, err := p.TestConnection(ctx, cfg)
		check(err)
		fmt.Printf("name=%s\nmodel=%s\nserial=%s\nfirmware=%s\ntype=%s\ndevice_utc_offset=%s\ncaps=%+v\n",
			info.Name, info.Model, info.Serial, info.Firmware, info.DeviceType, info.UTCOffset, caps)
	case "channels":
		chs, complete, err := p.Channels(ctx, cfg)
		check(err)
		fmt.Printf("complete=%v count=%d\n", complete, len(chs))
		for _, c := range chs {
			fmt.Printf("%-8s online=%-5v main=%-5s sub=%-5s track=%-5s source=%-7s ip=%-15s name=%s\n", c.Key, c.Online,
				c.Refs[hikvision.RefMainStream], c.Refs[hikvision.RefSubStream], c.Refs[hikvision.RefTrack], c.Refs[hikvision.RefStreamSource],
				c.Refs[hikvision.RefCamIP], c.Name)
		}
	case "search":
		f, t := parseLocal(*from), parseLocal(*to)
		segs, err := p.SearchRecordings(ctx, cfg, findCh(), f, t)
		check(err)
		fmt.Printf("%d segments (local time, merged gaps < %s)\n", len(segs), provider.MergeGap)
		for _, s := range segs {
			fmt.Printf("  %s -> %s  (%s)\n", s.Start.Local().Format("2006-01-02 15:04:05"), s.End.Local().Format("2006-01-02 15:04:05"), s.End.Sub(s.Start).Round(time.Second))
		}
	case "rec":
		st := p.RecordingStatus(ctx, cfg, findCh(), time.Now())
		fmt.Printf("state=%s lastEnd=%s err=%v\n", st.State, st.LastEnd.Local().Format("15:04:05"), st.Err)
	case "raw": // dump what the NVR reports about its channels (passwords scrubbed)
		for _, path := range []string{"/ISAPI/ContentMgmt/InputProxy/channels", "/ISAPI/ContentMgmt/InputProxy/channels/status"} {
			b, err := hikvision.RawGET(ctx, cfg, path)
			fmt.Printf("===== %s (err=%v)\n%s\n", path, err, b)
		}
	case "health": // device health + one camera's 24h / retention
		dh := p.DeviceHealth(ctx, cfg)
		fmt.Printf("reachable=%v err=%v model=%s firmware=%s firmwareDate=%s clockKnown=%v clockDrift=%s https=%v adminUser=%v\n",
			dh.Reachable, dh.Err, dh.Model, dh.Firmware, dh.FirmwareDate.Format("2006-01-02"), dh.ClockKnown, dh.ClockDrift, dh.HTTPS, dh.DefaultAdminUser)
		for _, d := range dh.Disks {
			fmt.Printf("  disk %s status=%s capacityMB=%d freeMB=%d\n", d.Name, d.Status, d.CapacityMB, d.FreeMB)
		}
		ch := p.CameraHealth(ctx, cfg, findCh(), time.Now())
		fmt.Printf("camera %s: checked=%v recorded24h=%s lastEnd=%s oldest=%s retentionDays=%.1f err=%v\n", *chKey, ch.Checked, ch.Recorded24h.Round(time.Minute),
			ch.LastEnd.Local().Format("2006-01-02 15:04"), ch.Oldest.Local().Format("2006-01-02 15:04"), time.Since(ch.Oldest).Hours()/24, ch.Err)
	case "sched": // read-only: recording schedule of one channel
		sc, err := p.RecordingSchedule(ctx, cfg, findCh())
		check(err)
		en := "?"
		if sc.Enabled != nil {
			en = fmt.Sprint(*sc.Enabled)
		}
		fmt.Printf("mode=%s deviceModes=%v enabled=%s blocks=%d\n", sc.Mode, sc.Modes, en, sc.Blocks)
		if *verbose {
			fmt.Println(sc.Raw)
		}
	case "events": // listen to the device event stream for -timeout and print every event
		ch := make(chan provider.DeviceEvent, 16)
		go func() {
			for e := range ch {
				fmt.Printf("%s type=%s active=%v channel=%s detail=%q\n", e.Time.Local().Format("15:04:05"), e.Type, e.Active, e.Channel, e.Detail)
			}
		}()
		fmt.Fprintln(os.Stderr, "listening… trigger motion / line crossing in front of a camera; stops at -timeout")
		t0 := time.Now()
		err := p.Events(ctx, cfg, ch)
		fmt.Printf("stream ended after %s: %v\n", time.Since(t0).Round(100*time.Millisecond), err)
	case "recdiag":
		for _, c := range p.DiagnoseRecording(ctx, cfg, findCh()) {
			fmt.Printf("[%s] %-14s %s\n", strings.ToUpper(string(c.Status)), c.ID, c.Detail)
			if c.Raw != "" && *verbose {
				fmt.Println(c.Raw)
			}
		}
	case "urls":
		ch := findCh()
		l, err := p.OpenLive(ctx, cfg, ch, provider.SubStream)
		check(err)
		m, _ := p.OpenLive(ctx, cfg, ch, provider.MainStream)
		fmt.Println("live sub :", l.Stream().Redacted)
		fmt.Println("live main:", m.Stream().Redacted)
		if *at != "" {
			pb, err := p.OpenPlayback(ctx, cfg, ch, parseLocal(*at))
			check(err)
			fmt.Println("playback :", pb.Stream().Redacted)
		}
		fmt.Println("\nCheck with mpv by inserting your credentials yourself, e.g.:")
		fmt.Println(`  mpv --rtsp-transport=tcp --hwdec=auto-safe "rtsp://USER:PASS@HOST:554/..."`)
	default:
		check(fmt.Errorf("unknown command %q", flag.Arg(0)))
	}
}

func parseLocal(s string) time.Time {
	for _, f := range []string{"2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(f, s, time.Local); err == nil {
			return t.UTC()
		}
	}
	check(fmt.Errorf("bad time %q (want YYYY-MM-DD HH:MM)", s))
	return time.Time{}
}

func check(err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "error [%s]: %v\n", provider.KindOf(err), err)
		os.Exit(1)
	}
}
