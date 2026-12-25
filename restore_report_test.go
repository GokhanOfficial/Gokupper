package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type restoreReport struct {
	SetID        string `json:"set_id"`
	SetComplete  bool   `json:"set_complete"`
	Result       string
	Restored     []string
	Missing      []struct{ ID, Kind, Name, Reason string }
	NotAttempted []struct{ ID, Kind, Name, Reason string } `json:"not_attempted"`
	Kept         map[string]struct {
		Count    int
		Examples []string
	}
}

func (w *world) report() restoreReport {
	w.t.Helper()
	p := filepath.Join(w.home, "state", "last-restore.json")
	b, err := os.ReadFile(p)
	if err != nil {
		w.t.Fatal(err)
	}
	if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0o600 {
		w.t.Errorf("the report names paths, its mode is %v (%v)", st.Mode(), err)
	}
	var r restoreReport
	if err := json.Unmarshal(b, &r); err != nil {
		w.t.Fatal(err)
	}
	return r
}

func exitCode(err error) int {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	if err != nil {
		return -1
	}
	return 0
}

// damageSQLite makes the backup of app.db fail while the project around it stays readable.
func (w *world) damageSQLite() {
	w.t.Helper()
	p := filepath.Join(w.data, "projects", "beta", "app.db")
	for _, suffix := range []string{"-wal", "-shm"} {
		os.Remove(p + suffix)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		w.t.Fatal(err)
	}
	for i := 100; i < len(b); i++ {
		b[i] = 0xa5
	}
	if err := os.WriteFile(p, b, 0o644); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) edit(path string, change func(string) string) {
	w.t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(change(string(b))), 0o600); err != nil {
		w.t.Fatal(err)
	}
}

