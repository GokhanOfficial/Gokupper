package status

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStatusHasNoSensitiveFields(t *testing.T) {
	p := filepath.Join(t.TempDir(), "status.json")
	tr := Load(p, "1.0.0", 20)
	now := time.Now().UTC()
	tr.Begin(now)
	tr.AddError("something with /srv/apps secret-host password=abc") // must collapse to UNKNOWN
	tr.AddError(ErrStorageUnavailable)
	if err := tr.FinishBackup(RunInput{Start: now, End: now.Add(time.Second), Complete: true, Run: Run{Date: "2026-11-26", DBTypes: map[string]int{"postgres": 1}}}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	s := string(b)
	for _, bad := range []string{"secret-host", "/root", "password=", "abc", "hostname", "rclone", "volume_name", "/opt"} {
		if strings.Contains(strings.ToLower(s), bad) {
			t.Errorf("status.json leaks %q", bad)
		}
	}
	if !strings.Contains(s, `"UNKNOWN": 1`) || !strings.Contains(s, "STORAGE_UNAVAILABLE") {
		t.Fatalf("error codes not recorded: %s", s)
	}
	if !strings.Contains(s, `"remote_total_bytes": null`) {
		t.Fatal("unknown capacity must be null, not 0")
	}
}

func TestDatabaseLockedCodeIsAnonymousAndAccepted(t *testing.T) {
	if ErrDatabaseLocked != "DATABASE_LOCKED" {
		t.Fatalf("ErrDatabaseLocked = %q", ErrDatabaseLocked)
	}
	if !validCodes[ErrDatabaseLocked] {
		t.Fatal("ErrDatabaseLocked must be an accepted code")
	}
	p := filepath.Join(t.TempDir(), "status.json")
	tr := Load(p, "1.0.0", 20)
	now := time.Now().UTC()
	tr.Begin(now)
	tr.AddError(ErrDatabaseLocked)
	tr.AddError("postgres://user:pw@host/db") // free-form text must collapse to UNKNOWN
	if err := tr.FinishBackup(RunInput{Start: now, End: now.Add(time.Second), Complete: false, Run: Run{Date: "2026-11-26"}}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.Contains(s, `"DATABASE_LOCKED": 1`) {
		t.Fatalf("DATABASE_LOCKED not recorded: %s", s)
	}
	if strings.Contains(s, "postgres://") || strings.Contains(s, "user:pw") {
		t.Fatalf("status.json leaks a raw message: %s", s)
	}
	if !strings.Contains(s, `"UNKNOWN": 1`) {
		t.Fatalf("unknown code not collapsed: %s", s)
	}
	if c := tr.S.General.ErrorCount; c != 2 {
		t.Fatalf("error_count = %d, want 2", c)
	}
}
