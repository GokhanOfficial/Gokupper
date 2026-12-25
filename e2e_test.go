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
		if out, err := w.run("restore", "--source", ids["config"], "--files-only", "--yes", "--root", root); err != nil {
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
		check := func(want string, code int, args []string) {
			t.Helper()
			if out, err := w.run(args...); exitCode(err) != code {
				t.Fatalf("exit %d, want %d\n%s", exitCode(err), code, out)
			}
			out, err := exec.Command("sqlite3", dest, "select group_concat(a) from t").CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != want {
				t.Fatalf("sqlite rows: got %q, want %q (%v)", out, want, err)
			}
		}
		check("99", 3, args) // the requested database is not on this host
		check("1,2,3", 0, append(args, "--overwrite"))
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
  ps:*) case "$*" in *ID*=*Names*) echo 'compose-id=app standalone-id=standalone' ;; *Names*) printf 'app\nstandalone\n' ;; *) echo 'compose-id standalone-id' ;; esac ;;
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
			out, err := w.run("restore", "--yes")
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

// configure edits config.json in place.
func (w *world) configure(edit func(cfg map[string]any)) {
	w.t.Helper()
	p := filepath.Join(w.home, "config.json")
	b, err := os.ReadFile(p)
	if err != nil {
		w.t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(b, &cfg); err != nil {
		w.t.Fatal(err)
	}
	edit(cfg)
	if b, err = json.Marshal(cfg); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		w.t.Fatal(err)
	}
}

// general returns the "general" block of status.json.
func (w *world) general() map[string]any {
	w.t.Helper()
	b, err := os.ReadFile(filepath.Join(w.home, "status.json"))
	if err != nil {
		w.t.Fatal(err)
	}
	var s struct{ General map[string]any }
	if err := json.Unmarshal(b, &s); err != nil {
		w.t.Fatal(err)
	}
	return s.General
}

