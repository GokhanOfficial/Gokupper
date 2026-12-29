package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gokupper/internal/model"
	"gokupper/internal/repo"
	"gokupper/internal/status"
)

func (w *world) databases(n int) {
	w.t.Helper()
	b, err := os.ReadFile(w.data + "/projects/beta/app.db")
	if err != nil {
		w.t.Fatal(err)
	}
	for i := 1; i < n; i++ {
		p := fmt.Sprintf("%s/projects/beta/chat-%03d.db", w.data, i)
		if err := os.WriteFile(p, b, 0640); err != nil {
			w.t.Fatal(err)
		}
	}
}

func (w *world) sqliteCalls(hook string) func(string) int {
	w.t.Helper()
	real, err := exec.LookPath("rclone")
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Setenv("REAL_RCLONE", real)
	w.t.Setenv("EVENTS", w.root+"/events")
	w.stubTool("rclone", `#!/bin/sh
if [ "$1" = hashsum ]; then echo 'hash type not supported' >&2; exit 1; fi
case "$2" in */sqlite/*.tar.gz)
 echo "$1" >> "$EVENTS"
 `+hook+`
 ;; esac
exec "$REAL_RCLONE" "$@"
`)
	return func(sub string) int {
		b, err := os.ReadFile(w.root + "/events")
		if err != nil {
			w.t.Fatal(err)
		}
		n := 0
		for _, line := range strings.Fields(string(b)) {
			if line == sub {
				n++
			}
		}
		return n
	}
}

func (w *world) readDoc(path string, v any) []byte {
	w.t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		w.t.Fatal(err)
	}
	return b
}

func TestSQLiteBundleProcessBudget(t *testing.T) {
	w := newWorld(t)
	const count = 320
	w.databases(count)
	calls := w.sqliteCalls("")
	if out, err := w.run("backup"); err != nil {
		t.Fatal(err, out)
	}
	dir := w.remote + "/gokupper/sets/" + w.latest()
	var m model.Manifest
	doc := w.readDoc(dir+"/manifest.json", &m)
	// Legacy readers ignored numeric versions. Their actual field type must fail.
	var old struct {
		FormatVersion int `json:"format_version"`
	}
	if err := json.Unmarshal(doc, &old); err == nil || !strings.Contains(err.Error(), "format_version") {
		t.Fatalf("old reader: %v", err)
	}
	var commit model.Complete
	w.readDoc(dir+"/complete.json", &commit)
	var state status.Status
	w.readDoc(w.home+"/status.json", &state)
	var total int64
	n := 0
	for _, g := range model.Archives(m.Results) {
		total += g[0].Archive.Size
		if g[0].Source.Kind != model.KindSQLite {
			continue
		}
		for _, r := range g {
			if r.Archive.Member == nil || len(r.Archive.Member.SHA256) != 64 || r.Archive.VerifyMode != "reread-sha256" {
				t.Fatalf("member: %+v", r.Archive)
			}
			n++
		}
	}
	if n != count || calls("rcat") != 2 || calls("cat") != 2 {
		t.Fatalf("%d sources, uploads %d, reads %d", n, calls("rcat"), calls("cat"))
	}
	run := state.Runs[0]
	if *state.Discovery.SQLiteBackedUp != count || run.SourcesOK != count+4 || run.Archives != 6 || run.TotalBytes != total || commit.ArchiveCount != 6 || commit.TotalSize != total {
		t.Fatalf("incorrect totals: %+v %+v", run, commit)
	}
	if out, err := w.run("list"); err != nil || !strings.Contains(out, "6 archives") {
		t.Fatal(err, out)
	}
	if out, err := w.run("verify"); err != nil || calls("cat") != 4 {
		t.Fatal(err, out)
	}
	if out, err := w.run("restore", "--files-only", "--root", w.root+"/out", "--yes"); err != nil || calls("cat") != 6 || len(w.report().Restored) < count {
		t.Fatal(err, out)
	}
}

