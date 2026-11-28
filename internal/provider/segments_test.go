package provider

import (
	"testing"
	"time"
)

func tm(s string) time.Time { t, _ := time.Parse(time.RFC3339, s); return t }

func TestNormalizeMergesAndClips(t *testing.T) {
	in := []Segment{
		{Start: tm("2026-01-01T23:50:00Z"), End: tm("2026-01-02T00:10:00Z")},
		{Start: tm("2026-01-01T23:30:00Z"), End: tm("2026-01-01T23:50:00.5Z")}, // sub-second split
		{Start: tm("2026-01-02T01:00:00Z"), End: tm("2026-01-02T02:00:00Z")},
	}
	out := NormalizeSegments(in, tm("2026-01-01T23:40:00Z"), tm("2026-01-02T01:30:00Z"))
	if len(out) != 2 {
		t.Fatalf("want 2 segments, got %v", out)
	}
	if !out[0].Start.Equal(tm("2026-01-01T23:40:00Z")) || !out[0].End.Equal(tm("2026-01-02T00:10:00Z")) {
		t.Fatalf("midnight segment wrong: %v", out[0])
	}
	if !out[1].End.Equal(tm("2026-01-02T01:30:00Z")) {
		t.Fatalf("clip wrong: %v", out[1])
	}
}

func TestLocate(t *testing.T) {
	segs := []Segment{{Start: tm("2026-01-01T10:17:00Z"), End: tm("2026-01-01T11:00:00Z")}}
	in, next := Locate(segs, tm("2026-01-01T10:15:00Z"))
	if in || !next.Equal(tm("2026-01-01T10:17:00Z")) {
		t.Fatalf("gap: in=%v next=%v", in, next)
	}
	if in, _ := Locate(segs, tm("2026-01-01T10:17:00Z")); !in {
		t.Fatal("start must be inside")
	}
	if in, next := Locate(segs, tm("2026-01-01T11:00:00Z")); in || !next.IsZero() {
		t.Fatal("end is exclusive and nothing follows")
	}
}
