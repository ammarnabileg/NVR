package auth

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/ammarnabileg/nvr/internal/store"
)

func newSvc(t *testing.T) *Service {
	db, err := store.Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return New(db)
}

func TestCreateLoginAndPermissions(t *testing.T) {
	s := newSvc(t)
	if ok, _ := s.HasUsers(); ok {
		t.Fatal("fresh db has users")
	}
	if _, err := s.Create("admin", "short", Admin); !errors.Is(err, ErrWeak) {
		t.Fatal("weak password accepted")
	}
	a, err := s.Create("admin", "correct-horse", Admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("ADMIN", "another-pass", Viewer); !errors.Is(err, ErrUserExists) {
		t.Fatalf("case-insensitive duplicate: %v", err)
	}
	u, err := s.Login("Admin", "correct-horse")
	if err != nil || u.ID != a.ID {
		t.Fatal(u, err)
	}
	v, _ := s.Create("op1", "operator-pass", Viewer)
	if v.Role.Can(PermPlayback) || !v.Role.Can(PermLive) || Operator.Can(PermDevices) || !Admin.Can(PermUsers) {
		t.Fatal("role permissions wrong")
	}
	_ = s.Update(v.ID, Viewer, true)
	if _, err := s.Login("op1", "operator-pass"); !errors.Is(err, ErrBadLogin) {
		t.Fatal("disabled user could log in")
	}
	if e, _ := s.AuditList(10, ""); len(e) < 2 {
		t.Fatalf("audit missing: %v", e)
	}
}

func TestLockoutAfterRepeatedFailures(t *testing.T) {
	s := newSvc(t)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	s.Create("admin", "correct-horse", Admin)
	for i := 0; i < maxFailures; i++ {
		s.Login("admin", "wrong")
	}
	if _, err := s.Login("admin", "correct-horse"); !errors.Is(err, ErrLocked) {
		t.Fatalf("not locked: %v", err)
	}
	now = now.Add(lockFor + time.Second)
	if _, err := s.Login("admin", "correct-horse"); err != nil {
		t.Fatalf("lock did not expire: %v", err)
	}
}

func TestLastAdminProtected(t *testing.T) {
	s := newSvc(t)
	a, _ := s.Create("admin", "correct-horse", Admin)
	if err := s.Update(a.ID, Operator, false); !errors.Is(err, ErrLastAdmin) {
		t.Fatal("demoted last admin")
	}
	if err := s.Delete(a.ID); !errors.Is(err, ErrLastAdmin) {
		t.Fatal("deleted last admin")
	}
	b, _ := s.Create("admin2", "correct-horse", Admin)
	if err := s.Update(a.ID, Operator, false); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(b.ID, Admin, true); !errors.Is(err, ErrLastAdmin) {
		t.Fatal("disabled last admin")
	}
}
