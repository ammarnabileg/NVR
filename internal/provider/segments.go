package provider

import (
	"sort"
	"time"
)

// MergeGap: segments closer than this are treated as continuous (NVR files
// are commonly split with sub-second gaps).
const MergeGap = time.Second

// NormalizeSegments clips to [from,to), sorts and merges overlaps/near-adjacent spans.
func NormalizeSegments(in []Segment, from, to time.Time) []Segment {
	var segs []Segment
	for _, s := range in {
		if !from.IsZero() && s.Start.Before(from) {
			s.Start = from
		}
		if !to.IsZero() && s.End.After(to) {
			s.End = to
		}
		if s.End.After(s.Start) {
			segs = append(segs, s)
		}
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].Start.Before(segs[j].Start) })
	out := segs[:0]
	for _, s := range segs {
		if n := len(out); n > 0 && !s.Start.After(out[n-1].End.Add(MergeGap)) {
			if s.End.After(out[n-1].End) {
				out[n-1].End = s.End
			}
			continue
		}
		out = append(out, s)
	}
	return out
}

// Locate reports whether t is inside a recorded segment, and otherwise the
// start of the next segment after t (zero if none). segs must be normalized.
func Locate(segs []Segment, t time.Time) (inside bool, next time.Time) {
	i := sort.Search(len(segs), func(i int) bool { return segs[i].End.After(t) })
	if i == len(segs) {
		return false, time.Time{}
	}
	if !segs[i].Start.After(t) {
		return true, time.Time{}
	}
	return false, segs[i].Start
}