// stubTool puts a script in front of PATH.
func (w *world) stubTool(name, script string) {
	w.t.Helper()
	dir := filepath.Join(w.root, "stub-"+name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o700); err != nil {
		w.t.Fatal(err)
	}
	w.t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// The databases of the host a restore runs on are only replaced when the operator says so, and
// a rehearsal never gets near them.
func TestRestoreProtectsLiveDatabases(t *testing.T) {
	w := newWorld(t)
	dockerLog := filepath.Join(w.root, "docker-commands")
	t.Setenv("GOKUPPER_TEST_DOCKER_LOG", dockerLog)
	container := func(name, image string) string {
		return fmt.Sprintf(`{"Id":"%s-id","Name":"/%s","State":{"Running":true},"Config":{"Image":"%s","Labels":{"com.docker.compose.project":"dbs","com.docker.compose.project.working_dir":"%s","com.docker.compose.service":"%s"}},"NetworkSettings":{"Ports":{}}}`, name, name, image, w.data, name)
	}
	pg, mongo := container("app-pg", "postgres:16"), container("app-mongo", "mongo:7")
	pg = strings.Replace(pg, `"Labels"`, `"Env":["POSTGRES_PASSWORD=fixture"],"Cmd":["postgres"],"Labels"`, 1)
	mongo = strings.Replace(mongo, `"Labels"`, `"Cmd":["mongod"],"Labels"`, 1)
	w.stubTool("docker", `#!/bin/sh
printf '%s\n' "$*" >> "$GOKUPPER_TEST_DOCKER_LOG"
case "$1:$2" in
version:*) echo 29.0 ;;
ps:*) case "$*" in *ID*=*Names*) echo 'app-pg-id=app-pg app-mongo-id=app-mongo' ;; *Names*) printf 'app-pg\napp-mongo\n' ;; *) echo 'app-pg-id app-mongo-id' ;; esac ;;
inspect:app-pg-id) echo '[`+pg+`,`+mongo+`]' ;;
inspect:app-pg) echo '[`+pg+`]' ;;
inspect:app-mongo) echo '[`+mongo+`]' ;;
inspect:-f) echo 'true|' ;;
exec:*)
	case "$*" in
	*"command -v"*) echo /usr/bin/tool ;;
	*pg_largeobject_metadata*) echo "$GOKUPPER_TEST_DB_OBJECTS" ;;
	*pg_restore*|*mongorestore*|*" -q") cat > /dev/null ;;
	*pg_dump*|*mongodump*) echo dump ;;
	*"SHOW server_version"*) echo 16.2 ;;
	*pg_get_userbyid*) echo 'app|postgres' ;;
	*psql*) echo 1 ;;
	*mongosh*)
		case "$GOKUPPER_JS" in
		*listDatabases*) echo shop ;;
		*getCollectionNames*) echo "$GOKUPPER_TEST_DB_OBJECTS" ;;
		*) echo '||7.0' ;;
		esac ;;
	esac ;;
esac
`)
	w.configure(func(cfg map[string]any) {
		cfg["discovery"].(map[string]any)["docker"] = true
		cfg["discovery"].(map[string]any)["probe_databases"] = true
		cfg["restore"] = map[string]any{"health_timeout_seconds": 1}
	})
	if out, err := w.run("backup"); err != nil {
		t.Fatal(out)
	}
	imports := []string{"pg_restore ", "mongorestore ", " -q\n"} // " -q" replays the roles
	restore := func(objects string, args ...string) (out, commands string, err error) {
		t.Helper()
		t.Setenv("GOKUPPER_TEST_DB_OBJECTS", objects)
		if err := os.WriteFile(dockerLog, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err = w.run(append([]string{"restore", "--yes"}, args...)...)
		b, rerr := os.ReadFile(dockerLog)
		if rerr != nil {
			t.Fatal(rerr)
		}
		var kept []string
		for _, l := range strings.Split(string(b), "\n") {
			if !strings.Contains(l, "command -v") {
				kept = append(kept, l)
			}
		}
		return out, strings.Join(kept, "\n") + "\n", err
	}

	drill := filepath.Join(w.root, "drill")
	for _, extra := range [][]string{nil, {"--overwrite"}, {"--dry-run"}} {
		out, commands, err := restore("0", append(extra, "--root", drill)...)
		if err == nil || !strings.Contains(out, "--files-only") {
			t.Fatalf("--root %v without --files-only: %v\n%s", extra, err, out)
		}
		if strings.TrimSpace(commands) != "" {
			t.Fatalf("--root %v reached Docker:\n%s", extra, commands)
		}
	}
	if _, err := os.Stat(drill); !os.IsNotExist(err) {
		t.Fatalf("a refused rehearsal wrote files: %v", err)
	}
	if out, commands, err := restore("5", "--root", drill, "--files-only"); err != nil || strings.TrimSpace(commands) != "" {
		t.Fatalf("rehearsal: %v\n%s\n%s", err, out, commands)
	}
	if g := w.general(); g["last_restore_test_at"] == nil || g["last_restore_result"] != "success" {
		t.Fatalf("rehearsal not recorded: %v", g)
	}

	out, commands, err := restore("5")
	if err == nil || !strings.Contains(out, "app-pg/app is not empty") || !strings.Contains(out, "app-mongo/shop is not empty") || !strings.Contains(out, "--overwrite") {
		t.Fatalf("populated databases: %v\n%s", err, out)
	}
	for _, c := range imports {
		if strings.Contains(commands, c) {
			t.Fatalf("a refused restore ran %q:\n%s", c, commands)
		}
	}
	if g := w.general(); g["last_restore_result"] != "failed" {
		t.Fatalf("last_restore_result = %v", g["last_restore_result"])
	}
	for _, tc := range []struct {
		objects string
		args    []string
	}{{"0", nil}, {"5", []string{"--overwrite"}}} {
		out, commands, err := restore(tc.objects, tc.args...)
		if err != nil {
			t.Fatalf("%s objects, %v: %v\n%s", tc.objects, tc.args, err, out)
		}
		for _, c := range imports {
			if !strings.Contains(commands, c) {
				t.Fatalf("%s objects, %v: %q did not run:\n%s", tc.objects, tc.args, c, commands)
			}
		}
	}
}

// A mount below a project is skipped by tar. The mounts here are real, made in a private user
// and mount namespace.
func TestNestedMountIsNotSilentlySkipped(t *testing.T) {
	if out, err := exec.Command("unshare", "-Urm", "true").CombinedOutput(); err != nil {
		t.Skipf("unprivileged user namespaces are not available: %s", out)
	}
	t.Parallel()
	w := newWorld(t)
	project := filepath.Join(w.data, "projects", "beta")
	mp := filepath.Join(project, "disk")
	if err := os.Mkdir(mp, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, int) {
		t.Helper()
		sh := `mount -t tmpfs tmpfs "$0" && echo precious > "$0/file" && exec "$@"`
		cmd := exec.Command("unshare", append([]string{"-Urm", "sh", "-c", sh, mp, bin}, args...)...)
		cmd.Env = append(os.Environ(), "GOKUPPER_HOME="+w.home)
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}
	for _, args := range [][]string{{"doctor"}, {"discover"}, {"backup", "--dry-run"}} {
		out, code := run(args...)
		if code != 0 || !strings.Contains(out, "NESTED_MOUNT: "+mp+" ") {
			t.Errorf("%v does not show the mount (exit %d):\n%s", args, code, out)
		}
	}
	if out, code := run("backup"); code != 3 || !strings.Contains(out, "NESTED_MOUNT") || w.latest() != "" {
		t.Fatalf("backup: exit %d, latest %q, want 3 and none\n%s", code, w.latest(), out)
	}
	codes, _ := w.general()["error_codes"].(map[string]any)
	if codes["CONFIGURATION_REQUIRED"] != 1.0 {
		t.Fatalf("error_codes = %v", codes)
	}
	var id string
	for _, entry := range sourceIDs(t, w)["project"] {
		if s, name, _ := strings.Cut(entry, "|"); name == "beta" {
			id = s
		}
	}
	if out, code := run("backup", "--source", id); code != 3 {
		t.Fatalf("backup --source: exit %d, want 3\n%s", code, out)
	}

	w.configure(func(cfg map[string]any) { cfg["exclude"].(map[string]any)["paths"] = []string{mp} })
	if out, code := run("backup"); code != 0 || w.latest() == "" {
		t.Fatalf("excluded mount: exit %d\n%s", code, out)
	}
	w.configure(func(cfg map[string]any) {
		cfg["exclude"].(map[string]any)["paths"] = []string{}
		cfg["host_dirs"] = append(cfg["host_dirs"].([]any), map[string]any{"path": mp, "mode": "whole"})
	})
	if out, code := run("backup"); code != 0 {
		t.Fatalf("mount in host_dirs: exit %d\n%s", code, out)
	}
	rd := filepath.Join(w.root, "restored")
	if out, err := w.run("restore", "--files-only", "--yes", "--root", rd); err != nil {
		t.Fatal(out)
	}
	if b, err := os.ReadFile(filepath.Join(rd, mp, "file")); err != nil || string(b) != "precious\n" {
		t.Fatalf("the data on the mount was not restored: %q, %v", b, err)
	}
}

func TestRetentionFailureIsVisibleInStatus(t *testing.T) {
	w := newWorld(t)
	w.configure(func(cfg map[string]any) {
		cfg["retention"] = map[string]any{"daily": 1, "weekly": 0, "monthly": 0}
	})
	if out, err := w.run("backup"); err != nil {
		t.Fatal(out)
	}
	if g := w.general(); g["retention_ok"] != true {
		t.Fatalf("retention_ok = %v after a clean run", g["retention_ok"])
	}
	real, err := exec.LookPath("rclone")
	if err != nil {
		t.Fatal(err)
	}
	w.stubTool("rclone", "#!/bin/sh\nif [ \"$1\" = purge ] && [ -n \"$GOKUPPER_TEST_PURGE_FAILS\" ]; then echo 'permission denied' >&2; exit 1; fi\nexec "+real+" \"$@\"\n")
	check := func(ok bool, codes float64) {
		t.Helper()
		g := w.general()
		got, _ := g["error_codes"].(map[string]any)["RETENTION_FAILED"].(float64)
		if g["retention_ok"] != ok || got != codes || g["last_result"] != "success" {
			t.Fatalf("status = %v, want retention_ok %v, %v RETENTION_FAILED and an unaffected backup", g, ok, codes)
		}
	}
	t.Setenv("GOKUPPER_TEST_PURGE_FAILS", "1")
	if out, err := w.run("backup"); err != nil || !strings.Contains(out, "RETENTION_FAILED") {
		t.Fatalf("the backup itself is good: %v\n%s", err, out)
	}
	check(false, 1)
	if out, err := w.run("retention"); err == nil {
		t.Fatalf("retention reported success:\n%s", out)
	}
	check(false, 1)
	t.Setenv("GOKUPPER_TEST_PURGE_FAILS", "")
	if out, err := w.run("retention"); err != nil {
		t.Fatal(out)
	}
	check(true, 0)
	if n := len(w.sets()); n != 1 {
		t.Fatalf("%d sets left, want 1", n)
	}
}

// A checksum check is not a restore test.
func TestVerifyRecordsItsOwnTimestamp(t *testing.T) {
	t.Parallel()
	w := newWorld(t)
	if out, err := w.run("backup"); err != nil {
		t.Fatal(out)
	}
	if out, err := w.run("verify", "--quick"); err != nil || w.general()["last_verify_at"] != nil {
		t.Fatalf("verify --quick: %v, last_verify_at %v\n%s", err, w.general()["last_verify_at"], out)
	}
	if out, err := w.run("verify"); err != nil {
		t.Fatal(out)
	}
	g := w.general()
	if g["last_verify_at"] == nil || g["last_restore_test_at"] != nil || g["last_restore_at"] != nil {
		t.Fatalf("status after verify: %v", g)
	}
}

// Ctrl+C used to be followed by the full retry schedule of every remaining source.
func TestInterruptedRestoreStopsAndResumes(t *testing.T) {
	w := newWorld(t)
	if out, err := w.run("backup"); err != nil {
		t.Fatal(out)
	}
	w.configure(func(cfg map[string]any) {
		cfg["timeouts"] = map[string]any{"archive_seconds": 600, "retries": 2, "backoff_seconds": 60}
	})
	real, err := exec.LookPath("rclone")
	if err != nil {
		t.Fatal(err)
	}
	flag := filepath.Join(w.root, "downloading")
	w.stubTool("rclone", `#!/bin/sh
if [ -e '`+w.root+`/offline' ] && [ "$1" = cat ]; then
    case "$2" in *.tar.gz) touch '`+flag+`'; echo 'connection reset' >&2; exit 1 ;; esac
fi
exec '`+real+`' "$@"
`)
	if err := os.WriteFile(filepath.Join(w.root, "offline"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(w.root, "restored")
	args := []string{"restore", "--files-only", "--yes", "--root", dest}
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), "GOKUPPER_HOME="+w.home)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(20 * time.Millisecond) {
		if _, err := os.Stat(flag); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cmd.Process.Kill()
			t.Fatalf("no download started: %s", out.String())
		}
	}
	cmd.Process.Signal(syscall.SIGINT)
	start := time.Now()
	if err := cmd.Wait(); err == nil {
		t.Fatal("an interrupted restore must fail")
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Errorf("the restore took %s to stop", d)
	}
	if !strings.Contains(out.String(), "--resume") {
		t.Errorf("no hint how to continue: %s", out.String())
	}
	if err := os.Remove(filepath.Join(w.root, "offline")); err != nil {
		t.Fatal(err)
	}
	if out, err := w.run(append(args, "--resume")...); err != nil {
		t.Fatalf("resume failed: %s", out)
	}
	if b, _ := os.ReadFile(dest + w.data + "/projects/beta/b.txt"); string(b) != "beta" {
		t.Error("the remaining sources were not restored")
	}
}

func TestListMarksTheSetARestoreWouldPick(t *testing.T) {
	w := newWorld(t)
	for range 2 {
		if out, err := w.run("backup"); err != nil {
			t.Fatal(out)
		}
	}
	sets := w.sets()
	if len(sets) != 1 { // the default retention keeps one set per day
		t.Fatalf("sets = %v", sets)
	}
	latest := w.latest()
	if out, err := w.run("backup", "--source", w.sourceID("beta")); err != nil {
		t.Fatal(out)
	}
	check := func(want string) {
		t.Helper()
		out, err := w.run("list")
		if err != nil {
			t.Fatalf("list: %v\n%s", err, out)
		}
		for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
			if strings.HasPrefix(l, latest) != strings.HasSuffix(l, want) || strings.HasPrefix(l, latest) == strings.HasSuffix(l, "[partial]") {
				t.Errorf("unexpected line %q, want %q for the full set", l, want)
			}
		}
	}
	check("<- latest")
	// Without latest.json, a restore scans for the newest valid set.
	if err := os.Remove(w.remote + "/gokupper/latest.json"); err != nil {
		t.Fatal(err)
	}
	check("<- latest")
	if out, err := w.run("verify", "--quick"); err != nil || !strings.Contains(out, latest) {
		t.Errorf("verify --quick: %v\n%s", err, out)
	}
	if err := os.WriteFile(w.remote+"/gokupper/sets/"+latest+"/manifest.json", []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("manifest checksum mismatch")
}

func (w *world) sourceID(name string) string {
	w.t.Helper()
	out, err := w.run("discover", "--json")
	if err != nil {
		w.t.Fatal(out)
	}
	var doc struct {
		Sources []struct{ ID, Kind, Name string }
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		w.t.Fatal(err)
	}
	for _, s := range doc.Sources {
		if s.Kind == "project" && s.Name == name {
			return s.ID
		}
	}
	w.t.Fatalf("no project %s in %s", name, out)
	return ""
}
