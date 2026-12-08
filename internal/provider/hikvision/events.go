package hikvision

import (
	"bufio"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/icholy/digest"

	"github.com/ammarnabileg/nvr/internal/provider"
)

// Event stream: GET /ISAPI/Event/notification/alertStream, a never-ending
// multipart/mixed response; each XML part is an EventNotificationAlert.
// Layout from the ISAPI documentation — to be verified with
// `nvrprobe events` on the field firmware. Image/JSON parts are skipped.
// The NVR only sends events whose linkage includes "Notify Surveillance
// Center".

type alertXML struct {
	ChannelID    string `xml:"channelID"`
	DynChannelID string `xml:"dynChannelID"`
	DateTime     string `xml:"dateTime"`
	EventType    string `xml:"eventType"`
	EventState   string `xml:"eventState"`
	Description  string `xml:"eventDescription"`
	ActivePosts  int    `xml:"activePostCount"`
	Target       string `xml:"DetectionRegionList>DetectionRegionEntry>detectionTarget"`
}

// Events streams device events until ctx ends or the connection drops.
func (p *Provider) Events(ctx context.Context, cfg provider.DeviceConfig, out chan<- provider.DeviceEvent) error {
	c := newClient(cfg) // for base URL + TLS settings
	// streaming request: no overall timeout, own connection (not counted in
	// the per-device semaphore, it is held open permanently)
	tr := c.http.Transport.(*digest.Transport)
	hc := &http.Client{Transport: &digest.Transport{Username: tr.Username, Password: tr.Password, Transport: tr.Transport}}
	req, err := http.NewRequestWithContext(ctx, "GET", c.base+"/ISAPI/Event/notification/alertStream", nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return provider.Errorf(provider.KindOffline, err, "alertStream")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if Debug != nil { // realm/qop/algorithm and the device's lock status: no secrets
			Debug(fmt.Sprintf("alertStream HTTP %d\nWWW-Authenticate: %q\n%s", resp.StatusCode, resp.Header.Values("WWW-Authenticate"), b))
		}
		return classify(resp.StatusCode, b, "GET alertStream")
	}
	clk := p.clock(ctx, cfg, c)
	var body io.Reader = resp.Body
	if Debug != nil { // -v: show headers and the first 8 KB exactly as received
		h := resp.Header
		Debug(fmt.Sprintf("alertStream connected: proto=%s Content-Type=%q Content-Length=%q Transfer-Encoding=%v Connection=%q Server=%q",
			resp.Proto, h.Get("Content-Type"), h.Get("Content-Length"), resp.TransferEncoding, h.Get("Connection"), h.Get("Server")))
		body = io.TeeReader(resp.Body, &debugDump{left: 8192, t0: time.Now()})
	}
	return readAlertStream(resp.Header.Get("Content-Type"), body, clk, func(e provider.DeviceEvent) {
		select {
		case out <- e:
		case <-ctx.Done():
		}
	})
}

// readAlertStream parses the multipart stream; tolerant of firmwares that
// send bare concatenated XML documents instead of proper parts.
func readAlertStream(contentType string, body io.Reader, clk wireClock, emit func(provider.DeviceEvent)) error {
	_, params, _ := mime.ParseMediaType(contentType)
	br := bufio.NewReaderSize(body, 64<<10)
	if bd := params["boundary"]; bd != "" {
		// Own part reader: each part is delivered as soon as its
		// Content-Length bytes arrive. mime/multipart waits for the NEXT
		// boundary, which on a live stream delays every event until the
		// following one, and loses the last part when the NVR closes the
		// connection without a closing boundary (seen on DS-9664NI-I16).
		return readParts(br, "--"+bd, clk, emit)
	}
	return scanAlerts(br, clk, emit)
}

