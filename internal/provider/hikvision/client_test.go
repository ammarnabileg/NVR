package hikvision

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ammarnabileg/nvr/internal/provider"
)

// Regression for the field EOF storm: many calls must reuse one digest
// challenge and never exceed MaxISAPIPerDevice concurrent requests.
func TestSharedClientReusesDigestAndCapsConcurrency(t *testing.T) {
	var challenges, inflight, peak int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Digest ") {
			atomic.AddInt64(&challenges, 1)
			w.Header().Set("WWW-Authenticate", `Digest realm="IP Camera", qop="auth", nonce="abc123", opaque="", algorithm="MD5"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		n := atomic.AddInt64(&inflight, 1)
		for {
			p := atomic.LoadInt64(&peak)
			if n <= p || atomic.CompareAndSwapInt64(&peak, p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		atomic.AddInt64(&inflight, -1)
		io.WriteString(w, `<Time><localTime>2026-01-01T10:00:00+03:00</localTime></Time>`)
	}))
	defer srv.Close()
	host, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	pn, _ := strconv.Atoi(port)
	cfg := provider.DeviceConfig{Host: host, HTTPPort: pn, Username: "u", Password: "p"}
	var wg sync.WaitGroup
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var tx timeXML
			if err := newClient(cfg).do(context.Background(), "GET", "/ISAPI/System/time", nil, &tx); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if peak > MaxISAPIPerDevice {
		t.Fatalf("concurrency %d > %d", peak, MaxISAPIPerDevice)
	}
	if challenges > MaxISAPIPerDevice+1 { // at most one per first request on each connection
		t.Fatalf("%d digest challenges for 30 requests: challenge not reused", challenges)
	}
}
