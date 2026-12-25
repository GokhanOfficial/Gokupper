package restore

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"gokupper/internal/config"
	"gokupper/internal/dockerx"
	"gokupper/internal/model"
	"gokupper/internal/rclone"
	"gokupper/internal/repo"
	"gokupper/internal/sysutil"
)

const testSetID = "2024-01-02T030405Z"

// fakeRclone serves $FAKE_REMOTE as an rclone remote. Only the subcommands a restore
// performs before extraction are implemented: cat, copy (of listed files) and lsjson.
const fakeRcloneScript = `#!/bin/sh
cmd="$1"
shift
case "$cmd" in
lsjson)
	if [ "$1" = "-R" ]; then shift; fi
	dir="$FAKE_REMOTE/${1#*:}"
	printf '['
	sep=''
	for f in "$dir"/*; do
		[ -f "$f" ] || continue
		n=$(basename "$f")
		s=$(stat -c %s "$f")
		printf '%s{"Path":"%s","Name":"%s","Size":%s,"IsDir":false,"ModTime":"2024-01-01T00:00:00Z"}' "$sep" "$n" "$n" "$s"
		sep=','
	done
	printf ']'
	;;
cat)
	exec cat "$FAKE_REMOTE/${1#*:}"
	;;
copy) # --files-from-raw - --no-traverse SRC DST
	src="$FAKE_REMOTE/${4#*:}"
	while read -r f; do
		if [ -f "$src/$f" ]; then mkdir -p "$(dirname "$5/$f")" && cp "$src/$f" "$5/$f"; fi
	done
	;;
*)
	echo "fake rclone: unsupported subcommand $cmd" >&2
	exit 1
	;;
esac
`

// fakeDocker records every argv it receives and answers the calls a restore makes.
const fakeDockerScript = `#!/bin/sh
printf '%s\n' '--INV--' >> "$FAKE_DOCKER_ARGV"
for a in "$@"; do
	printf '%s\n' "$a" >> "$FAKE_DOCKER_ARGV"
done
case "$1" in
inspect)
	if [ -f "$FAKE_DOCKER_INSPECT" ]; then exec cat "$FAKE_DOCKER_INSPECT"; fi
	exit 0
	;;
cp)
	if [ "$FAKE_DOCKER_CP_FAIL" = "1" ]; then echo "fake docker: cp failed" >&2; exit 1; fi
	exit 0
	;;
esac
exit 0
`

// fixture is an Engine wired to a fake rclone, a fake docker and a temp home,
// so no test needs a live Docker daemon or a real remote.
type fixture struct {
	t      *testing.T
	dir    string
	remote string
	home   string
	argv   string
	bin    string
	out    *bytes.Buffer
	e      *Engine
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	f := &fixture{
		t:      t,
		dir:    dir,
		remote: filepath.Join(dir, "remote"),
		home:   filepath.Join(dir, "home"),
		argv:   filepath.Join(dir, "docker.argv"),
		bin:    filepath.Join(dir, "bin"),
		out:    &bytes.Buffer{},
	}
	f.writeScript("rclone", fakeRcloneScript)
	f.writeScript("docker", fakeDockerScript)
	t.Setenv("FAKE_REMOTE", f.remote)
	t.Setenv("FAKE_DOCKER_ARGV", f.argv)
	t.Setenv("FAKE_DOCKER_INSPECT", filepath.Join(dir, "inspect.json"))
	cfg := config.Default()
	cfg.MinFreeDiskMB = 0
	cfg.Timeouts.Retries = 0
	rc := &rclone.Client{Bin: filepath.Join(f.bin, "rclone"), Remote: "test:"}
	f.e = &Engine{
		Cfg:         cfg,
		Home:        f.home,
		Version:     "test",
		RC:          rc,
		Repo:        &repo.Repo{RC: rc},
		D:           &dockerx.Docker{Bin: filepath.Join(f.bin, "docker")},
		Out:         f.out,
		man:         &model.Manifest{SetID: testSetID, OS: "linux", Arch: runtime.GOARCH, Complete: true},
		done:        map[string]bool{},
		extracting:  map[string]bool{},
		initialized: map[string]bool{},
		opts:        Options{Root: "/", Overwrite: true},
	}
	f.e.base = manifestBase(f.e.man)
	return f
}

func (f *fixture) writeScript(name, body string) string {
	f.t.Helper()
	if err := os.MkdirAll(f.bin, 0o755); err != nil {
		f.t.Fatal(err)
	}
	p := filepath.Join(f.bin, name)
	if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
		f.t.Fatal(err)
	}
	return p
}

// withTmp gives the engine a temp dir, which every non-dry-run path needs.
func (f *fixture) withTmp() {
	f.t.Helper()
	tmp, err := sysutil.NewTmp(filepath.Join(f.home, "tmp"))
	if err != nil {
		f.t.Fatal(err)
	}
	f.e.Tmp = tmp
}

