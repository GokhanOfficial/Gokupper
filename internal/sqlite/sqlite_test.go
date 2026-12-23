package sqlite

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHeaderDetection(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, version byte) string {
		b := make([]byte, 100)
		copy(b, Magic)
		b[18], b[19] = version, version
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	junk := filepath.Join(dir, "junk.db")
	if err := os.WriteFile(junk, []byte("not a database, but long enough"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path string
		valid, wal bool
	}{
		{"wal", write("wal.db", 2), true, true},
		{"rollback journal", write("rollback.db", 1), true, false},
		{"other file", junk, false, false},
		{"missing file", filepath.Join(dir, "missing.db"), false, false},
	} {
		if err := CheckHeader(tc.path); (err == nil) != tc.valid {
			t.Errorf("%s: CheckHeader = %v", tc.name, err)
		}
		if got := IsWAL(tc.path); got != tc.wal {
			t.Errorf("%s: IsWAL = %v", tc.name, got)
		}
	}
}
