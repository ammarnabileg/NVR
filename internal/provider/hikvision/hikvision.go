package hikvision

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ammarnabileg/nvr/internal/provider"
)

// Channel ref keys stored in provider.Channel.Refs.
const (
	RefInputProxy   = "isapi.inputProxyID" // /ContentMgmt/InputProxy id
	RefMainStream   = "rtsp.main"          // streaming id, e.g. 101
	RefSubStream    = "rtsp.sub"           // streaming id, e.g. 102
	RefTrack        = "isapi.track"        // record track id, e.g. 101
	RefStreamSource = "streamSource"       // "device" or "derived"
	// camera details reported by the NVR (sourceInputPortDescriptor)
	RefCamIP       = "cam.ip"
	RefCamPort     = "cam.port"
	RefCamProtocol = "cam.protocol"
	RefCamModel    = "cam.model"
	RefCamSerial   = "cam.serial"
	RefCamFirmware = "cam.firmware"
	RefCamMAC      = "cam.mac"
)

type Provider struct {
	mu      sync.Mutex
	offsets map[string]offsetEntry
}

type offsetEntry struct {
	d  time.Duration
	ok bool
	at time.Time
}

// Debug, when set, receives protocol traces (never credentials).
var Debug func(string)

func New() *Provider { return &Provider{offsets: map[string]offsetEntry{}} }

func init() { provider.Register(New()) }

func (p *Provider) Vendor() string { return "hikvision" }

// ---- device ----

type deviceInfoXML struct {
	DeviceName      string `xml:"deviceName"`
	Model           string `xml:"model"`
	SerialNumber    string `xml:"serialNumber"`
	FirmwareVersion string `xml:"firmwareVersion"`
	FirmwareDate    string `xml:"firmwareReleasedDate"`
	DeviceType      string `xml:"deviceType"`
}

type timeXML struct {
	LocalTime string `xml:"localTime"`
	TimeZone  string `xml:"timeZone"`
}

func (p *Provider) TestConnection(ctx context.Context, cfg provider.DeviceConfig) (provider.DeviceInfo, provider.Capabilities, error) {
	c := newClient(cfg)
	var di deviceInfoXML
	if err := c.do(ctx, "GET", "/ISAPI/System/deviceInfo", nil, &di); err != nil {
		return provider.DeviceInfo{}, provider.Capabilities{}, err
	}
	info := provider.DeviceInfo{
		Name: di.DeviceName, Model: di.Model, Serial: di.SerialNumber,
		Firmware: strings.TrimSpace(di.FirmwareVersion + " " + di.FirmwareDate), DeviceType: di.DeviceType,
		TLSFingerprint: c.seen,
	}
	off, ok := p.detectOffset(ctx, cfg, c, true)
	info.UTCOffset = off
	_ = ok
	// Capabilities stay Unknown until exercised: we do not infer them from
	// the model string. Search permission is probed cheaply below.
	caps := provider.Capabilities{LiveView: provider.Unknown, Playback: provider.Unknown,
		RecordSearch: provider.Unknown, SubStream: provider.Unknown,
		PlaybackPause: provider.Unknown, FrameTimestamps: provider.Unsupported}
	return info, caps, nil
}

func (p *Provider) detectOffset(ctx context.Context, cfg provider.DeviceConfig, c *client, force bool) (time.Duration, bool) {
	p.mu.Lock()
	e, have := p.offsets[cfg.ID]
	p.mu.Unlock()
	if have && !force && time.Since(e.at) < 30*time.Minute {
		return e.d, e.ok
	}
	var t timeXML
	var d time.Duration
	ok := false
	if err := c.do(ctx, "GET", "/ISAPI/System/time", nil, &t); err == nil {
		d, ok = parseDeviceOffset(t.LocalTime, t.TimeZone)
	}
	p.mu.Lock()
	p.offsets[cfg.ID] = offsetEntry{d: d, ok: ok, at: time.Now()}
	p.mu.Unlock()
	return d, ok
}

func (p *Provider) clock(ctx context.Context, cfg provider.DeviceConfig, c *client) wireClock {
	if cfg.Clock.WireIsUTC || !cfg.Clock.AutoOffset {
		return clockFor(cfg, 0, false)
	}
	d, ok := p.detectOffset(ctx, cfg, c, false)
	return clockFor(cfg, d, ok)
}

// ---- channels ----

type inputProxyListXML struct {
	Channels []struct {
		ID     string `xml:"id"`
		Name   string `xml:"name"`
		Source struct {
			Protocol string `xml:"proxyProtocol"`
			IP       string `xml:"ipAddress"`
			Host     string `xml:"hostName"`
			Port     string `xml:"managePortNo"`
			SrcInput string `xml:"srcInputPort"`
			Model    string `xml:"model"`
			Serial   string `xml:"serialNumber"`
			Firmware string `xml:"firmwareVersion"`
			MAC      string `xml:"macAddress"`
		} `xml:"sourceInputPortDescriptor"`
	} `xml:"InputProxyChannel"`
}