// archive publishes data under the set directory of the fake remote.
func (f *fixture) archive(rel string, data []byte) *model.ArchiveRecord {
	f.t.Helper()
	p := filepath.Join(f.remote, repo.SetPath(testSetID), rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		f.t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	return &model.ArchiveRecord{Path: rel, Size: int64(len(data)), RawSize: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
}

func (f *fixture) writeSetFile(rel string, data []byte) {
	f.t.Helper()
	p := filepath.Join(f.remote, repo.SetPath(testSetID), rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// dockerCalls returns the argv of every fake docker invocation.
func (f *fixture) dockerCalls() [][]string {
	b, err := os.ReadFile(f.argv)
	if err != nil {
		return nil
	}
	var out [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "--INV--" {
			out = append(out, nil)
			continue
		}
		out[len(out)-1] = append(out[len(out)-1], line)
	}
	return out
}

func (f *fixture) journal() restoreState {
	f.t.Helper()
	b, err := os.ReadFile(f.e.statePath())
	if err != nil {
		f.t.Fatalf("read restore journal: %v", err)
	}
	var st restoreState
	if err := json.Unmarshal(b, &st); err != nil {
		f.t.Fatalf("parse restore journal: %v", err)
	}
	return st
}

type gzEntry struct {
	name string
	data []byte
}

func tarGz(t *testing.T, entries ...gzEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Mode: 0o600, Size: int64(len(e.data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// ---- GK-01: partial sets live under partial/, never under sets/ ----

func TestManifestBase(t *testing.T) {
	full := &model.Manifest{SetID: testSetID}
	if got, want := manifestBase(full), repo.SetPath(testSetID); got != want {
		t.Fatalf("full set base = %q, want %q", got, want)
	}
	partial := &model.Manifest{SetID: testSetID, Partial: true}
	if got, want := manifestBase(partial), "partial/"+testSetID; got != want {
		t.Fatalf("partial set base = %q, want %q", got, want)
	}
}

// ---- GK-09: Compose paths ----

func TestComposePathsReachDocker(t *testing.T) {
	f := newFixture(t)
	f.e.inv = &invDoc{}
	f.e.conts = []dockerx.Container{{
		Name:           "app-web-1",
		Running:        true,
		ComposeProject: "app",
		ComposeDir:     "/srv/apps/app",
		ComposeFiles:   []string{"/srv/apps/app/docker-compose.yml", "/srv/apps/app/override.yml"},
		ComposeService: "web",
	}}
	if err := f.e.createDocker(context.Background()); err != nil {
		t.Fatalf("createDocker: %v", err)
	}
	// Values are attached with "=": a value can never be read as a flag.
	want := []string{"compose", "-p=app", "--project-directory=/srv/apps/app",
		"-f=/srv/apps/app/docker-compose.yml", "-f=/srv/apps/app/override.yml", "create", "--no-recreate"}
	if calls := f.dockerCalls(); len(calls) != 1 || !slices.Equal(calls[0], want) {
		t.Fatalf("docker calls = %v, want %v", calls, want)
	}
	const hint = "docker compose -p app --project-directory /srv/apps/app -f /srv/apps/app/docker-compose.yml -f /srv/apps/app/override.yml up -d web"
	if got := f.e.composeCommand("app-web-1"); got != hint {
		t.Errorf("compose hint = %q, want %q", got, hint)
	}
	if got := f.e.composeCommand("unknown"); got != "docker start unknown" {
		t.Errorf("hint for an unknown container = %q", got)
	}
}

// ---- GK-08: package manager detection and mapping ----

func TestPkgManagerMappings(t *testing.T) {
	byName := map[string]pkgManager{}
	for _, pm := range pkgManagers() {
		byName[pm.Name] = pm
	}
	want := map[string]struct{ tar, docker, sqlite, compose []string }{
		"apt-get": {[]string{"tar"}, []string{"docker.io"}, []string{"sqlite3"}, []string{"docker-compose-v2", "docker-compose-plugin"}},
		"dnf":     {[]string{"tar"}, []string{"docker-ce", "docker"}, []string{"sqlite"}, []string{"docker-compose-plugin"}},
		"yum":     {[]string{"tar"}, []string{"docker-ce", "docker"}, []string{"sqlite"}, []string{"docker-compose-plugin"}},
		"zypper":  {[]string{"tar"}, []string{"docker"}, []string{"sqlite3"}, []string{"docker-compose"}},
		"pacman":  {[]string{"tar"}, []string{"docker"}, []string{"sqlite"}, []string{"docker-compose"}},
	}
	for name, w := range want {
		pm, ok := byName[name]
		if !ok {
			t.Fatalf("%s: package manager not declared", name)
		}
		for _, c := range []struct {
			label string
			tool  string
			want  []string
		}{
			{"tar", toolTar, w.tar},
			{"docker", toolDocker, w.docker},
			{"sqlite3", toolSQLite3, w.sqlite},
			{"compose", toolCompose, w.compose},
		} {
			if got := pm.Package[c.tool]; !slices.Equal(got, c.want) {
				t.Errorf("%s %s packages = %v, want %v", name, c.label, got, c.want)
			}
		}
	}
	// Compose v2 ships as a plugin on these distributions; the v1 binary is wrong.
	for _, name := range []string{"apt-get", "dnf", "yum"} {
		for _, c := range byName[name].Package[toolCompose] {
			if c == "docker-compose" {
				t.Errorf("%s maps Compose to the v1 package %q", name, c)
			}
		}
	}
	if got := strings.Join(byName["apt-get"].installArgs([]string{"docker.io", "sqlite3"}), " "); got != "install -y docker.io sqlite3" {
		t.Errorf("apt-get install argv = %q", got)
	}
	if got := strings.Join(byName["pacman"].installArgs([]string{"docker"}), " "); got != "-Sy --noconfirm docker" {
		t.Errorf("pacman install argv = %q", got)
	}
	// A host that never synced its package databases cannot resolve a name, so
	// pacman refreshes them as part of the install and apt refreshes up front.
	if got := byName["apt-get"].refreshArgs(); !slices.Equal(got, []string{"apt-get", "update"}) {
		t.Errorf("apt-get refresh argv = %v, want apt-get update", got)
	}
	if got := byName["apt-get"].installArgs(nil); strings.Join(got, " ") != "install -y" {
		t.Errorf("apt-get install argv without packages = %v", got)
	}
	if got := byName["pacman"].refreshArgs(); got != nil {
		t.Errorf("pacman refresh argv = %v, want none (it uses -Sy)", got)
	}
	// The dry-run plan must never pick the v1 helper for apt.
	if got := byName["apt-get"].planned([]string{toolCompose, toolDocker}); !slices.Equal(got, []string{"docker.io", "docker-compose-v2"}) {
		t.Errorf("apt-get planned packages = %v", got)
	}
}

func TestDetectPkgManager(t *testing.T) {
	look := func(present ...string) func(string) (string, error) {
		return func(name string) (string, error) {
			if slices.Contains(present, name) {
				return "/usr/bin/" + name, nil
			}
			return "", errors.New("not found")
		}
	}
	for _, c := range []struct {
		present []string
		want    string
	}{
		{[]string{"apt-get"}, "apt-get"},
		{[]string{"dnf"}, "dnf"},
		{[]string{"yum"}, "yum"},
		{[]string{"zypper"}, "zypper"},
		{[]string{"pacman"}, "pacman"},
		{[]string{"apt-get", "dnf"}, "apt-get"}, // preference order is stable
		{[]string{"pacman", "zypper"}, "zypper"},
	} {
		pm, ok := detectPkgManager(look(c.present...))
		if !ok || pm.Name != c.want {
			t.Errorf("detectPkgManager(%v) = %q, %v; want %q", c.present, pm.Name, ok, c.want)
		}
	}
	if _, ok := detectPkgManager(look()); ok {
		t.Error("detectPkgManager found a manager on a host that has none")
	}
}

func TestResolvePackagesProbesCandidates(t *testing.T) {
	dir := t.TempDir()
	probe := filepath.Join(dir, "probe")
	body := "#!/bin/sh\nif [ \"$2\" = docker-compose-v2 ]; then exit 1; fi\nexit 0\n"
	if err := os.WriteFile(probe, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	pm := pkgManager{
		Name:      "apt-get",
		Args:      []string{"install", "-y"},
		ProbeBin:  probe,
		ProbeArgs: []string{"show"},
		Package: map[string][]string{
			toolCompose: {"docker-compose-v2", "docker-compose-plugin"},
			toolTar:     {"tar"},
		},
	}
	got, err := pm.resolvePackages(context.Background(), []string{toolCompose, toolTar})
	if err != nil {
		t.Fatalf("resolvePackages: %v", err)
	}
	if !slices.Equal(got, []string{"docker-compose-plugin", "tar"}) {
		t.Fatalf("resolved packages = %v, want the plugin fallback", got)
	}
	if _, err := pm.resolvePackages(context.Background(), []string{toolDocker}); err == nil {
		t.Fatal("resolvePackages accepted a tool with no package mapping")
	} else if !strings.Contains(err.Error(), "docker") {
		t.Errorf("error %q does not name the unmapped tool", err)
	}
}

// ---- GK-10 and Live Forensics #3: restoreSQLite ----

// sqliteDB seeds a real database file with the host sqlite3 (skipped without it).
func sqliteDB(t *testing.T) []byte {
	t.Helper()
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 is not installed")
	}
	p := filepath.Join(t.TempDir(), "seed.db")
	if out, err := exec.Command("sqlite3", p, "CREATE TABLE t(x TEXT); INSERT INTO t VALUES('a');").CombinedOutput(); err != nil {
		t.Fatalf("seed sqlite db: %v: %s", err, out)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (f *fixture) sqliteResult(db []byte) model.SourceResult {
	f.t.Helper()
	meta := mustJSON(f.t, map[string]any{"source_id": "data-app-db", "kind": "sqlite", "mode": 0o640})
	rec := f.archive("data/app/database.sqlite.tar.gz", tarGz(f.t,
		gzEntry{"meta.json", meta},
		gzEntry{"database.sqlite", db},
	))
	return model.SourceResult{
		Source:  model.Source{ID: "data-app-db", Kind: model.KindSQLite, Name: "app.db", Path: "/srv/data/app.db"},
		Archive: rec,
	}
}

func TestRestoreSQLiteHappyPath(t *testing.T) {
	db := sqliteDB(t)
	f := newFixture(t)
	f.withTmp()
	f.e.opts = Options{Root: filepath.Join(f.dir, "root"), Overwrite: true}
	r := f.sqliteResult(db)

	dest := filepath.Join(f.e.opts.Root, "srv/data/app.db")
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, sfx := range []string{"-wal", "-shm", "-journal"} {
		if err := os.WriteFile(dest+sfx, []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.e.restoreSQLite(context.Background(), r); err != nil {
		t.Fatalf("restoreSQLite: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("restored database missing: %v", err)
	}
	if !bytes.Equal(got, db) {
		t.Fatal("restored database content differs from the archived one")
	}
	st, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o640 {
		t.Errorf("restored mode = %v, want 0640", st.Mode().Perm())
	}
	for _, sfx := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(dest + sfx); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("sidecar %s survived the restore: %v", sfx, err)
		}
	}
	if f.e.extracting[r.Source.ID] {
		t.Error("extraction guard still set after a successful restore")
	}
	if st := f.journal(); len(st.Extracting) != 0 {
		t.Errorf("journal still lists %v as extracting", st.Extracting)
	}
}

func TestRestoreSQLiteCollationFallback(t *testing.T) {
	db := sqliteDB(t)
	f := newFixture(t)
	f.withTmp()
	f.e.opts = Options{Root: filepath.Join(f.dir, "root"), Overwrite: true}
	r := f.sqliteResult(db)
	f.writeScript("sqlite3", "#!/bin/sh\necho 'Error: in prepare, no such collation sequence: unicase (1)' >&2\nexit 1\n")
	t.Setenv("PATH", f.bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	if err := f.e.restoreSQLite(context.Background(), r); err != nil {
		t.Fatalf("unsupported collation aborted the restore: %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.e.opts.Root, "srv/data/app.db")); err != nil {
		t.Fatalf("restored database missing: %v", err)
	}
	if !strings.Contains(f.out.String(), "WARNING: sqlite quick_check skipped for ") {
		t.Errorf("missing warning in output:\n%s", f.out.String())
	}
	joined := strings.Join(f.e.warnings, "\n")
	if !strings.Contains(joined, "unsupported custom collation") {
		t.Errorf("warnings do not mention the collation: %v", f.e.warnings)
	}
}

func TestRestoreSQLiteRealCorruptionAborts(t *testing.T) {
	f := newFixture(t)
	f.withTmp()
	f.e.opts = Options{Root: filepath.Join(f.dir, "root"), Overwrite: true}
	r := f.sqliteResult([]byte("this is not a sqlite database"))
	f.writeScript("sqlite3", "#!/bin/sh\necho 'Error: in prepare, database disk image is malformed (11)' >&2\nexit 11\n")
	t.Setenv("PATH", f.bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	err := f.e.restoreSQLite(context.Background(), r)
	if err == nil || !strings.Contains(err.Error(), "failed quick_check") {
		t.Fatalf("corrupt database was accepted: %v", err)
	}
	if f.e.extracting[r.Source.ID] {
		t.Error("a failed integrity check must not journal an extraction")
	}
}

func TestRestoreSQLiteCollationWithCorruptFileAborts(t *testing.T) {
	f := newFixture(t)
	f.withTmp()
	f.e.opts = Options{Root: filepath.Join(f.dir, "root"), Overwrite: true}
	r := f.sqliteResult([]byte("definitely not the sqlite magic"))
	f.writeScript("sqlite3", "#!/bin/sh\necho 'Error: unknown collation: unicase' >&2\nexit 1\n")
	t.Setenv("PATH", f.bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	err := f.e.restoreSQLite(context.Background(), r)
	if err == nil || !strings.Contains(err.Error(), "missing SQLite header") {
		t.Fatalf("file without a SQLite header was accepted: %v", err)
	}
}

func TestRestoreSQLiteGuardStaysSetOnFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wantErr string
		break_  func(t *testing.T, dest string)
	}{
		{
			name:    "rename fails",
			wantErr: "rename",
			break_: func(t *testing.T, dest string) {
				if err := os.MkdirAll(filepath.Join(dest, "keep"), 0o755); err != nil { // a non-empty directory cannot be replaced
					t.Fatal(err)
				}
			},
		},
		{
			name:    "sidecar removal fails",
			wantErr: "-wal",
			break_: func(t *testing.T, dest string) {
				if err := os.MkdirAll(filepath.Join(dest+"-wal", "keep"), 0o755); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := sqliteDB(t)
			f := newFixture(t)
			f.withTmp()
			f.e.opts = Options{Root: filepath.Join(f.dir, "root"), Overwrite: true}
			r := f.sqliteResult(db)
			dest := filepath.Join(f.e.opts.Root, "srv/data/app.db")
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				t.Fatal(err)
			}
			tc.break_(t, dest)

			err := f.e.restoreSQLite(context.Background(), r)
			if err == nil {
				t.Fatal("restoreSQLite reported success although the destructive step failed")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("failure came from %q, expected the %q step: %v", err, tc.wantErr, err)
			}
			if !f.e.extracting[r.Source.ID] {
				t.Error("extraction guard was cleared although the restore did not finish")
			}
			if st := f.journal(); !slices.Contains(st.Extracting, r.Source.ID) {
				t.Errorf("journal did not record the interrupted extraction: %+v", st)
			}
		})
	}
}

// ---- GK-10: restoreDB ----

func (f *fixture) redisResult() model.SourceResult {
	f.t.Helper()
	meta := mustJSON(f.t, map[string]any{"source_id": "db-redis", "kind": "redis", "entry": "dump.rdb"})
	rec := f.archive("databases/redis1/dump.rdb.tar.gz", tarGz(f.t,
		gzEntry{"meta.json", meta},
		gzEntry{"dump.rdb", []byte("REDIS0011")},
	))
	return model.SourceResult{
		Source: model.Source{
			ID: "db-redis", Kind: model.KindRedis, Name: "redis1",
			Container: "redis1", DBType: "redis", DBName: "0",
		},
		Archive: rec,
	}
}

func (f *fixture) redisInspect() {
	f.t.Helper()
	doc := []map[string]any{{
		"Id":              "cid",
		"Name":            "/redis1",
		"Image":           "sha256:image",
		"State":           map[string]any{"Running": false, "Status": "exited"},
		"Config":          map[string]any{"Image": "redis:7", "Env": []string{}, "Cmd": []string{}, "Entrypoint": []string{}, "Labels": map[string]string{}},
		"HostConfig":      map[string]any{"RestartPolicy": map[string]string{"Name": ""}},
		"NetworkSettings": map[string]any{"Networks": map[string]any{}},
		"Mounts":          []any{},
	}}
	if err := os.WriteFile(os.Getenv("FAKE_DOCKER_INSPECT"), mustJSON(f.t, doc), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func TestRestoreDBGuard(t *testing.T) {
	t.Run("clears on success", func(t *testing.T) {
		f := newFixture(t)
		f.withTmp()
		f.redisInspect()
		r := f.redisResult()
		if err := f.e.restoreDB(context.Background(), r); err != nil {
			t.Fatalf("restoreDB: %v", err)
		}
		if f.e.extracting[r.Source.ID] {
			t.Error("extraction guard still set after a successful restore")
		}
		if st := f.journal(); len(st.Extracting) != 0 {
			t.Errorf("journal still lists %v as extracting", st.Extracting)
		}
	})

	t.Run("stays set when the restore fails", func(t *testing.T) {
		f := newFixture(t)
		f.withTmp()
		f.redisInspect()
		r := f.redisResult()
		t.Setenv("FAKE_DOCKER_CP_FAIL", "1")
		if err := f.e.restoreDB(context.Background(), r); err == nil {
			t.Fatal("restoreDB reported success although docker cp failed")
		}
		if !f.e.extracting[r.Source.ID] {
			t.Error("extraction guard was cleared although the restore failed")
		}
		if st := f.journal(); !slices.Contains(st.Extracting, r.Source.ID) {
			t.Errorf("journal did not record the interrupted extraction: %+v", st)
		}
	})
}

// ---- dependency ordering ----

func TestTopoOrder(t *testing.T) {
	got := topo([]string{"api", "web", "db"}, map[string][]string{
		"api": {"web"},
		"web": {"db"},
	})
	if want := []string{"db", "web", "api"}; !slices.Equal(got, want) {
		t.Fatalf("topo = %v, want %v", got, want)
	}
	// A cycle must not hang or duplicate names, and the result stays deterministic.
	cyc := topo([]string{"a", "b"}, map[string][]string{"a": {"b"}, "b": {"a"}})
	if len(cyc) != 2 || !slices.Contains(cyc, "a") || !slices.Contains(cyc, "b") {
		t.Fatalf("cyclic topo = %v", cyc)
	}
	if again := topo([]string{"a", "b"}, map[string][]string{"a": {"b"}, "b": {"a"}}); !slices.Equal(cyc, again) {
		t.Fatalf("topo is not deterministic: %v vs %v", cyc, again)
	}
}

// ---- GK-01 / GK-07: a read-only dry run without a logger or a temp dir ----

func TestDryRunWithoutLogOrTmp(t *testing.T) {
	f := newFixture(t)
	rec := f.archive("recovery/files-src-files.tar.gz", tarGz(t, gzEntry{"srv/app/a.txt", []byte("a")}))
	man := model.Manifest{
		SchemaVersion: 1, FormatVersion: 1, GokupperVersion: "test",
		SetID: testSetID, Hostname: "host", OS: "linux", Arch: runtime.GOARCH,
		CreatedAt: time.Now().UTC(), FinishedAt: time.Now().UTC(), Complete: true,
		Results: []model.SourceResult{{
			Source:  model.Source{ID: "src-files", Kind: model.KindFiles, Name: "app", State: model.StateDetected, Path: "/srv/app", Files: []string{"/srv/app/a.txt"}},
			Archive: rec,
		}},
		RestoreOrder: []string{"src-files"},
	}
	mb := mustJSON(t, man)
	kb := mustJSON(t, repo.Checksums{Files: map[string]repo.FileSum{rec.Path: {SHA256: rec.SHA256, Size: rec.Size}}})
	cb := mustJSON(t, model.Complete{
		SetID: testSetID, CompletedAt: time.Now().UTC(),
		ManifestSHA256: repo.Sum(mb), ChecksumsSHA: repo.Sum(kb),
		ArchiveCount: 1, TotalSize: rec.Size,
	})
	f.writeSetFile(repo.MarkerName, mustJSON(t, repo.Marker{SetID: testSetID, Created: time.Now().UTC(), Tool: "gokupper test"}))
	f.writeSetFile(repo.ManifestName, mb)
	f.writeSetFile(repo.ChecksumName, kb)
	f.writeSetFile(repo.CompleteName, cb)

	// A dry run must work with no logger, no temp dir and no status tracker.
	f.e.Log, f.e.Tmp, f.e.Status = nil, nil, nil
	root := filepath.Join(f.dir, "drill")
	err := f.e.Run(context.Background(), Options{DryRun: true, FilesOnly: true, SetID: testSetID, Root: root})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	out := f.out.String()
	if !strings.Contains(out, "RESTORE PLAN") {
		t.Errorf("plan was not printed:\n%s", out)
	}
	if !strings.Contains(out, "extracted under --root "+root) {
		t.Errorf("plan does not mention the extraction root:\n%s", out)
	}
	for _, p := range []string{f.home, filepath.Join(f.home, "state"), filepath.Join(f.home, "tmp"), filepath.Join(f.home, "logs")} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a dry run created %s (err=%v)", p, err)
		}
	}
}

// ---- GK-08: --install-deps uses the detected manager and re-probes its result ----

func TestInstallDepsUsesDetectedManagerAndReprobes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		aptExit string
		wantErr string
	}{
		{"installation fails", "1", "package installation failed"},
		{"tools still missing afterwards", "0", "still missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			rec := f.archive("recovery/files-src-files.tar.gz", tarGz(t, gzEntry{"srv/app/a.txt", []byte("a")}))
			f.e.cs = &repo.Checksums{Files: map[string]repo.FileSum{rec.Path: {SHA256: rec.SHA256, Size: rec.Size}}}
			f.e.opts = Options{InstallDeps: true, FilesOnly: true, Root: "/", Overwrite: true}

			argvLog := filepath.Join(f.dir, "apt.argv")
			updateLog := filepath.Join(f.dir, "apt.update")
			// `apt-get update` runs once up front and must succeed; only the install
			// carries the exit code under test.
			f.writeScript("apt-get", "#!/bin/sh\nif [ \"$1\" = update ]; then printf '%s\\n' \"$*\" > \""+updateLog+"\"; exit 0; fi\nprintf '%s\\n' \"$*\" > \""+argvLog+"\"\nexit "+tc.aptExit+"\n")
			f.writeScript("apt-cache", "#!/bin/sh\nexit 1\n")
			// A PATH without tar makes the dependency check fail; the helpers the
			// fake rclone needs are shimmed in explicitly.
			shim := filepath.Join(f.dir, "shim")
			if err := os.MkdirAll(shim, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, tool := range []string{"basename", "stat", "cat"} {
				real, err := exec.LookPath(tool)
				if err != nil {
					t.Skipf("%s is not available", tool)
				}
				if err := os.Symlink(real, filepath.Join(shim, tool)); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", shim+string(os.PathListSeparator)+f.bin)

			srcs := []model.SourceResult{{Source: model.Source{ID: "src-files", Kind: model.KindFiles, Name: "app", Path: "/srv/app"}, Archive: rec}}
			err := f.e.preflight(context.Background(), srcs)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("preflight = %v, want an error containing %q", err, tc.wantErr)
			}
			out := f.out.String()
			if !strings.Contains(out, "detected package manager: apt-get") {
				t.Errorf("detected package manager was not reported:\n%s", out)
			}
			if !strings.Contains(out, "installing packages: tar") {
				t.Errorf("installed packages were not reported:\n%s", out)
			}
			argv, err := os.ReadFile(argvLog)
			if err != nil {
				t.Fatalf("apt-get was not called: %v", err)
			}
			if got := strings.TrimSpace(string(argv)); got != "install -y tar" {
				t.Errorf("apt-get argv = %q, want %q", got, "install -y tar")
			}
			upd, err := os.ReadFile(updateLog)
			if err != nil {
				t.Fatalf("apt-get update was not called: %v", err)
			}
			if got := strings.TrimSpace(string(upd)); got != "update" {
				t.Errorf("apt-get update argv = %q", got)
			}
		})
	}
}

// ---- P1: restoreSQLite must not follow a manifest-supplied path out of its root ----

func TestRestoreSQLiteRejectsUnsafePaths(t *testing.T) {
	db := sqliteDB(t)
	cases := []struct {
		name string
		src  model.Source
	}{
		{
			name: "traversal in source path",
			src:  model.Source{ID: "data-app-db", Kind: model.KindSQLite, Name: "app.db", Path: "../../etc/evil"},
		},
		{
			name: "traversal in volume relpath",
			src: model.Source{
				ID: "data-app-db", Kind: model.KindSQLite, Name: "app.db",
				Path: "/srv/data/app.db", Volume: "app-data",
				Meta: map[string]string{"volume_relpath": "../../../etc/evil"},
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.withTmp()
			f.e.opts = Options{Root: filepath.Join(f.dir, "root"), Overwrite: true}
			meta := mustJSON(t, map[string]any{"source_id": "data-app-db", "kind": "sqlite"})
			rec := f.archive("data/app/database.sqlite.tar.gz", tarGz(t,
				gzEntry{"meta.json", meta},
				gzEntry{"database.sqlite", db},
			))
			r := model.SourceResult{Source: c.src, Archive: rec}

			err := f.e.restoreSQLite(context.Background(), r)
			if err == nil {
				t.Fatal("unsafe destination was accepted")
			}
			if !strings.Contains(err.Error(), "unsafe path") {
				t.Fatalf("error %q does not explain the unsafe path", err)
			}
			if _, statErr := os.Stat(filepath.Join(f.dir, "etc", "evil")); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("restore wrote outside its root: %v", statErr)
			}
			if f.e.extracting[r.Source.ID] {
				t.Error("a rejected path must not journal an extraction")
			}
		})
	}
}

// ---- P1: archive metadata must never re-apply setuid/setgid to a restored file ----

func TestRestoreSQLiteMasksPrivilegedMode(t *testing.T) {
	db := sqliteDB(t)
	f := newFixture(t)
	f.withTmp()
	f.e.opts = Options{Root: filepath.Join(f.dir, "root"), Overwrite: true}
	meta := mustJSON(t, map[string]any{"source_id": "data-app-db", "kind": "sqlite", "mode": 0o4755})
	rec := f.archive("data/app/database.sqlite.tar.gz", tarGz(t,
		gzEntry{"meta.json", meta},
		gzEntry{"database.sqlite", db},
	))
	r := model.SourceResult{
		Source:  model.Source{ID: "data-app-db", Kind: model.KindSQLite, Name: "app.db", Path: "/srv/data/app.db"},
		Archive: rec,
	}
	if err := f.e.restoreSQLite(context.Background(), r); err != nil {
		t.Fatalf("restoreSQLite: %v", err)
	}
	st, err := os.Stat(filepath.Join(f.e.opts.Root, "srv/data/app.db"))
	if err != nil {
		t.Fatalf("restored database missing: %v", err)
	}
	if st.Mode().Perm() != 0o755 {
		t.Errorf("restored mode = %04o, want 0755 (setuid bit masked)", st.Mode().Perm())
	}
	if st.Mode()&os.ModeSetuid != 0 || st.Mode()&os.ModeSetgid != 0 {
		t.Errorf("restored mode %v still carries setuid/setgid", st.Mode())
	}
}

// ---- P2: a multi-archive preflight makes one recursive listing, not one call per archive ----

// recordingRcloneScript logs every invocation and answers lsjson with the real
// sizes of $FAKE_REMOTE, emitting recursive paths when -R is given (exactly as
// rclone reports paths relative to the directory it was given).
const recordingRcloneScript = `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_RCLONE_LOG"
cmd="$1"
shift
case "$cmd" in
lsjson)
	rec=0
	if [ "$1" = "-R" ]; then rec=1; shift; fi
	dir="$FAKE_REMOTE/${1#*:}"
	if [ "$rec" = 1 ]; then files=$(find "$dir" -type f | sort); else files=$(find "$dir" -maxdepth 1 -type f | sort); fi
	out=''
	sep=''
	for f in $files; do
		rel=${f#$dir/}
		n=$(basename "$f")
		s=$(stat -c %s "$f")
		out="$out$sep{\"Path\":\"$rel\",\"Name\":\"$n\",\"Size\":$s,\"IsDir\":false}"
		sep=','
	done
	printf '[%s]' "$out"
	;;
cat)
	exec cat "$FAKE_REMOTE/${1#*:}"
	;;
*)
	echo "recording rclone: unsupported subcommand $cmd" >&2
	exit 1
	;;
esac
`

func readLines(t *testing.T, p string) []string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

func TestPreflightBatchesRemoteSizeChecks(t *testing.T) {
	f := newFixture(t)
	log := filepath.Join(f.dir, "rclone.log")
	t.Setenv("FAKE_RCLONE_LOG", log)
	f.writeScript("rclone", recordingRcloneScript)
	f.e.opts = Options{FilesOnly: true, Root: "/", Overwrite: true}

	cs := map[string]repo.FileSum{}
	var srcs []model.SourceResult
	for i, rel := range []string{"recovery/files-a.tar.gz", "recovery/files-b.tar.gz", "projects/app.tar.gz"} {
		rec := f.archive(rel, tarGz(t, gzEntry{"srv/app/a.txt", []byte("payload")}))
		cs[rel] = repo.FileSum{SHA256: rec.SHA256, Size: rec.Size}
		srcs = append(srcs, model.SourceResult{
			Source:  model.Source{ID: fmt.Sprintf("src-%d", i), Kind: model.KindFiles, Name: rel, Path: "/srv/app"},
			Archive: rec,
		})
	}
	f.e.cs = &repo.Checksums{Files: cs}

	if err := f.e.preflight(context.Background(), srcs); err != nil {
		t.Fatalf("preflight: %v", err)
	}
	if got := readLines(t, log); len(got) != 1 || !strings.HasPrefix(got[0], "lsjson -R ") {
		t.Fatalf("preflight issued %d remote calls, want exactly one recursive listing: %v", len(got), got)
	}

	// The single listing is authoritative: a wrong size fails without a second call.
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	srcs[0].Archive.Size++
	err := f.e.preflight(context.Background(), srcs)
	if err == nil || !strings.Contains(err.Error(), "wrong size") {
		t.Fatalf("preflight with a wrong archive size = %v", err)
	}
	if got := readLines(t, log); len(got) != 1 {
		t.Fatalf("size mismatch triggered %d remote calls: %v", len(got), got)
	}
	srcs[0].Archive.Size--

	// A single-archive preflight keeps asking for that one object.
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}
	if err := f.e.preflight(context.Background(), srcs[:1]); err != nil {
		t.Fatalf("single-archive preflight: %v", err)
	}
	if got := readLines(t, log); len(got) != 1 || strings.HasPrefix(got[0], "lsjson -R ") {
		t.Fatalf("single-archive preflight remote calls = %v, want one non-recursive listing", got)
	}
}

// ---- P2: --resume --overwrite repairs an interrupted extraction ----

func (f *fixture) writeJournal(st restoreState) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Join(f.home, "state"), 0o700); err != nil {
		f.t.Fatal(err)
	}
	if err := sysutil.WriteFileAtomic(f.e.statePath(), mustJSON(f.t, st), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func TestResumeRefusesInterruptedExtractionWithoutOverwrite(t *testing.T) {
	f := newFixture(t)
	f.e.opts = Options{Resume: true, Root: "/"}
	f.writeJournal(restoreState{
		SetID:      testSetID,
		Target:     f.e.targetForOverwrite(false),
		Done:       []string{"src-a"},
		Extracting: []string{"src-b"},
	})
	err := f.e.loadProgress()
	if err == nil || !strings.Contains(err.Error(), "interrupted during extraction") {
		t.Fatalf("resume without --overwrite = %v, want the interrupted-extraction error", err)
	}
	if len(f.e.done) != 0 || len(f.e.extracting) != 0 {
		t.Fatalf("a refused resume adopted progress: done=%v extracting=%v", f.e.done, f.e.extracting)
	}
}

func TestResumeOverwriteRecoversInterruptedExtraction(t *testing.T) {
	// The interrupted run may have been started with or without --overwrite;
	// adding the flag later must not throw the recorded progress away.
	for _, tc := range []struct {
		name         string
		journalFlags Options
	}{
		{"interrupted without overwrite", Options{Root: "/"}},
		{"interrupted with overwrite", Options{Root: "/", Overwrite: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.e.opts = tc.journalFlags
			f.writeJournal(restoreState{
				SetID:      testSetID,
				Target:     f.e.restoreTarget(),
				Done:       []string{"src-a", "src-b"},
				Extracting: []string{"src-b"},
			})
			f.e.opts = Options{Resume: true, Overwrite: true, Root: "/"}
			if err := f.e.loadProgress(); err != nil {
				t.Fatalf("resume with --overwrite: %v", err)
			}
			if !f.e.done["src-a"] {
				t.Errorf("completed source src-a was not kept: %v", f.e.done)
			}
			if f.e.done["src-b"] {
				t.Errorf("interrupted source src-b was treated as restored: %v", f.e.done)
			}
			if !f.e.extracting["src-b"] {
				t.Errorf("interrupted source src-b is not marked for re-extraction: %v", f.e.extracting)
			}
			if !strings.Contains(f.out.String(), "resuming interrupted extraction of src-b with --overwrite") {
				t.Errorf("resume notice missing:\n%s", f.out.String())
			}
			st := f.journal()
			if len(st.Extracting) != 1 || st.Extracting[0] != "src-b" {
				t.Errorf("journal lost the pending extraction: %+v", st)
			}
		})
	}
}

// ---- P3: compose invocations cannot be turned into extra flags ----

func TestCreateDockerRefusesUnsafeProjectNames(t *testing.T) {
	for _, tc := range []struct {
		name    string
		project string
		want    string
	}{
		{"leading dash", "--privileged", "starts with a dash"},
		{"line break", "app\n--volume=/:/host", "line break"},
		{"carriage return", "app\r-x", "line break"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.e.opts = Options{Root: "/", Overwrite: true}
			f.e.inv = &invDoc{}
			f.e.conts = []dockerx.Container{{
				Name:           "app-web-1",
				Running:        true,
				ComposeProject: tc.project,
				ComposeDir:     "/srv/apps/app",
				ComposeFiles:   []string{"/srv/apps/app/docker-compose.yml"},
			}}
			if err := f.e.createDocker(context.Background()); err != nil {
				t.Fatalf("createDocker: %v", err)
			}
			if calls := f.dockerCalls(); len(calls) != 0 {
				t.Fatalf("an unsafe project name reached docker: %v", calls)
			}
			joined := strings.Join(f.e.manual, "\n")
			if !strings.Contains(joined, tc.want) {
				t.Errorf("manual actions %q do not explain the rejection (%q)", joined, tc.want)
			}
		})
	}
}

// ---- P2: apt lists are refreshed before probing and installing ----

func TestPreflightRefreshesAptListsBeforeProbeAndInstall(t *testing.T) {
	f := newFixture(t)
	rec := f.archive("recovery/files-src-files.tar.gz", tarGz(t, gzEntry{"srv/app/a.txt", []byte("a")}))
	f.e.cs = &repo.Checksums{Files: map[string]repo.FileSum{rec.Path: {SHA256: rec.SHA256, Size: rec.Size}}}
	f.e.opts = Options{InstallDeps: true, Root: "/", Overwrite: true}

	log := filepath.Join(f.dir, "pkg.log")
	f.writeScript("apt-get", "#!/bin/sh\nprintf 'apt-get %s\\n' \"$*\" >> \""+log+"\"\nexit 0\n")
	f.writeScript("apt-cache", "#!/bin/sh\nprintf 'apt-cache %s\\n' \"$*\" >> \""+log+"\"\nexit 0\n")
	// docker is present but ships no Compose v2 plugin, so the plugin is missing
	// and its two candidate packages have to be probed.
	f.writeScript("docker", "#!/bin/sh\nif [ \"$1\" = compose ]; then exit 1; fi\nexit 0\n")

	shim := filepath.Join(f.dir, "shim")
	if err := os.MkdirAll(shim, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"basename", "stat", "cat", "tar"} {
		real, err := exec.LookPath(tool)
		if err != nil {
			t.Skipf("%s is not available", tool)
		}
		if err := os.Symlink(real, filepath.Join(shim, tool)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+f.bin)

	srcs := []model.SourceResult{{Source: model.Source{ID: "src-files", Kind: model.KindFiles, Name: "app", Path: "/srv/app"}, Archive: rec}}
	err := f.e.preflight(context.Background(), srcs)
	// The fake docker never gains the plugin, so the post-install probe fails.
	if err == nil || !strings.Contains(err.Error(), "still missing") {
		t.Fatalf("preflight = %v, want a missing-tool error after installation", err)
	}
	want := []string{"apt-get update", "apt-cache show docker-compose-v2", "apt-get install -y docker-compose-v2"}
	if got := readLines(t, log); !slices.Equal(got, want) {
		t.Fatalf("package manager calls = %v, want %v", got, want)
	}
	if !strings.Contains(f.out.String(), "refreshing package lists: apt-get update") {
		t.Errorf("refresh was not reported:\n%s", f.out.String())
	}
}

// ---- a restore must never reach live containers or databases by accident ----

func TestAlternativeRootRequiresFilesOnly(t *testing.T) {
	for _, opts := range []Options{
		{Yes: true},
		{Yes: true, Overwrite: true},
		{DryRun: true},
		{Yes: true, SourceID: "pg-1"},
	} {
		f := newFixture(t)
		f.withTmp()
		opts.Root = filepath.Join(f.dir, "drill")
		err := f.e.Run(context.Background(), opts)
		if err == nil || !strings.Contains(err.Error(), "--files-only") {
			t.Errorf("%+v: err = %v, want a refusal naming --files-only", opts, err)
		}
		if calls := f.dockerCalls(); len(calls) != 0 {
			t.Errorf("%+v: docker was called: %v", opts, calls)
		}
	}
}

// pgDocker is a PostgreSQL container whose databases hold $FAKE_PG_OBJECTS objects each. The
// first $FAKE_PG_INIT calls of `docker top` still show the image's init script.
const pgDocker = `#!/bin/sh
printf '%s\n' "$*" >> "$FAKE_DOCKER_ARGV"
case "$1" in
inspect) exec cat "$FAKE_DOCKER_INSPECT" ;;
top)
	n=$(cat "$FAKE_DOCKER_ARGV" | grep -c '^top')
	if [ "$n" -le "${FAKE_PG_INIT:-0}" ]; then echo "UID PID CMD"; echo "999 1 bash /usr/local/bin/docker-entrypoint.sh postgres"; fi ;;
exec)
	case "$*" in
	*"command -v"*|*"SELECT 1") echo 1 ;;
	*"SHOW server_version"*) echo 16.2 ;;
	*"FROM pg_catalog.pg_database"*) printf 'app|postgres\nother|postgres\n' ;;
	*pg_largeobject_metadata*) echo "$FAKE_PG_OBJECTS" ;;
	*) cat > /dev/null ;;
	esac ;;
esac
`

func pgFixture(t *testing.T) (*fixture, []model.SourceResult) {
	f := newFixture(t)
	f.withTmp()
	f.writeScript("docker", pgDocker)
	f.e.opts.Overwrite = false
	f.e.Cfg.Restore.HealthTimeoutSeconds = 5
	doc := []map[string]any{{"Name": "/pg1", "State": map[string]any{"Running": true}, "Config": map[string]any{"Image": "postgres:16"}}}
	if err := os.WriteFile(os.Getenv("FAKE_DOCKER_INSPECT"), mustJSON(t, doc), 0o600); err != nil {
		t.Fatal(err)
	}
	source := func(id, kind, db, entry string) model.SourceResult {
		return model.SourceResult{
			Source:  model.Source{ID: id, Kind: kind, Container: "pg1", DBType: "postgres", DBName: db},
			Archive: f.archive("postgresql/"+id+".tar.gz", tarGz(t, gzEntry{"meta.json", []byte("{}")}, gzEntry{entry, []byte("dump")})),
		}
	}
	rs := []model.SourceResult{
		source("globals", model.KindPostgresGlobals, "_globals", "globals.sql"),
		source("app", model.KindPostgres, "app", "dump.pgdump"),
	}
	f.e.man.Results = rs
	return f, rs
}

func TestDatabaseTargetsNeedOverwriteWhenPopulated(t *testing.T) {
	ctx := context.Background()
	t.Run("populated", func(t *testing.T) {
		f, rs := pgFixture(t)
		t.Setenv("FAKE_PG_OBJECTS", "7")
		err := f.e.checkDatabaseTargets(ctx, rs)
		if err == nil || !strings.Contains(err.Error(), "pg1/app is not empty (7 ") || !strings.Contains(err.Error(), "--overwrite") {
			t.Fatalf("err = %v", err)
		}
		// Roles are server wide: data in a database outside the backup blocks them too.
		if err := f.e.checkDatabaseTargets(ctx, rs[:1]); err == nil || !strings.Contains(err.Error(), "pg1/other") {
			t.Fatalf("globals: err = %v", err)
		}
		f.e.opts.Overwrite = true
		if err := f.e.checkDatabaseTargets(ctx, rs); err != nil {
			t.Fatalf("--overwrite was refused: %v", err)
		}
	})
	t.Run("empty", func(t *testing.T) {
		f, rs := pgFixture(t)
		t.Setenv("FAKE_PG_OBJECTS", "0")
		if err := f.e.checkDatabaseTargets(ctx, rs); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("failed check is not empty", func(t *testing.T) {
		f, rs := pgFixture(t)
		t.Setenv("FAKE_PG_OBJECTS", "")
		if err := f.e.checkDatabaseTargets(ctx, rs); err == nil || !strings.Contains(err.Error(), "check failed") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("resume ignores its own imports", func(t *testing.T) {
		f, rs := pgFixture(t)
		t.Setenv("FAKE_PG_OBJECTS", "7")
		other := rs[1]
		other.Source.ID, other.Source.DBName = "other", "other"
		f.e.man.Results = append(rs, other)
		f.e.done["app"], f.e.done["other"] = true, true
		if err := f.e.checkDatabaseTargets(ctx, rs); err != nil {
			t.Fatalf("the globals that are left were refused: %v", err)
		}
	})
}

// The official images answer from a temporary server while their init script runs.
func TestDatabaseRestoreWaitsForFirstStart(t *testing.T) {
	f, rs := pgFixture(t)
	t.Setenv("FAKE_PG_INIT", "1")
	if _, err := f.e.readyInstance(context.Background(), rs[1]); err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(f.argv)
	if err != nil {
		t.Fatal(err)
	}
	before, _, ok := strings.Cut(string(log), "\ntop pg1\nin")
	if !ok || strings.Contains(before, "exec ") || strings.Count(string(log), "top pg1") != 2 {
		t.Fatalf("the temporary server was probed:\n%s", log)
	}
}

func TestColdDatabaseVolumeIsNeverMixed(t *testing.T) {
	f := newFixture(t)
	f.withTmp()
	mp := filepath.Join(f.dir, "volume")
	if err := os.MkdirAll(mp, 0o755); err != nil {
		t.Fatal(err)
	}
	f.writeScript("docker", "#!/bin/sh\necho '"+mp+"'\n")
	r := model.SourceResult{
		Source:  model.Source{ID: "vol-1", Kind: model.KindVolume, Volume: "pgdata"},
		Archive: f.archive("volumes/vol-1.tar.gz", tarGz(t, gzEntry{"PG_VERSION", []byte("16")})),
	}
	r.Source.NoteColdDatabase("old-db")
	restore := func(overwrite bool) error {
		f.e.opts.Overwrite = overwrite
		return f.e.restoreVolume(context.Background(), r)
	}
	if err := restore(false); err != nil {
		t.Fatalf("empty volume: %v", err)
	}
	if err := os.Remove(filepath.Join(mp, "PG_VERSION")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mp, "live"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := restore(false); err == nil || !strings.Contains(err.Error(), "--overwrite") {
		t.Fatalf("populated volume: err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(mp, "PG_VERSION")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused restore changed the volume: %v", err)
	}
	if err := restore(true); err != nil {
		t.Fatalf("--overwrite: %v", err)
	}
}

// ---- downloads: interruption, rate limits, disk space ----

func (f *fixture) failingDownloads(stderr string) (attempts func() int) {
	log := filepath.Join(f.dir, "downloads")
	f.writeScript("rclone", "#!/bin/sh\necho x >> '"+log+"'\necho '"+stderr+"' >&2\nexit 1\n")
	return func() int {
		b, _ := os.ReadFile(log)
		return strings.Count(string(b), "x")
	}
}

func TestInterruptedDownloadStopsAtOnce(t *testing.T) {
	f := newFixture(t)
	f.withTmp()
	attempts := f.failingDownloads("connection reset by peer")
	f.e.Cfg.Timeouts.Retries, f.e.Cfg.Timeouts.BackoffSeconds = 2, 60
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	if _, err := f.e.fetch(ctx, &model.ArchiveRecord{Path: "a.tar.gz"}); err == nil {
		t.Fatal("expected an error")
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Fatalf("an interrupted download kept waiting for %s", d)
	}
	if n := attempts(); n > 1 {
		t.Fatalf("%d downloads after the interruption", n)
	}
}

// The hint after an interruption must name a command that Gokupper then accepts.
func TestInterruptionHintMatchesTheJournal(t *testing.T) {
	for _, extracting := range []bool{false, true} {
		f := newFixture(t)
		f.withTmp()
		ctx, cancel := context.WithCancel(context.Background())
		var set model.Manifest
		sums := repo.Checksums{Files: map[string]repo.FileSum{}}
		for _, id := range []string{"files-a", "files-b"} {
			rec := f.archive("projects/"+id+".tar.gz", tarGz(t, gzEntry{"srv/" + id, []byte("x")}))
			sums.Files[rec.Path] = repo.FileSum{SHA256: rec.SHA256, Size: rec.Size}
			set.Results = append(set.Results, model.SourceResult{Source: model.Source{ID: id, Kind: model.KindFiles, Files: []string{"/srv/" + id}}, Archive: rec})
			set.RestoreOrder = append(set.RestoreOrder, id)
		}
		set.SetID, set.OS, set.Arch, set.Complete = testSetID, "linux", runtime.GOARCH, true
		mb, cb := mustJSON(t, set), mustJSON(t, sums)
		f.writeSetFile(repo.ManifestName, mb)
		f.writeSetFile(repo.ChecksumName, cb)
		f.writeSetFile(repo.MarkerName, mustJSON(t, repo.Marker{SetID: testSetID, Tool: "gokupper test"}))
		f.writeSetFile(repo.CompleteName, mustJSON(t, model.Complete{SetID: testSetID, ManifestSHA256: repo.Sum(mb), ChecksumsSHA: repo.Sum(cb)}))
		// The interruption arrives while tar runs, or while the first archive is downloaded.
		tool, args := "tar", `if [ "$1" = -x ]; then touch "$FLAG"; exec sleep 30; fi; exec /usr/bin/env -i PATH=/usr/bin:/bin tar "$@"`
		if !extracting {
			tool, args = "rclone", strings.Replace(strings.TrimPrefix(fakeRcloneScript, "#!/bin/sh\n"), "cat)\n", "cat)\n\tcase \"$1\" in *.tar.gz) touch \"$FLAG\"; exec sleep 30 ;; esac\n", 1)
		}
		flag := filepath.Join(f.dir, "flag")
		t.Setenv("FLAG", flag)
		f.writeScript(tool, "#!/bin/sh\n"+args)
		t.Setenv("PATH", f.bin+":"+os.Getenv("PATH"))
		go func() {
			for ctx.Err() == nil {
				if _, err := os.Stat(flag); err == nil {
					cancel()
				}
				time.Sleep(10 * time.Millisecond)
			}
		}()
		err := f.e.Run(ctx, Options{SetID: testSetID, Yes: true, FilesOnly: true, Root: filepath.Join(f.dir, "root")})
		cancel()
		want := "--resume to continue"
		if extracting {
			want = "without --resume"
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("extracting=%v: %v", extracting, err)
		}
	}
}

func TestDownloadBackoff(t *testing.T) {
	defer func(f func(time.Duration, time.Duration, error) time.Duration) { fetchBackoff = f }(fetchBackoff)
	for _, tc := range []struct {
		stderr   string
		attempts int
		atLeast  time.Duration
	}{
		{"429 Too Many Requests", 3, rclone.RateLimitMinBackoff},
		{"connection reset by peer", 3, 0},
		{"object not found", 1, 0}, // waiting does not bring it back
	} {
		f := newFixture(t)
		f.withTmp()
		attempts := f.failingDownloads(tc.stderr)
		f.e.Cfg.Timeouts.Retries, f.e.Cfg.Timeouts.BackoffSeconds = 2, 1
		var delays []time.Duration
		fetchBackoff = func(base, cur time.Duration, err error) time.Duration {
			delays = append(delays, rclone.NextBackoff(base, cur, err))
			return 0
		}
		if _, err := f.e.fetch(context.Background(), &model.ArchiveRecord{Path: "a.tar.gz"}); err == nil {
			t.Fatal("expected an error")
		}
		if n := attempts(); n != tc.attempts || len(delays) != n-1 {
			t.Errorf("%s: %d attempts, delays %v", tc.stderr, n, delays)
		}
		for _, d := range delays {
			if d < tc.atLeast {
				t.Errorf("%s: waited only %s", tc.stderr, d)
			}
		}
	}
}

func TestTmpBytesCoversUnpackedDumps(t *testing.T) {
	archive := &model.ArchiveRecord{Size: 10, RawSize: 200}
	for kind, want := range map[string]uint64{
		model.KindProject: 10, model.KindVolume: 10, model.KindImage: 10,
		model.KindMySQL: 210, model.KindPostgres: 210, model.KindRedis: 210, model.KindSQLite: 210,
	} {
		if got := tmpBytes(model.SourceResult{Source: model.Source{Kind: kind}, Archive: archive}); got != want {
			t.Errorf("%s needs %d bytes, want %d", kind, got, want)
		}
	}
}

func TestPreflightRefusesDumpLargerThanFreeSpace(t *testing.T) {
	f := newFixture(t)
	f.withTmp()
	rec := f.archive("mysql/a.tar.gz", tarGz(t, gzEntry{"dump.sql", []byte("x")}))
	rec.RawSize = 1 << 60
	f.e.cs = &repo.Checksums{Files: map[string]repo.FileSum{rec.Path: {SHA256: rec.SHA256, Size: rec.Size}}}
	src := model.SourceResult{Source: model.Source{ID: "mysql-a", Kind: model.KindMySQL}, Archive: rec}
	if err := f.e.preflight(context.Background(), []model.SourceResult{src}); err == nil || !strings.Contains(err.Error(), "not enough local disk space") {
		t.Fatalf("preflight = %v", err)
	}
}

// ---- second review: tar errors, recovery files ----

func TestFailedTarKeepsTheExtractionMark(t *testing.T) {
	f := newFixture(t)
	f.withTmp()
	dest := filepath.Join(f.dir, "dest")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	f.writeScript("tar", "#!/bin/sh\necho half > '"+dest+"/a'\necho 'tar: b: Cannot open: Permission denied' >&2\necho 'tar: Exiting with failure status due to previous errors' >&2\nexit 2\n")
	t.Setenv("PATH", f.bin+":"+os.Getenv("PATH"))
	if err := f.e.tarExtract(context.Background(), "src", "unused", dest); err == nil {
		t.Fatal("tar failed")
	}
	if !f.e.extracting["src"] || !slices.Contains(f.journal().Extracting, "src") {
		t.Error("tar had written a file, but the source is no longer marked as half extracted")
	}
}

func TestConfigRecoveryKeepsEarlierRecoveries(t *testing.T) {
	f := newFixture(t)
	f.withTmp()
	if err := os.WriteFile(filepath.Join(f.home, "config.json"), []byte("active"), 0o600); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(f.home, name))
		return string(b)
	}
	for _, v := range []string{"first", "second", "third"} {
		r := model.SourceResult{Source: model.Source{ID: "cfg", Kind: model.KindConfig},
			Archive: f.archive("recovery/cfg.tar.gz", tarGz(t, gzEntry{"config.json", []byte(v)}, gzEntry{"systemd/gokupper.timer", []byte(v)}))}
		if err := f.e.restoreConfig(context.Background(), r); err != nil {
			t.Fatal(err)
		}
	}
	for name, want := range map[string]string{
		"config.json": "active", "config.json.restored": "first", "config.json.restored.2": "second", "config.json.restored.3": "third",
		"state/restored-systemd/systemd/gokupper.timer": "first", "state/restored-systemd.3/systemd/gokupper.timer": "third",
	} {
		if got := read(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

// --resume must not trust the journal about databases that somebody dropped. Accounts are another
// matter: applying them once more would bring back passwords that were changed since.
func TestResumeChecksImportedDatabases(t *testing.T) {
	for _, tc := range []struct {
		name, db, objects    string
		forgets, notVerified bool
	}{{"still there", "app", "7", false, false}, {"dropped", "gone", "7", true, false}, {"empty", "app", "0", false, true}, {"check fails", "app", "", false, true}} {
		t.Run(tc.name, func(t *testing.T) {
			f, rs := pgFixture(t)
			t.Setenv("FAKE_PG_OBJECTS", tc.objects)
			rs[1].Source.DBName = tc.db
			f.e.man.Results = rs
			f.e.unverified = map[string]string{}
			f.e.done["globals"], f.e.done["app"] = true, true
			if err := f.e.checkImportedDatabases(context.Background(), rs); err != nil {
				t.Fatal(err)
			}
			if f.e.done["app"] == tc.forgets || (f.e.unverified["app"] != "") != tc.notVerified {
				t.Errorf("done = %v, unverified = %v", f.e.done, f.e.unverified)
			}
			if !f.e.done["globals"] {
				t.Error("the accounts would be applied again")
			}
			if manual := strings.Join(f.e.manual, "\n"); strings.Contains(manual, "--source globals") != tc.forgets {
				t.Errorf("manual actions = %q", manual)
			}
		})
	}
}

func TestResumeDoesNotTrustAnEmptyRedis(t *testing.T) {
	for keyspace, notVerified := range map[string]bool{"": true, "db3:keys=2,expires=0": false} {
		f := newFixture(t)
		f.withTmp()
		f.e.unverified = map[string]string{}
		f.redisInspect()
		b, err := os.ReadFile(os.Getenv("FAKE_DOCKER_INSPECT"))
		if err != nil {
			t.Fatal(err)
		}
		var doc []map[string]any
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatal(err)
		}
		doc[0]["State"] = map[string]any{"Running": true}
		os.WriteFile(os.Getenv("FAKE_DOCKER_INSPECT"), mustJSON(t, doc), 0o600)
		f.writeScript("docker", `#!/bin/sh
case "$*" in
inspect*) cat "$FAKE_DOCKER_INSPECT" ;;
*"command -v"*) ;;
*PING*) echo PONG ;;
*keyspace*) printf '# Keyspace\n`+keyspace+`\n' ;;
*) echo ;;
esac
`)
		r := f.redisResult()
		f.e.done[r.Source.ID] = true
		if err := f.e.checkImportedDatabases(context.Background(), []model.SourceResult{r}); err != nil {
			t.Fatal(err)
		}
		if !f.e.done[r.Source.ID] || (f.e.unverified[r.Source.ID] != "") != notVerified {
			t.Errorf("%q: done = %v, unverified = %v", keyspace, f.e.done, f.e.unverified)
		}
	}
}
