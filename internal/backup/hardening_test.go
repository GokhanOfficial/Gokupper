package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gokupper/internal/config"
	"gokupper/internal/discover"
	"gokupper/internal/dockerx"
	"gokupper/internal/model"
	"gokupper/internal/rclone"
	"gokupper/internal/repo"
	"gokupper/internal/status"
	"gokupper/internal/sysutil"
)

// newRunnerIn builds a Runner whose working directory can be chosen freely (quotes in the path
// exercise the SQLite dot-command handling).
func newRunnerIn(t *testing.T, home string) *Runner {
	t.Helper()
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.HostDirs, cfg.SystemPaths = nil, nil
	cfg.Discovery.SQLite = false
	cfg.MinFreeDiskMB = 0
	cfg.Timeouts.Retries = 0
	cfg.Rclone.AllowUnencrypted = true
	tmp, err := sysutil.NewTmp(filepath.Join(home, "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	rc := rclone.New(":local:", filepath.Join(home, "remote"), "", nil)
	rc.Retries = 0
	return &Runner{
		Cfg: cfg, Home: home, Version: "test", RC: rc, Repo: &repo.Repo{RC: rc},
		D: &dockerx.Docker{Bin: "/bin/false"}, Log: sysutil.NewLogger(filepath.Join(home, "logs"), 0, io.Discard),
		Tmp: tmp, Status: status.Load(filepath.Join(home, "status.json"), "test", cfg.StatusHistory),
	}
}

// installFakeTool puts an executable script first on PATH.
func installFakeTool(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

// snapshot reads the tar produced for a prepared source.
func snapshot(t *testing.T, ctx context.Context, p *prepared, name string) (MetaDoc, []byte) {
	t.Helper()
	defer p.cleanup()
	var buf bytes.Buffer
	if _, err := p.prod(ctx, &buf); err != nil {
		t.Fatalf("produce snapshot: %v", err)
	}
	var meta MetaDoc
	var data []byte
	tr := tar.NewReader(&buf)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch h.Name {
		case "meta.json":
			if err := json.NewDecoder(tr).Decode(&meta); err != nil {
				t.Fatal(err)
			}
		case name:
			if data, err = io.ReadAll(tr); err != nil {
				t.Fatal(err)
			}
		}
	}
	return meta, data
}

func newSQLiteDB(t *testing.T, path string) {
	t.Helper()
	bin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 missing")
	}
	if out, err := exec.Command(bin, path, "PRAGMA journal_mode=WAL; CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT); INSERT INTO t (v) VALUES ('x');").CombinedOutput(); err != nil {
		t.Fatalf("create sqlite fixture: %v: %s", err, out)
	}
}

func TestRecoveryDropsRemovedContainer(t *testing.T) {
	r := newTestRunner(t, `if [ "$1" = start ]; then
    echo "Error response from daemon: No such container: $2" >&2
    exit 1
fi
exit 1`)
	if err := r.saveState(runState{Stopped: []string{"gone"}}); err != nil {
		t.Fatal(err)
	}
	if err := r.RecoverInterrupted(context.Background()); err != nil {
		t.Fatalf("a removed container must not block recovery: %v", err)
	}
	if _, err := os.Stat(r.statePath()); !os.IsNotExist(err) {
		t.Fatalf("journal survived a recovered run: %v", err)
	}
}

func TestRecoveryDropsAlreadyRunningContainer(t *testing.T) {
	r := newTestRunner(t, `if [ "$1" = start ]; then
    echo "Error response from daemon: container $2 is already running" >&2
    exit 1
fi
exit 1`)
	if err := r.saveState(runState{Stopped: []string{"up"}}); err != nil {
		t.Fatal(err)
	}
	if err := r.restartStopped(context.Background()); err != nil {
		t.Fatalf("an already running container is not an error: %v", err)
	}
	if len(r.journal.Stopped) != 0 {
		t.Fatalf("journal still lists %v", r.journal.Stopped)
	}
}

func TestRestartAttemptLimitEscalatesToManualAction(t *testing.T) {
	r := newTestRunner(t, `if [ "$1" = start ]; then
    echo 'fixture restart failure' >&2
    exit 1
fi
exit 1`)
	if err := r.saveState(runState{Stopped: []string{"flaky"}}); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		if err := r.restartStopped(context.Background()); err == nil {
			t.Fatalf("attempt %d should still block", attempt)
		}
		if len(r.journal.Stopped) != 1 {
			t.Fatalf("attempt %d dropped the container: %v", attempt, r.journal.Stopped)
		}
	}
	_ = r.restartStopped(context.Background()) // past the retry limit: escalate
	if len(r.journal.Stopped) != 0 {
		t.Fatalf("container should be escalated to a manual action, journal: %v", r.journal.Stopped)
	}
}

