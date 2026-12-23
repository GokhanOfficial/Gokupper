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

// verify and restore can finish while a backup, which loaded status.json hours earlier, is
// still running. Neither side may write back its stale copy of the other's fields.
func TestConcurrentCommandsKeepEachOthersFields(t *testing.T) {
	p := filepath.Join(t.TempDir(), "status.json")
	now := time.Now().UTC()
	backup, verify, restore := Load(p, "1", 20), Load(p, "1", 20), Load(p, "1", 20)
	backup.Begin(now)
	if err := verify.SetVerify(now); err != nil {
		t.Fatal(err)
	}
	if err := restore.SetRestore(now, false, true); err != nil {
		t.Fatal(err)
	}
	if err := backup.FinishBackup(RunInput{Start: now, End: now, Complete: true, Run: Run{Archives: 1}}); err != nil {
		t.Fatal(err)
	}
	if err := verify.SetVerify(now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	s := Load(p, "1", 20).S
	g := s.General
	if len(s.Runs) != 1 || g.LastResult == nil || *g.LastResult != "success" || g.State != "idle" {
		t.Errorf("the backup result was lost: %+v", g)
	}
	if g.LastVerifyAt == nil || !g.LastVerifyAt.Equal(now.Add(time.Hour)) {
		t.Errorf("last_verify_at = %v", g.LastVerifyAt)
	}
	if g.LastRestoreAt == nil || g.LastRestoreResult == nil || *g.LastRestoreResult != "failed" {
		t.Errorf("the restore result was lost: %v %v", g.LastRestoreAt, g.LastRestoreResult)
	}
	if g.LastRestoreTestAt != nil {
		t.Error("a failed rehearsal counts as a restore test")
	}
	if err := restore.SetRestore(now, true, true); err != nil {
		t.Fatal(err)
	}
	if g := Load(p, "1", 20).S.General; g.LastRestoreTestAt == nil || *g.LastRestoreResult != "success" {
		t.Errorf("a successful rehearsal was not recorded: %+v", g)
	}
}

func TestStatusWritersWaitForEachOther(t *testing.T) {
	p := filepath.Join(t.TempDir(), "status.json")
	tr := Load(p, "1", 20)
	l, err := tr.lock()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- Load(p, "1", 20).SetVerify(time.Now()) }()
	select {
	case err := <-done:
		t.Fatalf("status.json was written without the lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	l.Release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRetentionOutcome(t *testing.T) {
	p := filepath.Join(t.TempDir(), "status.json")
	tr := Load(p, "1", 20)
	if tr.S.General.RetentionOK != nil {
		t.Fatal("retention_ok must be null before the first retention run")
	}
	for range 2 { // a repeated failure is one problem, not two
		if err := tr.SetRetention(false); err != nil {
			t.Fatal(err)
		}
	}
	g := Load(p, "1", 20).S.General
	if g.RetentionOK == nil || *g.RetentionOK || g.ErrorCodes["RETENTION_FAILED"] != 1 || g.ErrorCount != 1 {
		t.Fatalf("failure: %+v", g)
	}
	if err := tr.SetRetention(true); err != nil {
		t.Fatal(err)
	}
	g = Load(p, "1", 20).S.General
	if g.RetentionOK == nil || !*g.RetentionOK || len(g.ErrorCodes) != 0 || g.ErrorCount != 0 {
		t.Fatalf("recovery: %+v", g)
	}
}

// Before schema 2 `verify` wrote last_restore_test_at, so old files claim restore tests that
// never happened.
func TestOldVerifyTimestampIsNotARestoreTest(t *testing.T) {
	p := filepath.Join(t.TempDir(), "status.json")
	old := `{"general":{"schema_version":1,"last_restore_test_at":"2026-12-01T03:00:00Z"}}`
	if err := os.WriteFile(p, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Load(p, "1", 20).SetRetention(true); err != nil {
		t.Fatal(err)
	}
	g := Load(p, "1", 20).S.General
	if g.LastRestoreTestAt != nil || g.LastVerifyAt == nil || g.LastVerifyAt.Day() != 1 {
		t.Fatalf("last_restore_test_at = %v, last_verify_at = %v", g.LastRestoreTestAt, g.LastVerifyAt)
	}
}
