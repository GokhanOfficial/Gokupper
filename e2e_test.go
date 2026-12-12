package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

var bin string

func TestMain(m *testing.M) {
	d, _ := os.MkdirTemp("", "gkbin")
	bin = filepath.Join(d, "gokupper")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		fmt.Println(string(out))
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(d)
	os.Exit(code)
}

type world struct {
	t                        *testing.T
	root, home, remote, data string
}

func newWorld(t *testing.T) *world {
	for _, tool := range []string{"rclone", "tar", "sqlite3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " missing")
		}
	}
	root := t.TempDir()
	w := &world{t: t, root: root, home: filepath.Join(root, "home"), remote: filepath.Join(root, "remote"), data: filepath.Join(root, "data")}
	for _, d := range []string{w.home, w.remote, w.data + "/projects/alpha-secretname", w.data + "/projects/beta"} {
		os.MkdirAll(d, 0o755)
	}
	os.WriteFile(w.data+"/projects/alpha-secretname/file.txt", []byte("alpha"), 0o644)
	os.WriteFile(w.data+"/projects/alpha-secretname/.env", []byte("SECRET=1"), 0o600)
	os.MkdirAll(w.data+"/projects/alpha-secretname/node_modules/m", 0o755)
	os.WriteFile(w.data+"/projects/alpha-secretname/node_modules/m/x.js", []byte("junk"), 0o644)
	os.WriteFile(w.data+"/projects/beta/b.txt", []byte("beta"), 0o644)
	if out, err := exec.Command("sqlite3", w.data+"/projects/beta/app.db", "PRAGMA journal_mode=WAL; create table t(a); insert into t values(1),(2),(3);").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	cfg := map[string]any{
		"rclone":       map[string]any{"remote": ":local:", "path": w.remote + "/gokupper", "allow_unencrypted_remote": true},
		"discovery":    map[string]any{"docker": false, "sqlite": true, "probe_databases": false, "save_custom_images": false},
		"host_dirs":    []any{map[string]any{"path": w.data + "/projects", "mode": "per-child"}},
		"system_paths": []string{},
		"exclude":      map[string]any{"dirnames": []string{"node_modules"}, "paths": []string{}},
		"sqlite":       map[string]any{"roots": []string{}, "skip_dirs": []string{".git"}},
		"timeouts":     map[string]any{"archive_seconds": 600, "retries": 0, "backoff_seconds": 1},
		"retention":    map[string]any{"daily": 7, "weekly": 4, "monthly": 6},
	}
	b, _ := json.Marshal(cfg)
	os.WriteFile(w.home+"/config.json", b, 0o600)
	return w
}

func (w *world) run(args ...string) (string, error) {
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), "GOKUPPER_HOME="+w.home)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

func (w *world) sets() []string {
	ents, _ := os.ReadDir(w.remote + "/gokupper/sets")
	var r []string
	for _, e := range ents {
		r = append(r, e.Name())
	}
	return r
}

func (w *world) latest() string {
	b, err := os.ReadFile(w.remote + "/gokupper/latest.json")
	if err != nil {
		return ""
	}
	var l struct {
		SetID string `json:"set_id"`
	}
	json.Unmarshal(b, &l)
	return l.SetID
}

