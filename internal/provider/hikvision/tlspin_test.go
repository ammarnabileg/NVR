package hikvision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/ammarnabileg/nvr/internal/provider"
)

func tlsNVR(t *testing.T) (provider.DeviceConfig, string) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ISAPI/System/deviceInfo" {
			io.WriteString(w, `<DeviceInfo><model>DS-TEST</model><firmwareVersion>V1</firmwareVersion></DeviceInfo>`)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	p, _ := strconv.Atoi(port)
	sum := sha256.Sum256(srv.Certificate().Raw)
	return provider.DeviceConfig{ID: "tls", Host: host, HTTPPort: p, HTTPS: true, Username: "u", Password: "p"}, hex.EncodeToString(sum[:])
}

func TestTLSPinTrustOnFirstUse(t *testing.T) {
	cfg, fp := tlsNVR(t)
	info, _, err := New().TestConnection(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if info.TLSFingerprint != fp {
		t.Fatalf("observed %q want %q", info.TLSFingerprint, fp)
	}
	cfg.TLSPin = strings.ToUpper(fp) // case-insensitive
	if _, _, err := New().TestConnection(context.Background(), cfg); err != nil {
		t.Fatalf("matching pin rejected: %v", err)
	}
}

func TestTLSPinMismatchIsSecurityError(t *testing.T) {
	cfg, _ := tlsNVR(t)
	cfg.TLSPin = strings.Repeat("ab", 32)
	_, _, err := New().TestConnection(context.Background(), cfg)
	if provider.KindOf(err) != provider.KindSecurity {
		t.Fatalf("want security error, got %v", err)
	}
}
