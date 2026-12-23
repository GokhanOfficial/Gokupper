package repo

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gokupper/internal/config"
	"gokupper/internal/rclone"
)

// wrapRclone replaces the client's binary with a script that logs every subcommand, runs hook
// (which sees the rclone arguments as "$@") and then the real rclone.
func wrapRclone(t *testing.T, r *Repo, hook string) (calls func() []string) {
	t.Helper()
	bin, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone missing")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	script := "#!/bin/sh\nSTATE='" + dir + "'\nwhile [ \"$1\" = --config ]; do shift 2; done\necho \"$1\" >> '" + log + "'\n" + hook + "\nexec '" + bin + "' \"$@\"\n"
	r.RC.Bin = filepath.Join(dir, "rclone")
	if err := os.WriteFile(r.RC.Bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return func() []string {
		b, _ := os.ReadFile(log)
		os.Remove(log)
		return strings.Fields(string(b))
	}
}

// Every rclone process takes seconds on a cloud remote, so the number of processes must not grow
// with the number of sets.
func TestRepositoryCommandsUseFewProcesses(t *testing.T) {
	ctx := context.Background()
	r, root := localRepo(t)
	var newest SetInfo
	for day := 1; day <= 12; day++ {
		newest = set(day, true)
		writeCompleteSet(t, root, newest)
	}
	writeCompleteSetAt(t, root, SetPathFor(set(13, true).ID, true), set(13, true))
	calls := wrapRclone(t, r, "")

	sets, err := r.ListSets(ctx)
	if err != nil || len(sets) != 12 || sets[11].ID != newest.ID || !sets[0].Marker || !sets[0].Complete {
		t.Fatalf("ListSets = %+v, %v", sets, err)
	}
	if got := calls(); len(got) != 1 {
		t.Errorf("ListSets ran %v, want one process", got)
	}

	loaded := 0
	err = r.LoadSets(ctx, sets, func(s SetInfo, l Loaded) error {
		if l.Err != nil || l.Manifest.SetID != s.ID {
			t.Errorf("set %s: %v", s.ID, l.Err)
		}
		loaded++
		return nil
	})
	if err != nil || loaded != 12 {
		t.Fatalf("loaded %d sets, %v", loaded, err)
	}
	if got := calls(); len(got) != 1 {
		t.Errorf("LoadSets ran %v, want one process", got)
	}

	plan, err := r.ApplyRetention(ctx, config.Retention{Daily: 10, PartialDaily: 1}, false, nil)
	if err != nil || len(plan.Keep) != 10 || len(plan.Delete) != 2 {
		t.Fatalf("plan = %+v, %v", plan, err)
	}
	got := calls()
	purges := 0
	for _, c := range got {
		if c == "purge" {
			purges++
		}
	}
	if purges != 2 || len(got)-purges > 4 {
		t.Errorf("retention of 12 sets ran %v", got)
	}
	if left, err := r.ListSets(ctx); err != nil || len(left) != 10 {
		t.Fatalf("%d sets left, %v", len(left), err)
	}
}

func TestVerifyRemote(t *testing.T) {
	ctx := context.Background()
	const noHash = `if [ "$1" = hashsum ]; then echo 'hash unsupported: hash type not supported' >&2; exit 1; fi`
	data := []byte("archive bytes")
	for _, tc := range []struct {
		name, hook string
		size       int64
		sum        string
		mode       string
		wantErr    string
		cats       int
	}{
		{"backend hash", "", 13, Sum(data), "backend-sha256", "", 0},
		{"backend hash differs", "", 13, Sum(nil), "", "sha256 mismatch", 0},
		{"re-read", noHash, 13, Sum(data), "reread-sha256", "", 1},
		{"re-read differs", noHash, 13, Sum(nil), "", "sha256 mismatch", 1},
		{"wrong size", noHash, 12, Sum(data), "", "size mismatch", 1},
		{"read breaks off once", noHash + `
if [ "$1" = cat ] && mkdir "$STATE/broken" 2>/dev/null; then echo part; echo 'connection reset by peer' >&2; exit 1; fi`,
			13, Sum(data), "reread-sha256", "", 2},
		{"read never works", noHash + `
if [ "$1" = cat ]; then echo 'connection reset by peer' >&2; exit 1; fi`, 13, Sum(data), "", "connection reset", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, root := localRepo(t)
			r.RC.Retries, r.RC.Backoff = 1, time.Millisecond
			if err := os.WriteFile(filepath.Join(root, "a.tar.gz"), data, 0o600); err != nil {
				t.Fatal(err)
			}
			calls := wrapRclone(t, r, tc.hook)
			mode, err := r.VerifyRemote(ctx, "a.tar.gz", tc.size, tc.sum)
			if mode != tc.mode || (err == nil) != (tc.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("mode = %q, err = %v", mode, err)
			}
			if err != nil && !errors.Is(err, ErrVerification) {
				t.Errorf("%v is not marked as a verification error", err)
			}
			cats := 0
			for _, c := range calls() {
				if c == "cat" {
					cats++
				}
			}
			if cats != tc.cats {
				t.Errorf("%d reads, want %d", cats, tc.cats)
			}
		})
	}
	t.Run("missing", func(t *testing.T) {
		r, _ := localRepo(t)
		if _, err := r.VerifyRemote(ctx, "a.tar.gz", 1, Sum(nil)); !errors.Is(err, rclone.ErrNotFound) || !errors.Is(err, ErrVerification) {
			t.Fatalf("err = %v", err)
		}
	})
}

// A crypt remote never has SHA-256 hashes, so it is asked only once per run.
func TestUnsupportedHashIsRemembered(t *testing.T) {
	r, root := localRepo(t)
	if err := os.WriteFile(filepath.Join(root, "a"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := wrapRclone(t, r, `if [ "$1" = hashsum ]; then echo 'hash unsupported: hash type not supported' >&2; exit 1; fi`)
	for range 3 {
		if _, err := r.VerifyRemote(context.Background(), "a", 1, Sum([]byte("x"))); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Join(calls(), " "); got != "hashsum cat cat cat" {
		t.Fatalf("calls = %s", got)
	}
}

// A set that is deleted while the repository is listed must not make it look empty.
func TestVanishingSetIsNotAnEmptyRepository(t *testing.T) {
	r, root := localRepo(t)
	if sets, err := r.ListSets(context.Background()); err != nil || len(sets) != 0 {
		t.Fatalf("a repository without sets: %v, %v", sets, err)
	}
	writeCompleteSet(t, root, set(1, true))
	wrapRclone(t, r, `if [ "$2" = -R ]; then echo 'directory not found' >&2; exit 3; fi`)
	if sets, err := r.ListSets(context.Background()); err == nil {
		t.Fatalf("got %v without an error", sets)
	}
}

func TestDocumentsLeaveNothingBehind(t *testing.T) {
	r, root := localRepo(t)
	r.TmpDir = t.TempDir()
	s := set(1, true)
	writeCompleteSet(t, root, s)
	if _, _, err := r.LoadManifest(context.Background(), s.ID); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(r.TmpDir); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}