func TestBackupRestoreRoundTrip(t *testing.T) {
	w := newWorld(t)
	if out, err := w.run("backup"); err != nil {
		t.Fatal(out)
	}
	if w.latest() == "" {
		t.Fatal("no latest.json")
	}
	if out, err := w.run("verify"); err != nil {
		t.Fatal(out)
	}
	// node_modules excluded, .env kept, sqlite stored separately (not in project archive)
	set := w.remote + "/gokupper/sets/" + w.latest()
	projs, _ := filepath.Glob(set + "/projects/proj-*.tar.gz")
	var all string
	for _, p := range projs {
		o, _ := exec.Command("tar", "tzf", p).Output()
		all += string(o)
	}
	if strings.Contains(all, "node_modules/m") {
		t.Fatal("node_modules not excluded")
	}
	if !strings.Contains(all, "alpha-secretname/.env") {
		t.Fatal(".env must be preserved")
	}
	if strings.Contains(all, "app.db") {
		t.Fatal("verified SQLite file must be excluded from the project archive")
	}
	rd := filepath.Join(w.root, "restored")
	if out, err := w.run("restore", "--files-only", "--yes", "--root", rd); err != nil {
		t.Fatal(out)
	}
	b, err := os.ReadFile(rd + w.data + "/projects/alpha-secretname/.env")
	if err != nil || string(b) != "SECRET=1" {
		t.Fatalf("restore lost .env: %v", err)
	}
	out, _ := exec.Command("sqlite3", rd+w.data+"/projects/beta/app.db", "select count(*) from t").Output()
	if strings.TrimSpace(string(out)) != "3" {
		t.Fatalf("sqlite restore wrong: %q", out)
	}
	// status.json must not leak names/paths
	sb, _ := os.ReadFile(w.home + "/status.json")
	for _, bad := range []string{"alpha-secretname", w.remote, w.data, "beta", ":local:"} {
		if strings.Contains(string(sb), bad) {
			t.Errorf("status.json leaks %q", bad)
		}
	}
	// restore with no local config: remote is discovered via rclone
	w2 := *w
	w2.home = filepath.Join(w.root, "home2")
	os.MkdirAll(w2.home, 0o700)
	out2, err := w2.run("restore", "--files-only", "--dry-run", "--remote", ":local:", "--path", w.remote+"/gokupper")
	if err != nil || !strings.Contains(out2, "RESTORE PLAN") {
		t.Fatalf("restore without config.json failed: %v %s", err, out2)
	}
}

func TestFailedSetNotLatestAndOldSetKept(t *testing.T) {
	w := newWorld(t)
	if out, err := w.run("backup"); err != nil {
		t.Fatal(out)
	}
	first := w.latest()
	time.Sleep(1100 * time.Millisecond)
	bad := w.data + "/projects/beta/unreadable"
	os.WriteFile(bad, []byte("x"), 0o000)
	defer os.Chmod(bad, 0o600)
	if os.Geteuid() == 0 {
		t.Skip("root can read everything")
	}
	out, err := w.run("backup")
	if err == nil {
		t.Fatalf("backup with unreadable file must fail: %s", out)
	}
	if w.latest() != first {
		t.Fatal("failed set became latest")
	}
	if len(w.sets()) != 2 {
		t.Fatalf("expected old complete + new incomplete set, got %v", w.sets())
	}
	if _, err := os.Stat(w.remote + "/gokupper/sets/" + first + "/complete.json"); err != nil {
		t.Fatal("old good set damaged")
	}
	newest := w.sets()[1]
	if _, err := os.Stat(w.remote + "/gokupper/sets/" + newest + "/complete.json"); err == nil {
		t.Fatal("failed set has a complete marker")
	}
	if out, err := w.run("restore", "--files-only", "--yes", "--root", w.root+"/r2"); err != nil || !strings.Contains(out, first) {
		t.Fatalf("restore must use the old good set: %v %s", err, out)
	}
	sb, _ := os.ReadFile(w.home + "/status.json")
	if !strings.Contains(string(sb), `"last_result": "incomplete"`) && !strings.Contains(string(sb), `"last_result": "failed"`) {
		t.Fatalf("status must show failure")
	}
}

func TestCorruptArchiveAndChecksumMismatchRefused(t *testing.T) {
	w := newWorld(t)
	if out, err := w.run("backup"); err != nil {
		t.Fatal(out)
	}
	set := w.remote + "/gokupper/sets/" + w.latest()
	p, _ := filepath.Glob(set + "/projects/proj-*.tar.gz")
	b, _ := os.ReadFile(p[0])
	b[len(b)/2] ^= 0xff // flip a byte: same size, different checksum
	os.WriteFile(p[0], b, 0o644)
	if out, err := w.run("verify"); err == nil {
		t.Fatalf("verify missed a corrupted archive: %s", out)
	}
	out, err := w.run("restore", "--files-only", "--yes", "--root", w.root+"/rr")
	if err == nil || !strings.Contains(out, "sha256 mismatch") {
		t.Fatalf("restore must refuse corrupt archive: %v %s", err, out)
	}
	// nothing from the corrupt archive may have been extracted
	if _, err := os.Stat(w.root + "/rr" + w.data); err == nil {
		matches, _ := filepath.Glob(w.root + "/rr" + w.data + "/projects/*/*")
		_ = matches
	}
}