func readParts(br *bufio.Reader, delim string, clk wireClock, emit func(provider.DeviceEvent)) error {
	eof := func(err error) error {
		if errors.Is(err, io.EOF) {
			return io.ErrUnexpectedEOF // stream must not end
		}
		return err
	}
	for {
		// find the delimiter line
		line, err := br.ReadString('\n')
		if err != nil {
			return eof(err)
		}
		if !strings.HasPrefix(strings.TrimSpace(line), delim) {
			continue
		}
		// part headers
		var ct string
		n := -1
		for {
			h, err := br.ReadString('\n')
			if err != nil {
				return eof(err)
			}
			h = strings.TrimSpace(h)
			if h == "" {
				break
			}
			k, v, _ := strings.Cut(h, ":")
			switch strings.ToLower(strings.TrimSpace(k)) {
			case "content-type":
				ct = strings.TrimSpace(v)
			case "content-length":
				n, _ = strconv.Atoi(strings.TrimSpace(v))
			}
		}
		var data []byte
		if n >= 0 && n <= 8<<20 {
			data = make([]byte, n)
			if _, err := io.ReadFull(br, data); err != nil {
				return eof(err)
			}
		} else { // no length: read up to the next delimiter line
			var sb strings.Builder
			for {
				pk, err := br.Peek(len(delim))
				if err == nil && string(pk) == delim {
					break
				}
				l, err := br.ReadString('\n')
				sb.WriteString(l)
				if err != nil {
					if e, ok := parseAlert([]byte(sb.String()), clk); ok {
						emit(e)
					}
					return eof(err)
				}
				if sb.Len() > 8<<20 {
					break
				}
			}
			data = []byte(sb.String())
		}
		if ct != "" && !strings.Contains(ct, "xml") {
			continue // pictures / JSON
		}
		if e, ok := parseAlert(data, clk); ok {
			emit(e)
		}
	}
}

// scanAlerts: firmwares that send bare concatenated XML documents.
func scanAlerts(br *bufio.Reader, clk wireClock, emit func(provider.DeviceEvent)) error {
	var buf strings.Builder
	for {
		line, err := br.ReadString('\n')
		buf.WriteString(line)
		if i := strings.Index(buf.String(), "</EventNotificationAlert>"); i >= 0 {
			s := buf.String()
			start := strings.Index(s, "<EventNotificationAlert")
			if start >= 0 {
				if e, ok := parseAlert([]byte(s[start:i+len("</EventNotificationAlert>")]), clk); ok {
					emit(e)
				}
			}
			rest := s[i+len("</EventNotificationAlert>"):]
			buf.Reset()
			buf.WriteString(rest)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return io.ErrUnexpectedEOF
			}
			return err
		}
	}
}

func parseAlert(data []byte, clk wireClock) (provider.DeviceEvent, bool) {
	var a alertXML
	if err := xml.Unmarshal(data, &a); err != nil || a.EventType == "" {
		return provider.DeviceEvent{}, false
	}
	t, err := clk.parse(a.DateTime)
	if err != nil {
		t = time.Now().UTC()
	}
	ch := a.DynChannelID
	if ch == "" {
		ch = a.ChannelID
	}
	return provider.DeviceEvent{
		Time:    t,
		Type:    strings.ToLower(a.EventType),
		Active:  !strings.EqualFold(a.EventState, "inactive"),
		Channel: ch,
		Detail:  strings.TrimSpace(a.Description + targetSuffix(a.Target)),
	}, true
}

func targetSuffix(t string) string {
	if t == "" {
		return ""
	}
	return " (" + t + ")"
}

// ChannelKeyForEvent maps an event channel number to the catalog key.
func ChannelKeyForEvent(ch string) string {
	if n, err := strconv.Atoi(ch); err == nil && n > 0 {
		return fmt.Sprintf("ip:%d", n)
	}
	return ""
}

var _ provider.EventSource = (*Provider)(nil)

type debugDump struct {
	left int
	t0   time.Time
}

func (d *debugDump) Write(b []byte) (int, error) {
	if d.left > 0 {
		n := min(len(b), d.left)
		d.left -= n
		Debug(fmt.Sprintf("--- +%s raw %d bytes ---\n%s", time.Since(d.t0).Round(time.Millisecond), n, scrub(b[:n])))
	}
	return len(b), nil
}