type inputProxyStatusXML struct {
	Status []struct {
		ID     string `xml:"id"`
		Online string `xml:"online"`
		// Some firmwares report the camera's identity in the status list;
		// field names vary, so both common spellings are read.
		MAC    string `xml:"macAddress"`
		MAC2   string `xml:"sourceInputPortDescriptor>macAddress"`
		Serial string `xml:"sourceInputPortDescriptor>serialNumber"`
		// NVR's own judgement of the camera password ("risk" = weak/default).
		// Field-verified on DS-9664NI-I16 V4.61.000.
		PwStatus string `xml:"SecurityStatus>PasswordStatus"`
	} `xml:"InputProxyChannelStatus"`
}

type streamingListXML struct {
	Channels []struct {
		ID    string `xml:"id"`
		Video struct {
			Dyn   string `xml:"dynVideoInputChannelID"`
			Input string `xml:"videoInputChannelID"`
		} `xml:"Video"`
	} `xml:"StreamingChannel"`
}

func (p *Provider) Channels(ctx context.Context, cfg provider.DeviceConfig) ([]provider.Channel, bool, error) {
	c := newClient(cfg)
	var list inputProxyListXML
	if err := c.do(ctx, "GET", "/ISAPI/ContentMgmt/InputProxy/channels", nil, &list); err != nil {
		return nil, false, err
	}
	complete := true
	online := map[string]bool{}
	statusMAC, statusSerial, statusPw := map[string]string{}, map[string]string{}, map[string]string{}
	var st inputProxyStatusXML
	if err := c.do(ctx, "GET", "/ISAPI/ContentMgmt/InputProxy/channels/status", nil, &st); err == nil {
		for _, s := range st.Status {
			online[s.ID] = s.Online == "true"
			statusMAC[s.ID] = firstNonEmpty(s.MAC, s.MAC2)
			statusSerial[s.ID] = s.Serial
			statusPw[s.ID] = strings.ToLower(strings.TrimSpace(s.PwStatus))
		}
	} else if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	// streaming ids per input channel, as reported by the device
	streams := map[string][]int{}
	var sl streamingListXML
	if err := c.do(ctx, "GET", "/ISAPI/ContentMgmt/StreamingProxy/channels", nil, &sl); err == nil {
		for _, s := range sl.Channels {
			in := s.Video.Dyn
			if in == "" {
				in = s.Video.Input
			}
			id, err := strconv.Atoi(s.ID)
			if in == "" || err != nil {
				continue
			}
			streams[in] = append(streams[in], id)
		}
	} else if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	out := make([]provider.Channel, 0, len(list.Channels))
	for _, ch := range list.Channels {
		if ch.ID == "" {
			complete = false
			continue
		}
		refs := map[string]string{RefInputProxy: ch.ID}
		// Camera details as the NVR knows them (fields vary by firmware;
		// empty ones are simply omitted). Never the camera's password.
		src := ch.Source
		ip := src.IP
		if ip == "" {
			ip = src.Host
		}
		mac := NormalizeMAC(firstNonEmpty(src.MAC, statusMAC[ch.ID]))
		for k, v := range map[string]string{RefCamIP: ip, RefCamPort: src.Port, RefCamProtocol: src.Protocol,
			RefCamModel: src.Model, RefCamSerial: firstNonEmpty(src.Serial, statusSerial[ch.ID]), RefCamFirmware: src.Firmware,
			RefCamMAC: mac, provider.RefCamPasswordStatus: statusPw[ch.ID]} {
			if v = strings.TrimSpace(v); v != "" {
				refs[k] = v
			}
		}
		if ids := streams[ch.ID]; len(ids) > 0 {
			sort.Ints(ids)
			refs[RefMainStream] = strconv.Itoa(ids[0])
			if len(ids) > 1 {
				refs[RefSubStream] = strconv.Itoa(ids[1])
			}
			refs[RefStreamSource] = "device"
		} else if n, err := strconv.Atoi(ch.ID); err == nil {
			// Fallback convention <channel>01/<channel>02. Marked "derived"
			// so the field test can confirm it for this firmware.
			refs[RefMainStream] = strconv.Itoa(n*100 + 1)
			refs[RefSubStream] = strconv.Itoa(n*100 + 2)
			refs[RefStreamSource] = "derived"
		}
		refs[RefTrack] = refs[RefMainStream]
		on, known := online[ch.ID]
		out = append(out, provider.Channel{Key: "ip:" + ch.ID, Name: ch.Name, Online: !known || on, Refs: refs})
	}
	return out, complete, nil
}

// ---- live ----

type rtspSession struct{ s provider.Stream }

func (r *rtspSession) Stream() provider.Stream { return r.s }
func (r *rtspSession) Close() error            { return nil } // media engine owns the RTSP connection

func (p *Provider) rtspURL(cfg provider.DeviceConfig, path string, q url.Values) provider.Stream {
	port := cfg.RTSPPort
	if port == 0 {
		port = 554
	}
	u := url.URL{Scheme: "rtsp", Host: net.JoinHostPort(cfg.Host, strconv.Itoa(port)), Path: path, RawQuery: q.Encode()}
	red := u.String()
	u.User = url.UserPassword(cfg.Username, cfg.Password)
	return provider.Stream{URL: u.String(), Redacted: red, Options: map[string]string{"rtsp-transport": "tcp"}}
}