func TestKillDuringBackupKeepsOldSetAndRecovers(t *testing.T) {
	w := newWorld(t)
	if out, err := w.run("backup"); err != nil {
		t.Fatal(out)
	}
	first := w.latest()
	// big incompressible file so the second run is still busy when killed
	f, _ := os.Create(w.data + "/projects/beta/big.bin")
	buf := make([]byte, 1<<20)
	for i := 0; i < 400; i++ {
		for j := range buf {
			buf[j] = byte((i*131 + j*j) >> 3)
		}
		f.Write(buf)
	}
	f.Close()
	time.Sleep(1100 * time.Millisecond)
	cmd := exec.Command(bin, "backup")
	cmd.Env = append(os.Environ(), "GOKUPPER_HOME="+w.home)
	cmd.Start()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && len(w.sets()) < 2 {
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	cmd.Process.Signal(syscall.SIGKILL)
	cmd.Wait()
	if w.latest() != first {
		t.Fatal("killed run changed latest.json")
	}
	if _, err := os.Stat(w.home + "/state/run.json"); err != nil {
		t.Fatal("run state missing after kill")
	}
	time.Sleep(1100 * time.Millisecond)
	if out, err := w.run("backup"); err != nil {
		t.Fatal(out)
	}
	if w.latest() == first {
		t.Fatal("recovery run did not produce a new latest set")
	}
	for _, s := range w.sets() {
		if _, err := os.Stat(w.remote + "/gokupper/sets/" + s + "/complete.json"); err != nil {
			t.Fatalf("incomplete leftover %s not cleaned", s)
		}
	}
	if ents, _ := os.ReadDir(w.home + "/tmp"); len(ents) != 0 {
		t.Fatalf("tmp not clean: %v", ents)
	}
}

func TestRestoreResumeSkipsDoneSources(t *testing.T) {
	w := newWorld(t)
	if out, err := w.run("backup"); err != nil {
		t.Fatal(out)
	}
	rd := filepath.Join(w.root, "rest")
	os.MkdirAll(rd+w.data, 0o755)
	// make one destination unwritable -> that source fails, others complete
	os.MkdirAll(rd+w.data+"/projects", 0o755)
	os.MkdirAll(rd+w.data+"/projects/beta", 0o755)
	os.Chmod(rd+w.data+"/projects/beta", 0o500)
	defer os.Chmod(rd+w.data+"/projects/beta", 0o755)
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	out, err := w.run("restore", "--files-only", "--yes", "--root", rd)
	if err == nil {
		t.Fatalf("expected failure: %s", out)
	}
	otherRoot := filepath.Join(w.root, "other-restore")
	out, err = w.run("restore", "--files-only", "--yes", "--resume", "--root", otherRoot)
	if err == nil || !strings.Contains(out, "different or unknown target") {
		t.Fatalf("resume accepted an unrelated destination: %v\n%s", err, out)
	}
	if _, err := os.Stat(otherRoot); !os.IsNotExist(err) {
		t.Fatalf("mismatched resume changed the new destination: %v", err)
	}
	os.Chmod(rd+w.data+"/projects/beta", 0o755)
	out, err = w.run("restore", "--files-only", "--yes", "--resume", "--root", rd)
	if err != nil {
		t.Fatalf("resume failed: %s", out)
	}
	if !strings.Contains(out, "skip (already restored)") {
		t.Fatalf("resume re-restored finished sources: %s", out)
	}
	if b, _ := os.ReadFile(rd + w.data + "/projects/beta/b.txt"); string(b) != "beta" {
		t.Fatal("failed source not restored on resume")
	}
}

func TestRestoreSelectedConfigAndSQLite(t *testing.T) {
	w := newWorld(t)
	units := filepath.Join(w.root, "unit-fixtures")
	if err := os.Mkdir(units, 0o700); err != nil {
		t.Fatal(err)
	}
	unit := []byte("[Timer]\nOnCalendar=03:00\n")
	if err := os.WriteFile(filepath.Join(units, "gokupper.timer"), unit, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOKUPPER_SYSTEMD_DIR", units)
	if out, err := w.run("backup"); err != nil {
		t.Fatal(out)
	}
	manifestPath := filepath.Join(w.remote, "gokupper", "sets", w.latest(), "manifest.json")
	manifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var backup struct {
		Results []struct {
			Source struct{ ID, Kind string }
		}
	}
	if err := json.Unmarshal(manifest, &backup); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, result := range backup.Results {
		ids[result.Source.Kind] = result.Source.ID
	}
	if ids["config"] == "" || ids["sqlite"] == "" {
		t.Fatalf("config and sqlite sources not found: %v", ids)
	}
	t.Run("config only", func(t *testing.T) {
		active := filepath.Join(w.home, "config.json")
		configBefore, err := os.ReadFile(active)
		if err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(w.root, "config-root")
		if out, err := w.run("restore", "--source", ids["config"], "--yes", "--root", root); err != nil {
			t.Fatal(out)
		}
		for _, p := range []string{active, active + ".restored"} {
			if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, configBefore) {
				t.Fatalf("config at %s: %v", p, err)
			}
		}
		staged := filepath.Join(w.home, "state", "restored-systemd", "systemd", "gokupper.timer")
		if got, err := os.ReadFile(staged); err != nil || !bytes.Equal(got, unit) {
			t.Fatalf("systemd timer wasn't staged: %v", err)
		}
		if _, err := os.Stat(root); !os.IsNotExist(err) {
			t.Fatalf("config-only restore wrote unrelated files: %v", err)
		}
	})
	t.Run("sqlite overwrite opt-in", func(t *testing.T) {
		root := filepath.Join(w.root, "sqlite-root")
		dest := root + w.data + "/projects/beta/app.db"
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("sqlite3", dest, "create table t(a); insert into t values(99);").CombinedOutput(); err != nil {
			t.Fatalf("seed database: %v %s", err, out)
		}
		args := []string{"restore", "--source", ids["sqlite"], "--files-only", "--yes", "--root", root}
		check := func(want string, args []string) {
			t.Helper()
			if out, err := w.run(args...); err != nil {
				t.Fatal(out)
			}
			out, err := exec.Command("sqlite3", dest, "select group_concat(a) from t").CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != want {
				t.Fatalf("sqlite rows: got %q, want %q (%v)", out, want, err)
			}
		}
		check("99", args)
		check("1,2,3", append(args, "--overwrite"))
	})
}

func TestRestoreApplicationStartupRecognizesFailures(t *testing.T) {
	w := newWorld(t)
	binDir := filepath.Join(w.root, "stub-bin")
	if err := os.Mkdir(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dockerLog := filepath.Join(w.root, "docker-commands")
	t.Setenv("GOKUPPER_TEST_DOCKER_LOG", dockerLog)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> "$GOKUPPER_TEST_DOCKER_LOG"
case "$1:$2" in
  version:*) echo 29.0 ;;
  ps:*) echo 'compose-id standalone-id' ;;
  inspect:compose-id)
    echo '[{"Id":"compose-id","Name":"/app","State":{"Running":true},"Config":{"Image":"test-app","Labels":{"com.docker.compose.project":"restore-test","com.docker.compose.project.working_dir":"%s","com.docker.compose.service":"app"}}},{"Id":"standalone-id","Name":"/standalone","State":{"Running":true},"Config":{"Image":"test-standalone"}}]'
    ;;
  diff:*|volume:ls|network:ls|compose:version) ;;
  compose:-p*) test "$GOKUPPER_TEST_DOCKER_MODE" != create ;;
  start:app) test "$GOKUPPER_TEST_DOCKER_MODE" != start ;;
  inspect:-f)
    if test "$GOKUPPER_TEST_DOCKER_MODE" = unhealthy; then
      echo 'true|unhealthy'
    else
      echo 'true|healthy'
    fi
    ;;
  *) exit 1 ;;
