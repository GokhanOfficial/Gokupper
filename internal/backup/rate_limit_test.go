package backup

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"gokupper/internal/config"
	"gokupper/internal/model"
	"gokupper/internal/rclone"
	"gokupper/internal/repo"
)

func shortArchiveCooldown(t *testing.T, cooldown time.Duration) {
	t.Helper()
	originalBackoff := archiveBackoff
	archiveBackoff = func(base, cur time.Duration, err error) time.Duration {
		return min(rclone.NextBackoff(base, cur, err), cooldown)
	}
	t.Cleanup(func() { archiveBackoff = originalBackoff })
}

func TestBackupDefersRateLimitedArchive(t *testing.T) {
	const cooldown = 350 * time.Millisecond
	shortArchiveCooldown(t, cooldown)
	realRclone, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone missing")
	}
	for _, tc := range []struct {
		name      string
		mode      string
		retries   int
		lastEvent string
		complete  bool
	}{
		{"regular retry", "once", 1, "", true},
		{"deferred recovery", "once", 0, "recovered", true},
		{"deferred failure", "always", 0, "failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRunnerIn(t, t.TempDir())
			r.Cfg.Discovery.Docker = false
			r.Cfg.MaxConcurrent = 2
			r.Cfg.Timeouts.Retries = tc.retries
			r.Cfg.Timeouts.BackoffSeconds = 1
			root := filepath.Join(r.Home, "projects")
			r.Cfg.HostDirs = []config.HostDir{{Path: root, Mode: "per-child"}}
			for _, name := range []string{"alpha", "beta", "gamma"} {
				dir := filepath.Join(root, name)
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte(name), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("TEST_REAL_RCLONE", realRclone)
			t.Setenv("TEST_EVENTS", filepath.Join(r.Home, "events"))
			t.Setenv("TEST_STATE", r.Home)
			t.Setenv("TEST_MODE", tc.mode)
			installFakeTool(t, "rclone", `
case "$1:$2" in
rcat:*/projects/proj-*.tar.gz)
    if mkdir "$TEST_STATE/first" 2>/dev/null; then
        printf '%s\n' "$2" > "$TEST_STATE/limited"
        echo failed >> "$TEST_EVENTS"
        echo '429 Too Many Requests' >&2
        exit 1
    fi
    if mkdir "$TEST_STATE/second" 2>/dev/null; then
        while [ ! -f "$TEST_STATE/cleaned" ]; do sleep 0.01; done
        echo peer >> "$TEST_EVENTS"
    elif [ "$2" = "$(cat "$TEST_STATE/limited")" ]; then
        if [ "$TEST_MODE" = always ]; then
            echo failed >> "$TEST_EVENTS"
            echo '429 Too Many Requests' >&2
            exit 1
        fi
        echo recovered >> "$TEST_EVENTS"
    else
        echo later >> "$TEST_EVENTS"
        date +%s%N > "$TEST_STATE/later-time"
    fi
    ;;
deletefile:*/projects/proj-*.tar.gz)
    if [ "$2" = "$(cat "$TEST_STATE/limited")" ] && [ ! -f "$TEST_STATE/cleaned" ]; then
        date +%s%N > "$TEST_STATE/limited-time"
        touch "$TEST_STATE/cleaned"
    fi
    if [ ! -f "${2#:local:}" ]; then exit 4; fi
    ;;
esac
exec "$TEST_REAL_RCLONE" "$@"`)

			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			result, err := r.Run(ctx, Options{})
			if err != nil || result == nil || result.Complete != tc.complete {
				if result != nil && result.Manifest != nil {
					for _, src := range result.Manifest.Results {
						if src.Error != "" {
							t.Logf("%s: %s", src.Source.Name, src.Error)
						}
					}
				}
				t.Fatalf("complete = %v, err = %v, want complete = %v", result != nil && result.Complete, err, tc.complete)
			}
			events, err := os.ReadFile(filepath.Join(r.Home, "events"))
			order := strings.Fields(string(events))
			if err != nil || len(order) != 4 || order[0] != "failed" || !strings.Contains(string(events), "later\n") {
				t.Fatalf("archive order = %q, err = %v", events, err)
			}
			if tc.lastEvent != "" && order[3] != tc.lastEvent {
				t.Errorf("deferred archive did not run last: %q", events)
			}
			readTime := func(name string) time.Time {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(r.Home, name))
				if err != nil {
					t.Fatal(err)
				}
				ns, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				return time.Unix(0, ns)
			}
			if delay := readTime("later-time").Sub(readTime("limited-time")); delay < cooldown-100*time.Millisecond {
				t.Errorf("another archive started during the cooldown after %s", delay)
			}
			if got := r.Status.S.General.RetryCount; got != 1 {
				t.Errorf("retry count = %d, want 1", got)
			}
			wantErrors := 0
			if !tc.complete {
				wantErrors = 1
			}
			if got := r.Status.S.General.ErrorCount; got != wantErrors {
				t.Errorf("error count = %d, want %d", got, wantErrors)
			}
			for _, path := range []string{repo.LatestName, repo.SetPath(result.SetID) + "/" + repo.CompleteName} {
				_, err := os.Stat(filepath.Join(r.RC.Base, path))
				if (tc.complete && err != nil) || (!tc.complete && !os.IsNotExist(err)) {
					t.Errorf("unexpected publication of %s: %v", path, err)
				}
			}
		})
	}
}

