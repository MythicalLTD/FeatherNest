package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPersistAndReload(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(&Instance{ID: "a1", Engine: "redis", Port: 33001, State: StateRunning}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update("a1", func(i *Instance) error { i.Backups = append(i.Backups, Backup{ID: "b"}); return nil }); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(filepath.Join(dir, "a1.json"))
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("instance files hold secrets and must be 0600, got %v", st.Mode().Perm())
	}
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := s2.Get("a1")
	if err != nil || len(got.Backups) != 1 || !s2.UsedPorts()[33001] {
		t.Fatalf("reload lost data: %+v %v", got, err)
	}
	// Mutating a returned copy must not change the store.
	got.Backups[0].ID = "changed"
	again, _ := s2.Get("a1")
	if again.Backups[0].ID != "b" {
		t.Fatal("Get must return a deep copy")
	}
	if err := s2.Delete("a1"); err != nil || s2.Exists("a1") {
		t.Fatal("delete failed")
	}
}

func TestValidID(t *testing.T) {
	for _, ok := range []string{"a", "srv-1-db", "3f2a9c1e-77b0-4c1e-9d2a-0f00aa11bb22"} {
		if !ValidID(ok) {
			t.Errorf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "-a", "A", "../x", "a/b", "a_b"} {
		if ValidID(bad) {
			t.Errorf("%q should be invalid", bad)
		}
	}
}