func (p *Provider) OpenLive(ctx context.Context, cfg provider.DeviceConfig, ch provider.Channel, q provider.Quality) (provider.LiveSession, error) {
	id := ch.Refs[RefSubStream]
	if q == provider.MainStream || id == "" {
		id = ch.Refs[RefMainStream]
	}
	if id == "" {
		return nil, provider.Errorf(provider.KindNotSupported, errNoRefs, "channel %s", ch.Key)
	}
	return &rtspSession{s: p.rtspURL(cfg, "/Streaming/Channels/"+id, nil)}, nil
}

// ---- playback ----

type searchResultXML struct {
	Status     string `xml:"responseStatusStrg"`
	NumMatches int    `xml:"numOfMatches"`
	Items      []struct {
		Start string `xml:"timeSpan>startTime"`
		End   string `xml:"timeSpan>endTime"`
		URI   string `xml:"mediaSegmentDescriptor>playbackURI"`
	} `xml:"matchList>searchMatchItem"`
}

const searchPage = 40

func (p *Provider) SearchRecordings(ctx context.Context, cfg provider.DeviceConfig, ch provider.Channel, from, to time.Time) ([]provider.Segment, error) {
	track := ch.Refs[RefTrack]
	if track == "" {
		return nil, provider.Errorf(provider.KindNotSupported, errNoRefs, "channel %s", ch.Key)
	}
	c := newClient(cfg)
	clk := p.clock(ctx, cfg, c)
	sid := newUUID()
	var segs []provider.Segment
	meta := `<metadataList><metadataDescriptor>//recordType.meta.std-cgi.com</metadataDescriptor></metadataList>`
	for pos := 0; ; {
		body := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<CMSearchDescription><searchID>%s</searchID><trackList><trackID>%s</trackID></trackList>
<timeSpanList><timeSpan><startTime>%s</startTime><endTime>%s</endTime></timeSpan></timeSpanList>
<maxResults>%d</maxResults><searchResultPostion>%d</searchResultPostion>
%s
</CMSearchDescription>`, sid, xmlEsc(track), clk.isapi(from), clk.isapi(to), searchPage, pos, meta)
		if Debug != nil {
			Debug("search request:\n" + body)
		}
		var res searchResultXML
		if err := c.do(ctx, "POST", "/ISAPI/ContentMgmt/search", []byte(body), &res); err != nil {
			// Some firmwares stall or reject the recordType metadata filter:
			// retry once without it before giving up.
			if meta != "" && ctx.Err() == nil && pos == 0 {
				meta = ""
				continue
			}
			return nil, err
		}
		for _, it := range res.Items {
			s, err1 := clk.parse(it.Start)
			e, err2 := clk.parse(it.End)
			if err1 != nil || err2 != nil || !e.After(s) {
				continue
			}
			segs = append(segs, provider.Segment{Start: s, End: e})
		}
		pos += len(res.Items)
		if !strings.EqualFold(res.Status, "MORE") || len(res.Items) == 0 || pos > 10000 {
			break
		}
	}
	return provider.NormalizeSegments(segs, from, to), nil
}

type playback struct {
	p   *Provider
	cfg provider.DeviceConfig
	ch  provider.Channel
	cur provider.Stream
}

func (p *Provider) OpenPlayback(ctx context.Context, cfg provider.DeviceConfig, ch provider.Channel, at time.Time) (provider.PlaybackSession, error) {
	if ch.Refs[RefTrack] == "" {
		return nil, provider.Errorf(provider.KindNotSupported, errNoRefs, "channel %s", ch.Key)
	}
	pb := &playback{p: p, cfg: cfg, ch: ch}
	s, err := pb.SeekTo(ctx, at)
	if err != nil {
		return nil, err
	}
	pb.cur = s
	return pb, nil
}

func (b *playback) Stream() provider.Stream { return b.cur }

// SeekTo reopens the track at a new starttime (RTSP Range-based seeking on
// Hikvision tracks is firmware-dependent; reopening is the portable path).
func (b *playback) SeekTo(ctx context.Context, t time.Time) (provider.Stream, error) {
	clk := b.p.clock(ctx, b.cfg, newClient(b.cfg))
	q := url.Values{}
	q.Set("starttime", clk.rtsp(t))
	track := b.ch.Refs[RefTrack]
	if b.ch.Refs[provider.RefPlaybackQuality] == "sub" && b.ch.Refs[RefSubStream] != "" {
		// sub-stream recording track (e.g. 102); exists only with dual-stream recording
		track = b.ch.Refs[RefSubStream]
	}
	s := b.p.rtspURL(b.cfg, "/Streaming/tracks/"+track, q)
	s.StartUTC = t.UTC()
	b.cur = s
	return s, nil
}

func (b *playback) Close() error { return nil }

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	h := hex.EncodeToString(b[:])
	return strings.ToUpper(h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:])
}

func xmlEsc(s string) string {
	var sb strings.Builder
	_ = xml.EscapeText(&sb, []byte(s))
	return sb.String()
}
