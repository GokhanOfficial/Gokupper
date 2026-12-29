package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"gokupper/internal/config"
	"gokupper/internal/dbs"
	"gokupper/internal/discover"
	"gokupper/internal/dockerx"
	"gokupper/internal/model"
	"gokupper/internal/rclone"
	"gokupper/internal/repo"
	"gokupper/internal/status"
)

// projectRunner backs up one small project through a scripted rclone. hook sees the arguments as
// "$@"; the real rclone runs afterwards. Like a crypt remote, it has no SHA-256.
func projectRunner(t *testing.T, hook string) (r *Runner, calls func(sub, suffix string) int) {
	t.Helper()
	bin, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone missing")
	}
	r = newRunnerIn(t, t.TempDir())
	r.Cfg.Discovery.Docker = false
	project := filepath.Join(r.Home, "project")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "file.txt"), []byte("example"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.Cfg.HostDirs = []config.HostDir{{Path: project, Mode: "whole"}}
	t.Setenv("TEST_REAL_RCLONE", bin)
	t.Setenv("TEST_STATE", r.Home)
	installFakeTool(t, "rclone", `
echo "$1 $2" >> "$TEST_STATE/calls"
if [ "$1" = hashsum ]; then echo 'hash type not supported' >&2; exit 1; fi
`+hook+`
exec "$TEST_REAL_RCLONE" "$@"`)
	return r, func(sub, suffix string) int {
		b, err := os.ReadFile(filepath.Join(r.Home, "calls"))
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(l, sub+" ") && strings.HasSuffix(l, suffix) {
				n++
			}
		}
		return n
	}
}

// A connection that breaks while an archive is read back says nothing about the archive: it must
// not be dumped and uploaded a second time.
func TestBrokenVerificationReadDoesNotRepeatTheUpload(t *testing.T) {
	r, calls := projectRunner(t, `
case "$1:$2" in cat:*/projects/proj-*.tar.gz)
    if mkdir "$TEST_STATE/broken" 2>/dev/null; then echo 'connection reset by peer' >&2; exit 1; fi ;;
esac`)
	r.Cfg.Timeouts.Retries, r.Cfg.Timeouts.BackoffSeconds = 1, 0
	res, err := r.Run(context.Background(), Options{})
	if err != nil || !res.Complete {
		t.Fatalf("run = %+v, %v", res, err)
	}
	if up, down := countProject(calls, "rcat"), countProject(calls, "cat"); up != 1 || down != 2 {
		t.Fatalf("project archive was uploaded %d times and read %d times, want 1 and 2", up, down)
	}
}

// An archive that arrived damaged, or whose read-back hit the rate limit, is uploaded again.
// One bad transfer must not cost every database of a shared archive.
func TestDamagedUploadIsRepeated(t *testing.T) {
	wait := archiveBackoff
	archiveBackoff = func(time.Duration, time.Duration, error) time.Duration { return time.Millisecond }
	t.Cleanup(func() { archiveBackoff = wait })
	for _, tc := range []struct {
		name, pattern string
		retries       int
		hook          string
	}{
		{"project damaged", "projects/proj-", 1, `rcat:*/projects/proj-*.tar.gz)
    if mkdir "$TEST_STATE/bad" 2>/dev/null; then head -c 20 | "$TEST_REAL_RCLONE" "$@"; exit 0; fi ;;`},
		{"bundle damaged", "sqlite/bundle-", 1, `rcat:*/sqlite/bundle-*.tar.gz)
    if mkdir "$TEST_STATE/bad" 2>/dev/null; then head -c 20 | "$TEST_REAL_RCLONE" "$@"; exit 0; fi ;;`},
		// Without retries of its own, a rate-limited archive is deferred and tried once more.
		{"bundle read rate-limited", "sqlite/bundle-", 0, `rcat:*/sqlite/bundle-*.tar.gz) echo x >> "$TEST_STATE/uploads" ;;
cat:*/sqlite/bundle-*.tar.gz)
    if [ "$(wc -l < "$TEST_STATE/uploads")" -eq 1 ]; then echo 'googleapi: Error 429: rateLimitExceeded' >&2; exit 1; fi ;;`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := projectRunner(t, "case \"$1:$2\" in "+tc.hook+"\nesac")
			r.Cfg.Discovery.SQLite = true
			r.Cfg.Timeouts.Retries, r.Cfg.Timeouts.BackoffSeconds = tc.retries, 0
			for _, name := range []string{"a.db", "b.db"} {
				newSQLiteDB(t, filepath.Join(r.Home, "project", name))
			}
			res, err := r.Run(context.Background(), Options{})
			if err != nil || !res.Complete {
				t.Fatalf("run = %+v, %v, codes %v", res, err, r.Status.S.General.ErrorCodes)
			}
			b, err := os.ReadFile(filepath.Join(r.Home, "calls"))
			if err != nil {
				t.Fatal(err)
			}
			up := 0
			for _, l := range strings.Split(string(b), "\n") {
				if strings.HasPrefix(l, "rcat ") && strings.Contains(l, tc.pattern) {
					up++
				}
			}
			if up != 2 {
				t.Errorf("uploaded %d times, want 2", up)
			}
		})
	}
}

