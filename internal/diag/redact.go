package diag

import (
	"io"
	"regexp"
)

var userinfo = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)[^/\s]+@`)

// Redact removes credentials embedded in URLs (rtsp://user:pass@host).
func Redact(s string) string { return userinfo.ReplaceAllString(s, "${1}***@") }

// RedactingWriter wraps a log sink so no credential-bearing URL is written.
type RedactingWriter struct{ W io.Writer }

func (r RedactingWriter) Write(p []byte) (int, error) {
	_, err := r.W.Write([]byte(Redact(string(p))))
	return len(p), err
}
