// Package hikvision implements the provider contracts for Hikvision NVRs using
// ISAPI (HTTP, digest auth) for management/search and RTSP for media.
//
// Endpoints used (all from Hikvision ISAPI documentation; behaviour varies per
// firmware and MUST be verified per model — see docs/hikvision.md):
//
//	GET  /ISAPI/System/deviceInfo
//	GET  /ISAPI/System/time
//	GET  /ISAPI/ContentMgmt/InputProxy/channels
//	GET  /ISAPI/ContentMgmt/InputProxy/channels/status
//	GET  /ISAPI/ContentMgmt/StreamingProxy/channels
//	POST /ISAPI/ContentMgmt/search
//	RTSP /Streaming/Channels/<streamID>
//	RTSP /Streaming/tracks/<trackID>?starttime=YYYYMMDDTHHMMSSZ
package hikvision

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/icholy/digest"

	"github.com/ammarnabileg/nvr/internal/provider"
)

type client struct {
	base string
	http *http.Client
	seen string        // fingerprint observed in the last TLS handshake
	sem  chan struct{} // caps concurrent requests to this device
}

// errPinMismatch is returned when the device presents a different
// certificate than the pinned one.
type errPinMismatch struct{ got, want string }

func (e *errPinMismatch) Error() string {
	return fmt.Sprintf("device certificate changed: got sha256 %s, pinned %s", e.got, e.want)
}

// One client per device+credentials, shared by every call. Field incident
// (DS-9664NI-I16 V4.61.000): a fresh client per call meant a fresh digest
// handshake (an HTTP 401 first) for every request; scanning 60 cameras sent
// hundreds of 401s and the NVR started closing every connection (EOF) —
// the behaviour of its illegal-login protection. Sharing the client reuses
// the digest challenge and keep-alive connections, and a per-device
// semaphore caps concurrent ISAPI requests.
var (
	clientsMu sync.Mutex
	clients   = map[string]*client{}
)

// MaxISAPIPerDevice limits simultaneous ISAPI requests to one NVR.
const MaxISAPIPerDevice = 2

func clientKey(cfg provider.DeviceConfig) string {
	h := sha256.Sum256([]byte(cfg.Password))
	return fmt.Sprintf("%s|%d|%v|%s|%x|%s", cfg.Host, cfg.HTTPPort, cfg.HTTPS, cfg.Username, h[:8], strings.ToLower(cfg.TLSPin))
}

func newClient(cfg provider.DeviceConfig) *client {
	k := clientKey(cfg)
	clientsMu.Lock()
	defer clientsMu.Unlock()
	if c := clients[k]; c != nil {
		return c
	}
	c := buildClient(cfg)
	clients[k] = c
	return c
}

func buildClient(cfg provider.DeviceConfig) *client {
	scheme, port := "http", cfg.HTTPPort
	if cfg.HTTPS {
		scheme = "https"
	}
	if port == 0 {
		if cfg.HTTPS {
			port = 443
		} else {
			port = 80
		}
	}
	c := &client{sem: make(chan struct{}, MaxISAPIPerDevice)}
	pin := strings.ToLower(cfg.TLSPin)
	base := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		// NVRs ship self-signed certificates: chain validation is replaced by
		// pinning the leaf certificate (VerifyConnection runs on every handshake).
		TLSClientConfig: &tls.Config{
			InsecureSkipVerify: true, //nolint:gosec // see VerifyConnection
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) == 0 {
					return errors.New("no peer certificate")
				}
				sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
				fp := hex.EncodeToString(sum[:])
				c.seen = fp
				if pin != "" && fp != pin {
					return &errPinMismatch{got: fp, want: pin}
				}
				return nil
			},
		},
		MaxIdleConnsPerHost: 2,
	}
	c.base = fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(cfg.Host, fmt.Sprint(port)))
	c.http = &http.Client{
		Timeout:   90 * time.Second, // NVR record search on many HDDs can be slow; callers set tighter ctx deadlines
		Transport: &digest.Transport{Username: cfg.Username, Password: cfg.Password, Transport: base},
	}
	return c
}

// isapiStatus is the ResponseStatus body ISAPI returns on errors.
type isapiStatus struct {
	StatusCode    int    `xml:"statusCode"`
	StatusString  string `xml:"statusString"`
	SubStatusCode string `xml:"subStatusCode"`
}

// raw performs a request and returns the body bytes (classified errors).
func (c *client) raw(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	var out rawBody
	err := c.do(ctx, method, path, body, &out)
	return out.b, err
}

type rawBody struct{ b []byte }

func (c *client) do(ctx context.Context, method, path string, body []byte, out any) error {
	select {
	case c.sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-c.sem }()
	var resp *http.Response
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		var r io.Reader
		if body != nil {
			r = bytes.NewReader(body)
		}
		req, rerr := http.NewRequestWithContext(ctx, method, c.base+path, r)
		if rerr != nil {
			return rerr
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/xml")
		}
		resp, err = c.http.Do(req)
		// a keep-alive connection closed by the NVR shows up as EOF: retry
		// once on a new connection after a short pause
		if err == nil || ctx.Err() != nil || !(errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), "EOF")) {
			break
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var pm *errPinMismatch
		if errors.As(err, &pm) {
			return provider.Errorf(provider.KindSecurity, pm, "%s %s", method, path)
		}
		return provider.Errorf(provider.KindOffline, err, "%s %s", method, path)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if resp.StatusCode != http.StatusOK {
		return classify(resp.StatusCode, data, method+" "+path)
	}
	if out == nil {
		return nil
	}
	if rb, ok := out.(*rawBody); ok {
		rb.b = data
		return nil
	}
	if err := xml.Unmarshal(data, out); err != nil {
		return provider.Errorf(provider.KindUnknown, err, "decode %s", path)
	}
	return nil
}

func classify(code int, body []byte, what string) error {
	var st isapiStatus
	_ = xml.Unmarshal(body, &st)
	sub := strings.ToLower(st.SubStatusCode)
	switch {
	case code == http.StatusUnauthorized:
		return provider.Errorf(provider.KindAuth, nil, "%s: HTTP 401 (bad credentials or account locked)", what)
	case code == http.StatusForbidden || strings.Contains(sub, "privilege") || strings.Contains(sub, "permission"):
		return provider.Errorf(provider.KindPermission, nil, "%s: %d %s", what, code, st.SubStatusCode)
	case code == http.StatusNotFound || strings.Contains(sub, "notsupport") || strings.Contains(sub, "invalidoperation"):
		return provider.Errorf(provider.KindNotSupported, nil, "%s: %d %s", what, code, st.SubStatusCode)
	case code == http.StatusServiceUnavailable || strings.Contains(sub, "busy") || strings.Contains(sub, "toomany"):
		return provider.Errorf(provider.KindSessionLimit, nil, "%s: %d %s", what, code, st.SubStatusCode)
	}
	return provider.Errorf(provider.KindUnknown, nil, "%s: HTTP %d %s", what, code, st.SubStatusCode)
}

var errNoRefs = errors.New("channel has no hikvision refs")