func TestSQLiteBundleRetryAndSelectedRestore(t *testing.T) {
	w := newWorld(t)
	w.databases(3)
	w.configure(func(c map[string]any) { c["timeouts"].(map[string]any)["retries"] = 1 })
	calls := w.sqliteCalls(`
 if [ "$1" = rcat ] && mkdir "$EVENTS.once" 2>/dev/null; then
  head -c 10 | "$REAL_RCLONE" "$@"
  exit 1
 fi`)
	if out, err := w.run("backup"); err != nil {
		t.Fatal(err, out)
	}
	if calls("rcat") != 2 || calls("cat") != 1 || calls("deletefile") != 1 {
		t.Fatal("failed upload was not cleaned up and retried once")
	}
	latest := w.latest()
	var m model.Manifest
	w.readDoc(w.remote+"/gokupper/sets/"+latest+"/manifest.json", &m)
	var ids []string
	for _, r := range m.Results {
		if r.Archive != nil && r.Archive.Member != nil {
			ids = append(ids, r.Source.ID)
		}
	}
	if len(ids) != 3 {
		t.Fatalf("members: %v", ids)
	}
	root := w.root + "/out"
	args := []string{"restore", "--source", ids[1], "--yes", "--root", root, "--files-only"}
	if out, err := w.run(args...); err != nil {
		t.Fatal(err, out)
	}
	files, _ := filepath.Glob(root + w.data + "/projects/beta/*.db")
	if len(files) != 1 || !strings.HasSuffix(files[0], "chat-001.db") {
		t.Fatalf("selected files: %v", files)
	}
	if st, err := os.Stat(files[0]); err != nil || st.Mode().Perm() != 0640 {
		t.Fatalf("mode: %v %v", st, err)
	}
	if err := os.WriteFile(files[0], []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := w.run(append(args, "--resume")...); exitCode(err) != 3 || !strings.Contains(out, "KEPT") || w.report().Kept[ids[1]].Count != 1 {
		t.Fatal(err, out)
	}
	if out, err := w.run(append(args, "--overwrite")...); err != nil {
		t.Fatal(err, out)
	}
	if out, err := exec.Command("sqlite3", files[0], "select count(*) from t").Output(); err != nil || string(out) != "3\n" {
		t.Fatal(err, string(out))
	}
	if out, err := w.run("backup", "--source", ids[0], "--source", ids[1]); err != nil || w.latest() != latest {
		t.Fatal(err, out)
	}
	var state status.Status
	w.readDoc(w.home+"/status.json", &state)
	run := state.Runs[len(state.Runs)-1]
	if run.Archives != 1 || run.SourcesOK != 2 || *state.Discovery.SQLiteDetected != 3 || *state.Discovery.SQLiteBackedUp != 2 || *state.Discovery.SourcesFailed != 0 {
		t.Fatalf("partial run: %+v discovery: %+v", run, state.Discovery)
	}
	dirs, err := os.ReadDir(w.remote + "/gokupper/partial")
	if err != nil || len(dirs) != 1 {
		t.Fatal(err, dirs)
	}
	id := dirs[0].Name()
	if out, err := w.run("verify", "--set", id); err != nil || !strings.Contains(out, "1 archives") {
		t.Fatal(err, out)
	}
	if out, err := w.run("restore", "--set", id, "--files-only", "--root", w.root+"/partial", "--yes"); err != nil || len(w.report().Restored) != 2 {
		t.Fatal(err, out)
	}
}

func TestSQLiteBundleIncompleteParent(t *testing.T) {
	for _, damage := range []string{"corrupt database", "missing upload"} {
		t.Run(damage, func(t *testing.T) {
			w := newWorld(t)
			w.databases(3)
			if damage == "corrupt database" {
				w.damageSQLite()
			} else {
				w.configure(func(c map[string]any) { c["verify_upload"] = "size" })
				w.sqliteCalls(`if [ "$1" = rcat ]; then cat >/dev/null; exit 0; fi`)
			}
			if out, err := w.run("backup"); exitCode(err) != 3 || w.latest() != "" {
				t.Fatal(err, out)
			}
			id := w.sets()[0]
			dir := w.remote + "/gokupper/sets/" + id
			var m model.Manifest
			w.readDoc(dir+"/manifest.json", &m)
			var listing string
			for _, r := range m.Results {
				if r.Source.Kind == model.KindProject && r.Source.Name == "beta" {
					out, err := exec.Command("tar", "tzf", dir+"/"+r.Archive.Path).Output()
					if err != nil {
						t.Fatal(err)
					}
					listing = string(out)
				}
			}
			if !strings.Contains(listing, "/app.db") || strings.Contains(listing, "chat-") != (damage == "missing upload") {
				t.Fatalf("parent: %s", listing)
			}
			if damage == "missing upload" {
				return
			}
			root := w.root + "/out"
			out, err := w.run("restore", "--set", id, "--allow-incomplete", "--files-only", "--yes", "--root", root)
			if exitCode(err) != 3 || !strings.Contains(out, "NOT RESTORED") || len(w.report().Missing) != 1 {
				t.Fatal(err, out)
			}
			if b, err := exec.Command("sqlite3", root+w.data+"/projects/beta/chat-001.db", "select count(*) from t").Output(); err != nil || string(b) != "3\n" {
				t.Fatal(err, string(b))
			}
		})
	}
}

// Keep the outer hash and all commit documents valid, leaving just one
// member digest wrong. Even --source must refuse before touching its target.
func TestSQLiteBundleMemberDigest(t *testing.T) {
	w := newWorld(t)
	w.databases(2)
	if out, err := w.run("backup"); err != nil {
		t.Fatal(err, out)
	}
	dir := w.remote + "/gokupper/sets/" + w.latest()
	var m model.Manifest
	w.readDoc(dir+"/manifest.json", &m)
	var cs repo.Checksums
	w.readDoc(dir+"/checksums.json", &cs)
	var comp model.Complete
	w.readDoc(dir+"/complete.json", &comp)
	write := func(name string, v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir+"/"+name, b, 0600); err != nil {
			t.Fatal(err)
		}
		return repo.Sum(b)
	}
	var id string
	for _, r := range m.Results {
		if r.Archive != nil && r.Archive.Member != nil {
			id = r.Source.ID
			r.Archive.Member.SHA256 = strings.Repeat("0", 64)
			break
		}
	}
	comp.ManifestSHA256 = write("manifest.json", m)
	cs.ManifestSHA256 = comp.ManifestSHA256
	comp.ChecksumsSHA = write("checksums.json", cs)
	write("complete.json", comp)
	root := w.root + "/out"
	for _, args := range [][]string{{"verify"}, {"restore", "--yes", "--source", id, "--root", root, "--files-only"}} {
		if out, err := w.run(args...); err == nil || !strings.Contains(out, "sha256 mismatch for SQLite member "+id) {
			t.Fatal(err, out)
		}
	}
	if _, err := os.Stat(root + w.data + "/projects/beta/app.db"); !os.IsNotExist(err) {
		t.Fatal("wrote an unverified member")
	}
}