func countProject(calls func(sub, suffix string) int, sub string) int {
	return calls(sub, ".tar.gz") - calls(sub, "/cfg-"+strings.TrimPrefix(discover.SourceID(model.KindConfig, model.KindConfig), "cfg-")+".tar.gz") -
		calls(sub, "/"+discover.SourceID(model.KindDockerInventory, model.KindDockerInventory)+".tar.gz")
}

func TestVerifyUploadSize(t *testing.T) {
	t.Run("one listing instead of downloads", func(t *testing.T) {
		r, calls := projectRunner(t, "")
		r.Cfg.VerifyUpload = config.VerifySize
		res, err := r.Run(context.Background(), Options{})
		if err != nil || !res.Complete {
			t.Fatalf("run = %+v, %v", res, err)
		}
		if n := calls("cat", ".tar.gz"); n != 0 {
			t.Errorf("%d archives were downloaded", n)
		}
		for _, x := range res.Manifest.Results {
			if x.Archive != nil && (!x.Archive.Verified || x.Archive.VerifyMode != "size") {
				t.Errorf("%s: verified=%v mode=%q", x.Source.ID, x.Archive.Verified, x.Archive.VerifyMode)
			}
		}
	})
	for name, damage := range map[string]string{
		"truncated": `head -c 20 | "$TEST_REAL_RCLONE" "$@"; exit 0`,
		"missing":   `cat > /dev/null; exit 0`,
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := projectRunner(t, `case "$1:$2" in rcat:*/projects/proj-*.tar.gz) `+damage+` ;; esac`)
			r.Cfg.VerifyUpload = config.VerifySize
			res, err := r.Run(context.Background(), Options{})
			if err != nil || res.Complete {
				t.Fatalf("a damaged upload was committed: %+v, %v", res, err)
			}
			if n := r.Status.S.General.ErrorCodes[status.ErrVerificationFailed]; n != 1 {
				t.Errorf("error codes = %v", r.Status.S.General.ErrorCodes)
			}
			for _, x := range res.Manifest.Results {
				if x.Source.Kind == model.KindProject && (x.Archive != nil || x.Source.State != model.StateFailed) {
					t.Errorf("project result = %+v", x)
				}
			}
			if _, err := os.Stat(filepath.Join(r.RC.Base, repo.LatestName)); !os.IsNotExist(err) {
				t.Errorf("latest.json was written: %v", err)
			}
		})
	}
}

