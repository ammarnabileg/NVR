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
	"crypto/tls"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/icholy/digest"

	"github.com/ammarnabileg/nvr/internal/provider"
)

type client struct {
	base string
	http *http.Client
}

func newClient(cfg provider.DeviceConfig) *client {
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
	base := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		// NVRs ship self-signed certificates. Pinning is a TODO for production.
		TLSClientConfig:     &tls.Config{InsecureSkipVerify: cfg.HTTPS}, //nolint:gosec
		MaxIdleConnsPerHost: 2,
	}
	return &client{
		base: fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(cfg.Host, fmt.Sprint(port))),
		http: &http.Client{
			Timeout:   90 * time.Second, // NVR record search on many HDDs can be slow; callers set tighter ctx deadlines
			Transport: &digest.Transport{Username: cfg.Username, Password: cfg.Password, Transport: base},
		},
	}
}

// isapiStatus is the ResponseStatus body ISAPI returns on errors.
type isapiStatus struct {
	StatusCode    int    `xml:"statusCode"`
	StatusString  string `xml:"statusString"`
	SubStatusCode string `xml:"subStatusCode"`
}

func (c *client) do(ctx context.Context, method, path string, body []byte, out any) error {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/xml")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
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