// A failed destination leaves its peer installed and journaled. Resume
// rechecks that peer while filling the original gap.
func TestSQLiteBundleResume(t *testing.T) {
	w := newWorld(t)
	w.databases(2)
	if out, err := w.run("backup"); err != nil {
		t.Fatal(err, out)
	}
	root := w.root + "/out"
	dir := root + w.data + "/projects/beta/"
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	log := dir + "app.db-wal"
	if err := os.WriteFile(log, []byte("existing"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"restore", "--yes", "--files-only", "--root", root}
	if out, err := w.run(args...); exitCode(err) != 1 || !strings.Contains(out, "NOT RESTORED") {
		t.Fatal(err, out)
	}
	peer := dir + "chat-001.db"
	if _, err := os.Stat(peer); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(peer, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := w.run(append(args, "--resume")...); exitCode(err) != 3 || !strings.Contains(out, "resuming:") || !strings.Contains(out, "KEPT") {
		t.Fatal(err, out)
	}
	if b, err := os.ReadFile(peer); err != nil || string(b) != "changed" {
		t.Fatal("resume replaced changed data")
	}
	if out, err := exec.Command("sqlite3", dir+"app.db", "select count(*) from t").Output(); err != nil || string(out) != "3\n" {
		t.Fatal(err, string(out))
	}
}

func TestSQLiteLegacySetAndLargeDatabase(t *testing.T) {
	w := newWorld(t)
	if out, err := w.run("backup"); err != nil {
		t.Fatal(err, out)
	}
	old := w.latest()
	var legacy struct {
		FormatVersion int `json:"format_version"`
	}
	w.readDoc(w.remote+"/gokupper/sets/"+old+"/manifest.json", &legacy)
	if legacy.FormatVersion != 1 {
		t.Fatalf("singleton format %d", legacy.FormatVersion)
	}
	if out, err := w.run("verify", "--set", old); err != nil {
		t.Fatal(err, out)
	}
	root := w.root + "/out"
	if out, err := w.run("restore", "--set", old, "--files-only", "--root", root, "--yes"); err != nil {
		t.Fatal(err, out)
	}
	if out, err := exec.Command("sqlite3", root+w.data+"/projects/beta/app.db", "select count(*) from t").Output(); err != nil || string(out) != "3\n" {
		t.Fatal(err, string(out))
	}
	w.databases(2)
	if out, err := exec.Command("sqlite3", w.data+"/projects/beta/large.db", "create table t(b); insert into t values(zeroblob(8388608));").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	if out, err := w.run("backup"); err != nil {
		t.Fatal(err, out)
	}
	var m model.Manifest
	w.readDoc(w.remote+"/gokupper/sets/"+w.latest()+"/manifest.json", &m)
	var standalone, bundled int
	for _, r := range m.Results {
		if r.Source.Kind != model.KindSQLite {
			continue
		}
		if r.Archive.Member != nil {
			bundled++
		} else if r.Source.Name == "large.db" {
			standalone++
		}
	}
	if standalone != 1 || bundled != 2 {
		t.Fatalf("standalone large=%d bundled=%d", standalone, bundled)
	}
	// The newer bundled set must pass retention's archive check before
	// the older set can expire.
	if newest := w.latest(); newest == "" || (old[:10] == newest[:10] && len(w.sets()) != 1) {
		t.Fatal("retention did not expire the older set")
	}
	if out, err := w.run("verify"); err != nil {
		t.Fatal(err, out)
	}
}
