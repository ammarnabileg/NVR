package events

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/ammarnabileg/nvr/internal/store"
)

func newStore(t *testing.T) *Store {
	db, err := store.Open(filepath.Join(t.TempDir(), "e.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return NewStore(db)
}

func TestCoalesceSeverityAndWorkflow(t *testing.T) {
	s := newStore(t)
	base := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	add := func(typ, ch string, d time.Duration) (int64, bool) {
		id, isNew, err := s.Add(Event{TS: base.Add(d).Format(time.RFC3339), DeviceID: "d1", DeviceName: "NVR1", Channel: ch, Type: typ})
		if err != nil {
			t.Fatal(err)
		}
		return id, isNew
	}
	id1, n1 := add("vmd", "3", 0)
	_, n2 := add("vmd", "3", 20*time.Second) // same → merged
	_, n3 := add("vmd", "3", 2*time.Minute)  // after window → new row
	_, n4 := add("vmd", "4", 21*time.Second) // other channel → new
	idLoss, _ := add("videoloss", "4", 25*time.Second)
	if !n1 || n2 || !n3 || !n4 {
		t.Fatal(n1, n2, n3, n4)
	}
	es, total, err := s.Query(Filter{HideMotion: true})
	if err != nil || total != 1 || es[0].ID != idLoss || es[0].Severity != Critical {
		t.Fatalf("%+v %d %v", es, total, err)
	}
	all, _, _ := s.Query(Filter{})
	for _, e := range all {
		if e.ID == id1 && (e.Count != 2 || e.Severity != Info) {
			t.Fatalf("coalesced row wrong: %+v", e)
		}
	}
	if err := s.Update(idLoss, "op1", "progress", "op1", "checking cable"); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(idLoss, "op1", "closed", "", ""); err != nil {
		t.Fatal(err)
	}
	es, _, _ = s.Query(Filter{Status: "closed"})
	if len(es) != 1 || es[0].Assignee != "op1" || len(es[0].Notes) != 2 {
		t.Fatalf("%+v", es)
	}
	m, hist, _ := s.Stats(base)
	if m["total"] != 4 || m["critical"] != 1 || hist[0][0] != 1 || m["openAll"] != 0 {
		t.Fatalf("%v %v", m, hist[0])
	}
	if err := s.Update(idLoss, "x", "bogus", "", ""); err == nil {
		t.Fatal("bad status accepted")
	}
}