func TestIgnoreJournalUnblocksStaleRecovery(t *testing.T) {
	r := newTestRunner(t, `if [ "$1" = start ]; then
    echo 'fixture restart failure' >&2
    exit 1
fi
exit 1`)
	setupLocalBackup(t, r)
	r.Cfg.Discovery.Docker = false
	if err := r.saveState(runState{Stopped: []string{"stuck"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(context.Background(), Options{}); err == nil || !strings.Contains(err.Error(), "cannot recover interrupted backup") {
		t.Fatalf("expected the stale journal to block the run, got %v", err)
	}
	res, err := r.Run(context.Background(), Options{IgnoreJournal: true})
	if err != nil || !res.Complete {
		t.Fatalf("--ignore-journal should let the backup run: %+v, %v", res, err)
	}
	if _, err := os.Stat(r.statePath()); !os.IsNotExist(err) {
		t.Fatalf("ignored journal was not removed: %v", err)
	}
}

func TestCleanFailureBeforeMarkerLeavesNoJournal(t *testing.T) {
	r := newTestRunner(t, "exit 1\n")
	setupLocalBackup(t, r)
	r.Cfg.Discovery.Docker = false
	// A regular file where the first set directory must be created makes the marker write fail
	// before anything exists remotely, exactly like a quota rejection.
	if err := os.MkdirAll(r.RC.Base, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.RC.Base, repo.SetsDir), []byte("blocker"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(context.Background(), Options{}); err == nil || !strings.Contains(err.Error(), "cannot write set marker") {
		t.Fatalf("expected the marker write to fail, got %v", err)
	}
	if _, err := os.Stat(r.statePath()); !os.IsNotExist(err) {
		t.Fatalf("a clean failure before the marker must not leave a journal: %v", err)
	}
	if err := os.Remove(filepath.Join(r.RC.Base, repo.SetsDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(context.Background(), Options{}); err != nil {
		t.Fatalf("second run failed: %v", err)
	}
	if got := r.Status.S.General.ErrorCodes[status.ErrInterruptedPrevious]; got != 0 {
		t.Fatalf("a clean failure was reported as an interruption (%d)", got)
	}
}

func TestSQLiteBackupWithQuoteInTmpDir(t *testing.T) {
	home := filepath.Join(t.TempDir(), "it's gokupper")
	r := newRunnerIn(t, home)
	db := filepath.Join(t.TempDir(), "app.db")
	newSQLiteDB(t, db)
	s := &model.Source{ID: "sqlite-app", Kind: model.KindSQLite, Path: db}
	p, err := r.prepSQLite(context.Background(), s)
	if err != nil {
		t.Fatalf("sqlite backup failed with a quoted tmp dir: %v", err)
	}
	meta, data := snapshot(t, context.Background(), p, "database.sqlite")
	if meta.Integrity != "integrity_check:ok" {
		t.Fatalf("integrity = %q", meta.Integrity)
	}
	if !bytes.HasPrefix(data, []byte("SQLite format 3\x00")) {
		t.Fatalf("snapshot is not a SQLite database (%d bytes)", len(data))
	}
	if len(s.Notes) != 0 {
		t.Fatalf("unexpected notes: %v", s.Notes)
	}
}

func TestSQLiteIntegritySkipsUnsupportedCollation(t *testing.T) {
	r := newRunnerIn(t, t.TempDir())
	db := filepath.Join(t.TempDir(), "anki.db")
	if err := os.WriteFile(db, []byte("SQLite format 3\x00"+strings.Repeat("\x00", 128)), 0o600); err != nil {
		t.Fatal(err)
	}
	installFakeTool(t, "sqlite3", `last=""
for a in "$@"; do last="$a"; done
case "$last" in
*schema_version*) echo 5 ; exit 0 ;;
*integrity_check*|*quick_check*) echo "Error: no such collation sequence: unicase" >&2 ; exit 1 ;;
".backup main "*) cp "$2" "${last#.backup main }" ; exit 0 ;;
esac
exit 1`)
	s := &model.Source{ID: "sqlite-anki", Kind: model.KindSQLite, Path: db}
	p, err := r.prepSQLite(context.Background(), s)
	if err != nil {
		t.Fatalf("custom collation must not fail the backup: %v", err)
	}
	meta, _ := snapshot(t, context.Background(), p, "database.sqlite")
	if meta.Integrity != "integrity_check:skipped-unsupported-collation" {
		t.Fatalf("integrity = %q", meta.Integrity)
	}
	var noted bool
	for _, n := range s.Notes {
		if strings.Contains(n, "custom collation") && strings.Contains(n, "unicase") {
			noted = true
		}
	}
	if !noted {
		t.Fatalf("skipped integrity check was not noted: %v", s.Notes)
	}
}

func TestSQLiteLockedDatabaseFallbackModes(t *testing.T) {
	locked := `last=""
for a in "$@"; do last="$a"; done
case "$last" in
*schema_version*) echo "Error: database is locked" >&2 ; exit 1 ;;
*integrity_check*|*quick_check*) echo ok ; exit 0 ;;
".backup main "*) echo "Error: database is locked" >&2 ; exit 1 ;;
esac
exit 1`

	t.Run("fail", func(t *testing.T) {
		r := newRunnerIn(t, t.TempDir())
		db := filepath.Join(t.TempDir(), "locked.db")
		if err := os.WriteFile(db, []byte("SQLite format 3\x00"), 0o600); err != nil {
			t.Fatal(err)
		}
		installFakeTool(t, "sqlite3", locked)
		_, err := r.prepSQLite(context.Background(), &model.Source{ID: "s", Kind: model.KindSQLite, Path: db})
		if !errors.Is(err, ErrDatabaseLocked) {
			t.Fatalf("want ErrDatabaseLocked, got %v", err)
		}
		if got := classify(err); got != status.ErrDatabaseLocked {
			t.Fatalf("classify(%v) = %s", err, got)
		}
	})

	t.Run("copy with empty wal", func(t *testing.T) {
		r := newRunnerIn(t, t.TempDir())
		r.Cfg.SQLite.LockedFallback = "copy"
		db := filepath.Join(t.TempDir(), "locked.db")
		newSQLiteDB(t, db)
		installFakeTool(t, "sqlite3", locked)
		s := &model.Source{ID: "s", Kind: model.KindSQLite, Path: db}
		p, err := r.prepSQLite(context.Background(), s)
		if err != nil {
			t.Fatalf("copy fallback failed: %v", err)
		}
		_, data := snapshot(t, context.Background(), p, "database.sqlite")
		if !bytes.HasPrefix(data, []byte("SQLite format 3\x00")) {
			t.Fatal("fallback copy is not a SQLite database")
		}
		if len(s.Notes) == 0 || !strings.Contains(s.Notes[0], "fallback copy") {
			t.Fatalf("fallback copy was not noted: %v", s.Notes)
		}
	})

	t.Run("copy with non-empty wal", func(t *testing.T) {
		r := newRunnerIn(t, t.TempDir())
		r.Cfg.SQLite.LockedFallback = "copy"
		db := filepath.Join(t.TempDir(), "locked.db")
		newSQLiteDB(t, db)
		if err := os.WriteFile(db+"-wal", []byte("pending frames"), 0o600); err != nil {
			t.Fatal(err)
		}
		installFakeTool(t, "sqlite3", locked)
		_, err := r.prepSQLite(context.Background(), &model.Source{ID: "s", Kind: model.KindSQLite, Path: db})
		if !errors.Is(err, ErrDatabaseLocked) || !strings.Contains(err.Error(), "-wal") {
			t.Fatalf("a non-empty WAL must refuse the copy fallback, got %v", err)
		}
	})
}

func TestSQLiteBackupNeedsRoomForSidecars(t *testing.T) {
	r := newRunnerIn(t, t.TempDir())
	db := filepath.Join(t.TempDir(), "app.db")
	newSQLiteDB(t, db)
	free, err := sysutil.FreeBytes(r.Tmp.Dir)
	if err != nil {
		t.Fatal(err)
	}
	// Claim almost no disk is left: only the sidecar-aware calculation can trip this.
	r.Cfg.MinFreeDiskMB = int64(free>>20) + 1
	if _, err := r.prepSQLite(context.Background(), &model.Source{ID: "s", Kind: model.KindSQLite, Path: db}); !errors.Is(err, ErrLocalDisk) {
		t.Fatalf("want ErrLocalDisk, got %v", err)
	}
}

func TestPreflightOverQuotaIsFatal(t *testing.T) {
	installFakeTool(t, "rclone", `case "$1" in
version) echo "rclone fixture" ; exit 0 ;;
lsjson) echo "[]" ; exit 0 ;;
about) echo '{"total":1000,"used":1500,"free":-500}' ; exit 0 ;;
esac
exit 1`)
	cfg := config.Default()
	cfg.MinFreeDiskMB = 0
	cfg.Rclone.AllowUnencrypted = true
	rc := rclone.New(":crypt:", "", "", nil)
	var cap Check
	for _, c := range Preflight(context.Background(), cfg, rc, t.TempDir()) {
		if c.Name == "remote-capacity" {
			cap = c
		}
	}
	if cap.OK || !cap.Fatal {
		t.Fatalf("over-quota remote must be fatal: %+v", cap)
	}
	if !strings.Contains(cap.Detail, "quota exceeded") {
		t.Fatalf("detail = %q", cap.Detail)
	}
}

func TestBackupRecordsRemoteFullWhenPreflightFails(t *testing.T) {
	r := newTestRunner(t, "exit 1\n")
	setupLocalBackup(t, r)
	realRclone, err := exec.LookPath("rclone")
	if err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(r.Home, "rclone-over-quota")
	script := `#!/bin/sh
case "$1" in
about) echo '{"total":1000,"used":1500,"free":-500}' ; exit 0 ;;
esac
exec "$TEST_GOKUPPER_REAL_RCLONE" "$@"
`
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_GOKUPPER_REAL_RCLONE", realRclone)
	r.RC.Bin = stub
	if _, err := r.Run(context.Background(), Options{}); err == nil || !strings.Contains(err.Error(), "preflight failed: remote-capacity") {
		t.Fatalf("expected a fatal preflight failure, got %v", err)
	}
	if got := r.Status.S.General.ErrorCodes[status.ErrRemoteFull]; got != 1 {
		t.Fatalf("REMOTE_STORAGE_FULL recorded %d times: %+v", got, r.Status.S.General.ErrorCodes)
	}
	if _, err := os.Stat(r.statePath()); !os.IsNotExist(err) {
		t.Fatalf("failed preflight left a journal: %v", err)
	}
}

func TestPreflightReadOnlyCreatesNoDirectories(t *testing.T) {
	installFakeTool(t, "rclone", `case "$1" in
version) echo "rclone fixture" ; exit 0 ;;
lsjson) echo "[]" ; exit 0 ;;
esac
exit 1`)
	home := filepath.Join(t.TempDir(), "never-created", "home")
	cfg := config.Default()
	cfg.MinFreeDiskMB = 0
	cfg.Discovery.Docker, cfg.Discovery.SQLite = false, false
	cfg.Rclone.AllowUnencrypted = true
	PreflightReadOnly(context.Background(), cfg, rclone.New(":crypt:", "", "", nil), home)
	if _, err := os.Stat(filepath.Dir(home)); !os.IsNotExist(err) {
		t.Fatalf("PreflightReadOnly created %s: %v", filepath.Dir(home), err)
	}
}

func TestReportVerificationDistinguishesFailureKinds(t *testing.T) {
	for _, tc := range []struct {
		name      string
		complete  bool
		archives  int
		verErr    int
		wantValue string
	}{
		{name: "complete", complete: true, archives: 3, wantValue: "verified"},
		{name: "source failed", archives: 2, wantValue: "partial"},
		{name: "nothing archived", archives: 0, wantValue: "skipped"},
		{name: "verification failed", archives: 2, verErr: 1, wantValue: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunnerIn(t, t.TempDir())
			r.Inv = &discover.Inventory{}
			r.Log = sysutil.NewLogger("", 0, io.Discard)
			if tc.verErr > 0 {
				r.Status.AddError(status.ErrVerificationFailed)
			}
			r.reportStatus(context.Background(), time.Now().UTC(), tc.complete, false, &model.Manifest{}, 0, tc.archives, tc.archives, 0, map[string]int{})
			runs := r.Status.S.Runs
			if len(runs) != 1 || runs[0].Verification != tc.wantValue {
				t.Fatalf("verification = %q, want %q", runs[len(runs)-1].Verification, tc.wantValue)
			}
		})
	}
}

func TestNestedMountsAreReported(t *testing.T) {
	dir := t.TempDir()
	info := filepath.Join(dir, "mountinfo")
	root := filepath.Join(dir, "project")
	lines := strings.Join([]string{
		"36 35 0:32 / " + root + " rw,relatime - ext4 /dev/sda1 rw",
		"37 36 0:33 / " + root + "/secret rw,relatime - tmpfs tmpfs rw",
		"38 36 0:34 / " + root + "/practice\\040copy rw,relatime - tmpfs tmpfs rw",
		"39 36 0:35 / " + root + "/skipme rw,relatime - tmpfs tmpfs rw",
		"40 35 0:36 / /proc rw - proc proc rw",
	}, "\n")
	if err := os.WriteFile(info, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	old := mountInfoPath
	mountInfoPath = info
	defer func() { mountInfoPath = old }()

	got := nestedMounts(root, []string{filepath.Join(root, "skipme")})
	want := []string{filepath.Join(root, "secret"), filepath.Join(root, "practice copy")}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("nestedMounts = %v, want %v", got, want)
	}
	s := &model.Source{ID: "vol-x", Kind: model.KindVolume, Path: root}
	r := newRunnerIn(t, filepath.Join(dir, "home"))
	r.Cfg.Discovery.Docker = false
	r.noteNestedMounts(s)
	if len(s.Notes) != 1 || !strings.Contains(s.Notes[0], "one-file-system") || !strings.Contains(s.Notes[0], "secret") {
		t.Fatalf("nested mounts were not noted: %v", s.Notes)
	}
}

func TestPartialBackupWritesToPartialDirectory(t *testing.T) {
	r := newTestRunner(t, "exit 1\n")
	setupLocalBackup(t, r)
	r.Cfg.Discovery.Docker = false
	src := filepath.Join(r.Home, "data")
	if err := os.MkdirAll(src, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "f"), []byte("payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.Cfg.HostDirs = []config.HostDir{{Path: src, Mode: "whole"}}
	first, err := r.Run(context.Background(), Options{})
	if err != nil || !first.Complete {
		t.Fatalf("full backup: %+v, %v", first, err)
	}
	var id string
	for _, src := range r.Inv.Sources {
		if src.State == model.StateProtected && src.Kind == model.KindProject {
			id = src.ID
			break
		}
	}
	if id == "" {
		t.Fatalf("no archivable source discovered: %+v", r.Inv.Sources)
	}
	res, err := r.Run(context.Background(), Options{SourceIDs: []string{id}})
	if err != nil || !res.Partial || !res.Complete {
		t.Fatalf("partial backup: %+v, %v", res, err)
	}
	if _, err := os.Stat(filepath.Join(r.RC.Base, repo.SetPathFor(res.SetID, true), repo.CompleteName)); err != nil {
		t.Fatalf("partial set was not committed under partial/: %v", err)
	}
	psets, err := r.Repo.ListPartialSets(context.Background())
	if err != nil || len(psets) != 1 || psets[0].ID != res.SetID || !psets[0].Partial || !psets[0].Complete {
		t.Fatalf("ListPartialSets = %+v, %v", psets, err)
	}
	if _, _, err := r.Repo.LoadManifest(context.Background(), res.SetID); err != nil {
		t.Fatalf("partial set is not loadable: %v", err)
	}
	sets, err := r.Repo.ListSets(context.Background())
	if err != nil || len(sets) != 1 || sets[0].ID != first.SetID {
		t.Fatalf("full set listing = %+v, %v", sets, err)
	}
	if latest, _, _, err := r.Repo.ResolveLatest(context.Background()); err != nil || latest != first.SetID {
		t.Fatalf("a partial set changed latest: %q, %v", latest, err)
	}
}

// TestPrepInventoryNoDataRace runs prepInventory while sibling stage workers mutate
// Source.State/Reason/Notes exactly like runStage does (under r.mu). Run it with -race: any read of
// the live pointers inside inventory.json marshalling is reported as a race (P2-4).
func TestPrepInventoryNoDataRace(t *testing.T) {
	r := newRunnerIn(t, t.TempDir())
	r.Inv = &discover.Inventory{
		Time:  time.Now().UTC(),
		Deps:  []discover.Dep{{From: "proj-a", To: "proj-b", Kind: "bind", Why: "fixture"}},
		Notes: []string{"CONSISTENCY: fixture note"},
		Sources: []*model.Source{
			{ID: "proj-a", Kind: model.KindProject, Name: "a", State: model.StateDetected},
			{ID: "proj-b", Kind: model.KindProject, Name: "b", State: model.StateDetected},
		},
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for _, s := range r.Inv.Sources {
		wg.Add(1)
		go func(s *model.Source) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				r.mu.Lock()
				if i%2 == 0 {
					s.State, s.Reason = model.StateProtected, ""
				} else {
					s.State, s.Reason = model.StateFailed, "concurrent failure"
				}
				if len(s.Notes) < 64 {
					s.Note("concurrent note")
				}
				r.mu.Unlock()
			}
		}(s)
	}
	defer func() {
		close(stop)
		wg.Wait()
	}()
	for i := 0; i < 40; i++ {
		p, err := r.prepInventory()
		if err != nil {
			t.Fatalf("prepInventory: %v", err)
		}
		var buf bytes.Buffer
		if _, err := p.prod(context.Background(), &buf); err != nil {
			p.cleanup()
			t.Fatalf("produce inventory archive: %v", err)
		}
		p.cleanup()
		var doc struct {
			Sources []struct {
				ID    string `json:"id"`
				State string `json:"state"`
			} `json:"sources"`
		}
		tr := tar.NewReader(&buf)
		for {
			h, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("read archive: %v", err)
			}
			if h.Name != "inventory.json" {
				continue
			}
			if err := json.NewDecoder(tr).Decode(&doc); err != nil {
				t.Fatalf("decode inventory.json: %v", err)
			}
		}
		if len(doc.Sources) != 2 {
			t.Fatalf("inventory.json lists %d sources, want 2", len(doc.Sources))
		}
	}
}

// writeSQLiteFixture writes a minimal SQLite file whose header advertises the requested journal
// mode: write/read version 2 is WAL, 1 is rollback-journal.
func writeSQLiteFixture(t *testing.T, path string, wal bool) {
	t.Helper()
	h := make([]byte, 4096)
	copy(h, "SQLite format 3\x00")
	h[16], h[17] = 0x10, 0x00 // 4096-byte pages
	if wal {
		h[18], h[19] = 2, 2
	} else {
		h[18], h[19] = 1, 1
	}
	if err := os.WriteFile(path, h, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestSQLiteRollbackTransientLockUsesFullTimeout proves the busy timeout is only capped on a WAL
// database. On a rollback-journal database a blocked reader is a transient BEGIN EXCLUSIVE lock,
// so the full configured sqlite_busy_seconds must survive (P2-1).
func TestSQLiteRollbackTransientLockUsesFullTimeout(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "timeouts.log")
	installFakeTool(t, "sqlite3", `for a in "$@"; do
    case "$a" in
    .timeout*) echo "$a" >> "$TEST_SQLITE_TIMEOUT_LOG" ;;
    esac
done
last=""
for a in "$@"; do last="$a"; done
case "$last" in
    *schema_version*) echo "Error: database is locked" >&2 ; exit 1 ;;
    *integrity_check*|*quick_check*) echo ok ; exit 0 ;;
    ".backup main "*) : > "${last#.backup main }" ; exit 0 ;;
esac
exit 1`)
	t.Setenv("TEST_SQLITE_TIMEOUT_LOG", logPath)

	for _, tc := range []struct {
		name     string
		wal      bool
		wantTime string
	}{
		{name: "rollback-journal keeps the configured timeout", wal: false, wantTime: ".timeout 30000"},
		{name: "wal caps at the exclusive-lock ceiling", wal: true, wantTime: ".timeout 10000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunnerIn(t, t.TempDir())
			r.Cfg.Timeouts.SQLiteBusySeconds = 30
			db := filepath.Join(t.TempDir(), "app.db")
			writeSQLiteFixture(t, db, tc.wal)
			if got := isSQLiteWAL(db); got != tc.wal {
				t.Fatalf("isSQLiteWAL(%s) = %v, want %v", db, got, tc.wal)
			}
			if err := os.Remove(logPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			p, err := r.prepSQLite(context.Background(), &model.Source{ID: "sqlite-app", Kind: model.KindSQLite, Path: db})
			if err != nil {
				t.Fatalf("prepSQLite: %v", err)
			}
			p.cleanup()
			b, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatalf("fake sqlite3 recorded no timeout: %v", err)
			}
			got := strings.TrimSpace(string(b))
			if !strings.Contains(got, tc.wantTime) {
				t.Fatalf(".timeout = %q, want %q", got, tc.wantTime)
			}
			if tc.wal && strings.Contains(got, "30000") {
				t.Fatalf("a WAL database must not wait the full busy timeout: %q", got)
			}
			if !tc.wal && strings.Contains(got, "10000") {
				t.Fatalf("a rollback-journal database must not be capped: %q", got)
			}
		})
	}
}

// TestSQLiteWALHeaderDetection checks the header probe against real files and junk.
func TestSQLiteWALHeaderDetection(t *testing.T) {
	dir := t.TempDir()
	wal := filepath.Join(dir, "wal.db")
	roll := filepath.Join(dir, "rollback.db")
	junk := filepath.Join(dir, "junk.db")
	writeSQLiteFixture(t, wal, true)
	writeSQLiteFixture(t, roll, false)
	if err := os.WriteFile(junk, []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !isSQLiteWAL(wal) {
		t.Fatal("WAL header was not detected")
	}
	if isSQLiteWAL(roll) {
		t.Fatal("rollback-journal header was misread as WAL")
	}
	if isSQLiteWAL(junk) {
		t.Fatal("a non-SQLite file was misread as WAL")
	}
	if isSQLiteWAL(filepath.Join(dir, "missing.db")) {
		t.Fatal("a missing file was misread as WAL")
	}
}

// TestUnknownSourceResetsStatusToIdle covers the early return after Status.Begin: a typo in
// --source must not leave status.json stuck at state "running" (P2-3).
func TestUnknownSourceResetsStatusToIdle(t *testing.T) {
	r := newTestRunner(t, "exit 1\n")
	setupLocalBackup(t, r)
	r.Cfg.Discovery.Docker = false
	if _, err := r.Run(context.Background(), Options{SourceIDs: []string{"no-such-source"}}); err == nil || !strings.Contains(err.Error(), "unknown source id") {
		t.Fatalf("expected an unknown source error, got %v", err)
	}
	st := status.Load(filepath.Join(r.Home, "status.json"), "test", 10)
	if st.S.General.State != "idle" {
		t.Fatalf("status state = %q, want idle", st.S.General.State)
	}
	if got := st.S.General.ErrorCodes[status.ErrBackupFailed]; got != 1 {
		t.Fatalf("BACKUP_FAILED recorded %d times: %+v", got, st.S.General.ErrorCodes)
	}
	if st.S.General.LastResult == nil || *st.S.General.LastResult == "running" {
		t.Fatalf("last_result = %v, want a finished result", st.S.General.LastResult)
	}
}

// TestReportLastSetBytesUsesCurrentRun covers the one-run lag: storage.last_set_bytes must be the
// size of the set that has just finished, not the previous run (P2).
func TestReportLastSetBytesUsesCurrentRun(t *testing.T) {
	r := newRunnerIn(t, t.TempDir())
	r.Inv = &discover.Inventory{}
	r.Log = sysutil.NewLogger("", 0, io.Discard)
	r.reportStatus(context.Background(), time.Now().UTC(), true, false, &model.Manifest{}, 4242, 1, 1, 0, map[string]int{})
	if n := len(r.Status.S.Runs); n != 1 {
		t.Fatalf("runs = %d, want 1", n)
	}
	if r.Status.S.Runs[0].TotalBytes != 4242 {
		t.Fatalf("run total = %d, want 4242", r.Status.S.Runs[0].TotalBytes)
	}
	got := r.Status.S.Storage.LastSetBytes
	if got == nil {
		t.Fatal("storage.last_set_bytes is null after a finished set")
	}
	if *got != 4242 {
		t.Fatalf("storage.last_set_bytes = %d, want 4242", *got)
	}
}