// One source that cannot be backed up must not make the rest of the set unreachable, and a set
// with a gap must never be mistaken for a complete one.
func TestIncompleteSetNeedsExplicitConsent(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	if out, err := w.run("backup"); err != nil {
		t.Fatal(out)
	}
	good := w.latest()
	w.damageSQLite()
	if err := os.WriteFile(w.data+"/projects/beta/b.txt", []byte("newer"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := w.run("backup"); exitCode(err) != 3 {
		t.Fatalf("backup with a damaged database: %v\n%s", err, out)
	}
	sets := w.sets()
	if len(sets) != 2 || w.latest() != good {
		t.Fatalf("sets = %v, latest = %s", sets, w.latest())
	}
	bad := sets[1]
	dir := filepath.Join(w.remote, "gokupper", "sets", bad)
	dest := filepath.Join(w.root, "restored")
	restore := func(args ...string) (string, int) {
		out, err := w.run(append([]string{"restore", "--files-only", "--yes", "--root", dest}, args...)...)
		return out, exitCode(err)
	}
	refused := func(what string, want []string, args ...string) {
		t.Helper()
		out, code := restore(args...)
		if code != 1 {
			t.Errorf("%s: exit %d, want 1\n%s", what, code, out)
		}
		for _, s := range want {
			if !strings.Contains(out, s) {
				t.Errorf("%s: the error does not mention %q:\n%s", what, s, out)
			}
		}
		if _, err := os.Stat(dest); !os.IsNotExist(err) {
			t.Fatalf("%s: a refused restore wrote files", what)
		}
	}
	refused("no consent", []string{"--allow-incomplete", good}, "--set", bad)
	refused("no set named", []string{"--set"}, "--allow-incomplete")
	refused("latest", []string{"--set"}, "--latest", "--allow-incomplete")

	// Consent covers the gap, not damage.
	for _, tc := range []struct {
		name, file, want string
		change           func(string) string
	}{
		{"manifest", "manifest.json", "manifest checksum mismatch", func(s string) string { return strings.Replace(s, "beta", "bata", 1) }},
		{"manifest of an older version", "manifest.json", "manifest belongs to a different set", func(s string) string { return strings.Replace(s, bad, good, 1) }},
		{"checksums", "checksums.json", "disagrees with manifest", func(s string) string {
			i := strings.Index(s, `"sha256": "`) + len(`"sha256": "`)
			return s[:i] + strings.Repeat("0", 64) + s[i+64:]
		}},
	} {
		p, c := filepath.Join(dir, tc.file), filepath.Join(dir, "checksums.json")
		before, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		sums, err := os.ReadFile(c)
		if err != nil {
			t.Fatal(err)
		}
		w.edit(p, tc.change)
		if strings.Contains(tc.name, "older") {
			w.edit(c, func(s string) string { return strings.Replace(s, `"manifest_sha256"`, `"unknown"`, 1) })
		}
		refused("damaged "+tc.name, []string{tc.want}, "--set", bad, "--allow-incomplete")
		if err := os.WriteFile(c, sums, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, before, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	complete := filepath.Join(dir, "complete.json")
	if err := os.WriteFile(complete, []byte(`{"set_id":"`+bad+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	refused("invalid complete.json", []string{"checksum mismatch"}, "--set", bad, "--allow-incomplete")
	if err := os.Remove(complete); err != nil {
		t.Fatal(err)
	}

	out, code := restore("--set", bad, "--allow-incomplete")
	if code != 3 || !strings.Contains(out, "INCOMPLETE") || !strings.Contains(out, "NOT RESTORED: sqlite app.db") {
		t.Fatalf("restore of an incomplete set: exit %d, want 3\n%s", code, out)
	}
	if b, _ := os.ReadFile(dest + w.data + "/projects/beta/b.txt"); string(b) != "newer" {
		t.Errorf("b.txt = %q", b)
	}
	r := w.report()
	if r.SetID != bad || r.SetComplete || r.Result != "incomplete" || len(r.Missing) != 1 || r.Missing[0].Name != "app.db" || !strings.Contains(r.Missing[0].Reason, "raw copy") {
		t.Errorf("report = %+v", r)
	}
	if g := w.general(); g["last_restore_result"] != "incomplete" || g["last_restore_test_at"] != nil {
		t.Errorf("status = %v", g)
	}
	id := r.Missing[0].ID
	if out, code := restore("--set", bad, "--allow-incomplete", "--source", id); code != 1 || !strings.Contains(out, "no archive of source "+id) {
		t.Errorf("--source of a missing source: exit %d\n%s", code, out)
	}
	if w.latest() != good {
		t.Error("the restore changed latest.json")
	}
	if out, err := w.run("restore", "--files-only", "--yes", "--root", filepath.Join(w.root, "latest")); err != nil || !strings.Contains(out, "restore set "+good) {
		t.Errorf("the default is no longer the newest complete set: %v\n%s", err, out)
	}
}

// remoteVolumeDocker is a host with one volume that Gokupper cannot read.
const remoteVolumeDocker = `#!/bin/sh
case "$1:$2" in
version:*) echo 29.0 ;;
volume:ls) echo mediashare ;;
volume:inspect) echo '[{"Name":"mediashare","Driver":"local","Mountpoint":"/nonexistent","Options":{"type":"nfs","device":":/x","o":"addr=192.0.2.1"}}]' ;;
esac
`

// A complete set can contain sources that no backup can read. Every way to run a restore says so.
func TestRestoreNamesWhatTheBackupDoesNotHave(t *testing.T) {
	w := newWorld(t)
	w.stubTool("docker", remoteVolumeDocker)
	w.configure(func(cfg map[string]any) { cfg["discovery"].(map[string]any)["docker"] = true })
	// Not a database: its project archives it, so this one is no gap.
	if err := os.WriteFile(w.data+"/projects/beta/notes.sqlite", []byte("plain text, no SQLite header"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := w.run("backup"); err != nil {
		t.Fatal(out)
	}
	archives, err := filepath.Glob(filepath.Join(w.remote, "gokupper", "sets", w.latest(), "sqlite", "*.tar.gz"))
	if err != nil || len(archives) != 1 {
		t.Fatalf("SQLite archives: %v, %v", archives, err)
	}
	original, err := os.ReadFile(archives[0])
	if err != nil {
		t.Fatal(err)
	}
	const gap = "NOT RESTORED: volume mediashare"
	check := func(what string, code int, args ...string) string {
		t.Helper()
		out, err := w.run(append([]string{"restore", "--yes", "--overwrite"}, args...)...)
		if exitCode(err) != code || !strings.Contains(out, gap) || strings.Contains(out, "notes.sqlite") {
			t.Fatalf("%s: exit %d, want %d and %q\n%s", what, exitCode(err), code, gap, out)
		}
		if r := w.report(); len(r.Missing) != 1 || r.Missing[0].Name != "mediashare" {
			t.Fatalf("%s: report = %+v", what, r)
		}
		return out
	}
	w.edit(archives[0], func(s string) string { return s[:len(s)/2] + "\x00\x01\x02\x03" + s[len(s)/2+4:] })
	out := check("failed restore", 1)
	if !strings.Contains(out, "NOT RESTORED: sqlite app.db") || !strings.Contains(out, "NOT RESTORED: config") {
		t.Errorf("the failed source and the ones behind it are not listed:\n%s", out)
	}
	if err := os.WriteFile(archives[0], original, 0o600); err != nil {
		t.Fatal(err)
	}
	check("--resume", 3, "--resume")
	check("--yes", 3)
	if g := w.general(); g["last_restore_result"] != "incomplete" {
		t.Errorf("last_restore_result = %v", g["last_restore_result"])
	}
	// The volume was not asked for here.
	if out, err := w.run("restore", "--yes", "--files-only", "--root", filepath.Join(w.root, "drill")); err != nil || strings.Contains(out, gap) {
		t.Errorf("--files-only: %v\n%s", err, out)
	}
}

// Files that differ from the backup stay without --overwrite, but not without a word.
func TestRestoreReportsKeptFiles(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	if out, err := w.run("backup"); err != nil {
		t.Fatal(out)
	}
	dest := filepath.Join(w.root, "restored")
	args := []string{"restore", "--files-only", "--yes", "--root", dest}
	for range 2 { // identical files are not worth a report
		if out, err := w.run(args...); err != nil || strings.Contains(out, "KEPT") || len(w.report().Kept) != 0 {
			t.Fatalf("restore: %v\n%s", err, out)
		}
	}
	file, db := dest+w.data+"/projects/beta/b.txt", dest+w.data+"/projects/beta/app.db"
	if err := os.WriteFile(file, []byte("BETA"), 0o644); err != nil { // same size
		t.Fatal(err)
	}
	if out, err := w.run(args...); err != nil || !strings.Contains(out, file) {
		t.Fatalf("keeping project files is the documented default, not a failure: %v\n%s", err, out)
	}
	if out, err := exec.Command("sqlite3", db, "insert into t values(4)").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	tested := w.general()["last_restore_test_at"]
	out, err := w.run(args...)
	if exitCode(err) != 3 || w.report().Result != "incomplete" {
		t.Fatalf("exit %d, want 3 because the database was kept\n%s", exitCode(err), out)
	}
	if now := w.general()["last_restore_test_at"]; now != tested {
		t.Errorf("a rehearsal that kept existing data counts as a restore test: %v, %v", tested, now)
	}
	kept := map[string]bool{}
	for _, k := range w.report().Kept {
		for _, p := range k.Examples {
			kept[p] = true
		}
	}
	if len(kept) != 2 || !kept[file] || !kept[db] || !strings.Contains(out, file) || !strings.Contains(out, db) {
		t.Errorf("kept = %v, want %s and %s\n%s", kept, file, db, out)
	}
	if b, _ := os.ReadFile(file); string(b) != "BETA" {
		t.Errorf("the existing file was replaced: %q", b)
	}
	if out, err := w.run(append(args, "--overwrite")...); err != nil || strings.Contains(out, "KEPT") {
		t.Fatalf("--overwrite: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(file); string(b) != "beta" {
		t.Errorf("--overwrite left %q", b)
	}
}

// A failure stops the restore before the next phase, as the README promises.
func TestFailedPhaseStopsTheRestore(t *testing.T) {
	w := newWorld(t)
	log := filepath.Join(w.root, "docker-commands")
	t.Setenv("GOKUPPER_TEST_DOCKER_LOG", log)
	w.stubTool("docker", strings.Replace(remoteVolumeDocker, "case ", "echo \"$*\" >> \"$GOKUPPER_TEST_DOCKER_LOG\"\ncase ", 1))
	w.configure(func(cfg map[string]any) { cfg["discovery"].(map[string]any)["docker"] = true })
	if out, err := w.run("backup"); err != nil {
		t.Fatal(out)
	}
	alpha := filepath.Join(w.remote, "gokupper", "sets", w.latest(), "projects", w.sourceID("alpha-secretname")+".tar.gz")
	w.edit(alpha, func(s string) string { return s[:len(s)/2] + "\x00\x01\x02\x03" + s[len(s)/2+4:] })
	beta := w.data + "/projects/beta"
	if err := os.RemoveAll(beta); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	out, err := w.run("restore", "--yes")
	if exitCode(err) != 1 || !strings.Contains(out, "sha256 mismatch") {
		t.Fatalf("exit %d\n%s", exitCode(err), out)
	}
	if b, _ := os.ReadFile(beta + "/b.txt"); string(b) != "beta" {
		t.Errorf("an independent source of the failed phase was not restored: %q", b)
	}
	if _, err := os.Stat(beta + "/app.db"); !os.IsNotExist(err) {
		t.Errorf("the SQLite phase ran after the files phase had failed: %v", err)
	}
	if b, err := os.ReadFile(log); err == nil && !strings.HasPrefix(string(b), "compose version") {
		t.Errorf("Docker was used after a failure:\n%s", b)
	}
	if n := len(w.report().NotAttempted); n != 3 { // alpha, app.db and the configuration
		t.Errorf("%d sources listed, want 3: %+v", n, w.report().NotAttempted)
	}
}