func TestClassifyUsesTypesNotNames(t *testing.T) {
	tarErr := func(path string) error {
		return fmt.Errorf("tar failed: %w: tar: %s: Cannot open: Permission denied", errors.New("exit status 2"), path)
	}
	remote := func(msg string) error { return &rclone.CmdError{Args: "rcat", Code: 1, Stderr: msg} }
	for _, tc := range []struct {
		err  error
		want string
	}{
		{tarErr("srv/apps/auth-api/x"), status.ErrBackupFailed},
		{tarErr("srv/apps/rclone-quota/x"), status.ErrBackupFailed},
		{tarErr("srv/apps/mismatch/x"), status.ErrBackupFailed},
		{remote("connection reset"), status.ErrStorageUnavailable},
		{fmt.Errorf("%w (producer: broken pipe)", remote("storageQuotaExceeded")), status.ErrRemoteFull},
		{fmt.Errorf("cannot write set marker: %w", rclone.ErrNotFound), status.ErrStorageUnavailable},
		{fmt.Errorf("%w: %w", repo.ErrVerification, remote("connection reset")), status.ErrVerificationFailed},
		{fmt.Errorf("%w: held", ErrDatabaseLocked), status.ErrDatabaseLocked},
		{&dockerx.ExecError{Tool: "pg_dump", Err: ErrLocalDisk}, status.ErrDiskSpace},
		{&dockerx.ExecError{Tool: "pg_dump", Err: &os.PathError{Op: "write", Path: "dump", Err: syscall.ENOSPC}}, status.ErrDiskSpace},
		{&dockerx.ExecError{Tool: "pg_dump", Err: errors.New("exit status 1"), Stderr: "password authentication failed"}, status.ErrAuthFailed},
	} {
		if got := classify(tc.err); got != tc.want {
			t.Errorf("classify(%v) = %s, want %s", tc.err, got, tc.want)
		}
	}
}

// The client tool dies of a closed pipe when the local disk is full; the disk is the cause.
func TestFullDiskDuringADumpIsReportedAsSuch(t *testing.T) {
	r := newRunnerIn(t, t.TempDir())
	docker := filepath.Join(r.Home, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\nexec cat /dev/zero\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	r.D = &dockerx.Docker{Bin: docker}
	r.Cfg.MinFreeDiskMB = 0
	f, err := r.Tmp.Create("dump")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Remove()
	w := &guardWriter{f: f, dir: r.Tmp.Dir, minFree: 1 << 62}
	in := &dbs.Instance{Kind: dbs.Postgres, C: &dockerx.Container{Name: "db"}}
	err = dbs.AdapterFor(dbs.Postgres).DumpDB(context.Background(), &dbs.Env{D: r.D, Cfg: r.Cfg}, in, "app", w)
	if !errors.Is(err, ErrLocalDisk) || classify(err) != status.ErrDiskSpace {
		t.Fatalf("err = %v, code %s", err, classify(err))
	}
}

// The inventory archive can be produced while another job annotates its source. Run with -race.
func TestSQLiteNotesDoNotRaceWithTheInventory(t *testing.T) {
	r := newRunnerIn(t, t.TempDir())
	installFakeTool(t, "sqlite3", `case "$*" in
*.backup*) for a; do last=$a; done; cp "$TEST_DB" "${last##* }" ;;
*integrity_check*) echo 'no such collation sequence: unicase'; exit 1 ;;
esac`)
	db := filepath.Join(r.Home, "app.db")
	writeSQLiteFixture(t, db, false)
	t.Setenv("TEST_DB", db)
	s := &model.Source{ID: "sqlite-a", Kind: model.KindSQLite, Path: db}
	r.Inv = &discover.Inventory{Sources: []*model.Source{s}}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				r.inventorySources()
			}
		}
	}()
	for range 5 {
		p, err := r.prepSQLite(context.Background(), s)
		if err != nil {
			t.Fatal(err)
		}
		p.cleanup()
		time.Sleep(time.Millisecond)
	}
	close(stop)
	wg.Wait()
	if len(s.Notes) != 5 {
		t.Fatalf("notes = %v", s.Notes)
	}
}