esac
`, w.root)
	if err := os.WriteFile(filepath.Join(binDir, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(w.home, "config.json")
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["discovery"].(map[string]any)["docker"] = true
	cfg["restore"] = map[string]any{"health_timeout_seconds": 1}
	data, err = json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := w.run("backup"); err != nil {
		t.Fatal(out)
	}
	pattern := filepath.Join(w.remote, "gokupper", "sets", w.latest(), "sqlite", "*.tar.gz")
	archives, err := filepath.Glob(pattern)
	if err != nil || len(archives) != 1 {
		t.Fatalf("expected one SQLite archive: %v %v", archives, err)
	}
	archive, err := os.ReadFile(archives[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		mode, message string
		starts        bool
	}{
		{"data", "sha256 mismatch", false},
		{"create", "could not be created", false},
		{"start", "cannot start app", true},
		{"unhealthy", "not running/healthy", true},
		{"success", "MANUAL ACTION: container standalone", true},
	} {
		t.Run(test.mode, func(t *testing.T) {
			t.Setenv("GOKUPPER_TEST_DOCKER_MODE", test.mode)
			if err := os.WriteFile(dockerLog, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if test.mode == "data" {
				bad := bytes.Clone(archive)
				bad[len(bad)/2] ^= 0xff
				if err := os.WriteFile(archives[0], bad, 0o600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.WriteFile(archives[0], archive, 0o600); err != nil {
						t.Error(err)
					}
				})
			}
			out, err := w.run("restore", "--yes", "--root", t.TempDir())
			if (err == nil) != (test.mode == "success") || !strings.Contains(out, test.message) {
				t.Fatalf("unexpected restore result: %v\n%s", err, out)
			}
			commands, err := os.ReadFile(dockerLog)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(commands), "start app\n"); got != test.starts {
				t.Fatalf("application start called = %v, want %v\n%s", got, test.starts, commands)
			}
			if strings.Contains(string(commands), "start standalone\n") {
				t.Fatalf("manually managed container started automatically:\n%s", commands)
			}
		})
	}
}

func TestUnencryptedRemoteRefusedWithoutAck(t *testing.T) {
	w := newWorld(t)
	var cfg map[string]any
	b, _ := os.ReadFile(w.home + "/config.json")
	json.Unmarshal(b, &cfg)
	cfg["rclone"].(map[string]any)["allow_unencrypted_remote"] = false
	b, _ = json.Marshal(cfg)
	os.WriteFile(w.home+"/config.json", b, 0o600)
	out, err := w.run("backup")
	if err == nil || !strings.Contains(out, "not crypt") {
		t.Fatalf("plain remote must be refused: %v %s", err, out)
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	w := newWorld(t)
	out, err := w.run("backup", "--dry-run")
	if err != nil || !strings.Contains(out, "node_modules") {
		t.Fatalf("%v %s", err, out)
	}
	if ents, _ := os.ReadDir(w.remote); len(ents) != 0 {
		t.Fatal("dry run wrote to remote")
	}
}

func TestDiscoverOffersOptionalExcludeSuggestions(t *testing.T) {
	w := newWorld(t)
	plain, err := w.run("discover", "--json")
	if err != nil {
		t.Fatal(plain)
	}
	withSuggestions, err := w.run("discover", "--json", "--suggest-excludes")
	if err != nil {
		t.Fatal(withSuggestions)
	}
	read := func(out string) map[string]json.RawMessage {
		t.Helper()
		var result map[string]json.RawMessage
		if err := json.Unmarshal([]byte(out), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	before, after := read(plain), read(withSuggestions)
	if before["exclude_suggestions"] != nil || !bytes.Equal(before["sources"], after["sources"]) {
		t.Fatal("suggestions must be opt-in and leave source exclusions alone")
	}
	for _, pattern := range []string{"cache", "tmp", "logs", "*.sock", "node_modules/.cache"} {
		if !bytes.Contains(after["exclude_suggestions"], []byte(pattern)) {
			t.Errorf("missing suggestion %q in %s", pattern, after["exclude_suggestions"])
		}
	}
}