func TestBackupDefersParentOfRateLimitedSQLiteArchive(t *testing.T) {
	t.Run("standalone", func(t *testing.T) { checkDeferredSQLite(t, false) })
	t.Run("bundle", func(t *testing.T) { checkDeferredSQLite(t, true) })
}

func checkDeferredSQLite(t *testing.T, bundle bool) {
	realRclone, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone missing")
	}
	shortArchiveCooldown(t, 30*time.Millisecond)
	r := newRunnerIn(t, t.TempDir())
	r.Cfg.Discovery.Docker = false
	r.Cfg.Discovery.SQLite = true
	project := filepath.Join(r.Home, "project")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	newSQLiteDB(t, filepath.Join(project, "app.db"))
	if bundle {
		newSQLiteDB(t, filepath.Join(project, "second.db"))
		r.Cfg.VerifyUpload = config.VerifySize
	}
	if err := os.WriteFile(filepath.Join(project, "file.txt"), []byte("example"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.Cfg.HostDirs = []config.HostDir{{Path: project, Mode: "whole"}}
	t.Setenv("TEST_REAL_RCLONE", realRclone)
	t.Setenv("TEST_ATTEMPT", filepath.Join(r.Home, "sqlite-attempt"))
	installFakeTool(t, "rclone", `
case "$1:$2" in
rcat:*/sqlite/*.tar.gz)
    if mkdir "$TEST_ATTEMPT" 2>/dev/null; then
        echo '429 Too Many Requests' >&2
        exit 1
    fi
    ;;
esac
exec "$TEST_REAL_RCLONE" "$@"`)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	result, err := r.Run(ctx, Options{})
	if err != nil || result == nil || !result.Complete {
		t.Fatalf("expected complete backup, got %v, %v", result, err)
	}
	if r.Status.S.General.RetryCount != 1 {
		t.Fatalf("expected one deferred SQLite attempt, got %d retries", r.Status.S.General.RetryCount)
	}
	for _, src := range result.Manifest.Results {
		if src.Source.Kind != model.KindProject || src.Archive == nil {
			continue
		}
		path := filepath.Join(r.RC.Base, repo.SetPath(result.SetID), src.Archive.Path)
		out, err := exec.CommandContext(ctx, "tar", "tzf", path).CombinedOutput()
		if err != nil || !strings.Contains(string(out), "/file.txt\n") || strings.Contains(string(out), "/app.db") || strings.Contains(string(out), "/second.db") {
			t.Fatalf("parent archive must have project files and omit the separately archived database: %v\n%s", err, out)
		}
		return
	}
	t.Fatal("parent project archive missing")
}
