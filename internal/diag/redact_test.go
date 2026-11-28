package diag

import "testing"

func TestRedact(t *testing.T) {
	got := Redact("open rtsp://admin:p@ss:w0rd@10.0.0.1:554/Streaming/Channels/101 failed")
	if got != "open rtsp://***@10.0.0.1:554/Streaming/Channels/101 failed" {
		t.Fatal(got)
	}
}
