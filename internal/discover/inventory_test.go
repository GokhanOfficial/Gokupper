package discover

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gokupper/internal/config"
	"gokupper/internal/dockerx"
	"gokupper/internal/model"
)

// fakeDocker answers the discovery commands. TEST_PG_MODE=auth makes the in-container
// psql probe fail (no working credential), TEST_PG_MODE=ok makes it answer like a live
// PostgreSQL server.
const fakeDocker = `#!/bin/sh
case "$1" in
version) echo '28.0.1' ;;
ps) echo 'container-id' ;;
inspect) cat "$TEST_INSPECT_JSON" ;;
volume) ;;
network) ;;
diff) ;;
image) echo '[{"Id":"sha256:img","RepoTags":["postgres:16"],"RepoDigests":["postgres@sha256:deadbeef"]}]' ;;
exec)
    shift
    while [ $# -gt 0 ]; do
        case "$1" in
        -i) shift ;;
        -e) shift 2 ;;
        -*) shift ;;
        *) break ;;
        esac
    done
    container="$1"; shift
    prog="$1"; shift
    if [ "$prog" = sh ]; then
        case "$2" in
        "command -v "*) exit 0 ;;
        esac
        exit 1
    fi
    if [ "${TEST_PG_MODE:-auth}" = "ok" ]; then
        case " $* " in
        *"SHOW server_version"*) echo '16.2' ;;
        *pg_catalog.pg_database*) printf 'app|postgres\n' ;;
        *) echo 1 ;;
        esac
        exit 0
    fi
    echo 'psql: error: fe_sendauth: no password supplied' >&2
    exit 2
    ;;
*) exit 1 ;;
esac
`

// tempRoot returns a scratch directory that is not under /tmp, because discovery
// deliberately ignores bind mounts from /tmp (ephemeral paths never belong in a backup).
func tempRoot(t *testing.T) string {
	t.Helper()
	if st, err := os.Stat("/var/tmp"); err != nil || !st.IsDir() {
		t.Skip("/var/tmp is not available: bind mounts under /tmp are ignored by design")
	}
	dir, err := os.MkdirTemp("/var/tmp", "gokupper-inventory-")
	if err != nil {
		t.Skipf("cannot create a scratch dir outside /tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// buildInv runs discovery against the fake docker with one PostgreSQL container whose
// data dir is a bind mount.
func buildInv(t *testing.T, dataDir string, hostDir string, pgMode string, mutate func(*config.Config)) *Inventory {
	t.Helper()
	var hostDirs []config.HostDir
	if hostDir != "" {
		hostDirs = []config.HostDir{{Path: hostDir, Mode: "per-child"}}
	}
	raw := []map[string]any{{
		"Id":    "container-id",
		"Name":  "/app-db",
		"Image": "sha256:img",
		"State": map[string]any{"Running": true, "Status": "running"},
		"Config": map[string]any{
			"Image": "postgres:16",
			"Env":   []string{"POSTGRES_USER=postgres", "POSTGRES_PASSWORD=env-fixture-secret", "POSTGRES_DB=app"},
		},
		"Mounts": []dockerx.Mount{{Type: "bind", Source: dataDir, Destination: "/var/lib/postgresql/data", RW: true}},
	}}
	inspect, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	bin := filepath.Join(home, "docker")
	if err := os.WriteFile(bin, []byte(fakeDocker), 0o700); err != nil {
		t.Fatal(err)
	}
	inspectFile := filepath.Join(home, "inspect.json")
	if err := os.WriteFile(inspectFile, inspect, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_INSPECT_JSON", inspectFile)
	t.Setenv("TEST_PG_MODE", pgMode)

	cfg := config.Default()
	cfg.SystemPaths = nil
	cfg.HostDirs = hostDirs
	cfg.Discovery.SQLite = false
	if mutate != nil {
		mutate(cfg)
	}
	b := &Builder{Cfg: cfg, D: &dockerx.Docker{Bin: bin}, Probe: true, ImageDigest: func(_ context.Context, name string) (string, error) {
		_, digest, _ := strings.Cut(name, "@") // every image can be pulled
		return digest, nil
	}}
	inv, err := b.Build(context.Background())
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return inv
}

func sourcesWithPath(inv *Inventory, kind, path string) []*model.Source {
	var out []*model.Source
	for _, s := range inv.Sources {
		if s.Kind == kind && s.Path == path {
			out = append(out, s)
		}
	}
	return out
}

// A running database whose probe failed must never fall through to a raw, torn archive of
// its bind mounted data dir (GK-03).
func TestBindMountedLiveDBDataDirIsBlocked(t *testing.T) {
	root := tempRoot(t)
	data := filepath.Join(root, "pgdata")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(data, "PG_VERSION"), []byte("16\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inv := buildInv(t, data, "", "auth", nil)

	binds := sourcesWithPath(inv, model.KindBind, canon(data))
	if len(binds) != 1 {
		t.Fatalf("want exactly one bind source for %s, got %d: %+v", data, len(binds), inv.Sources)
	}
	s := binds[0]
	if s.State != model.StateRequiresConfig {
		t.Fatalf("bind state = %q (reason %q), want %q", s.State, s.Reason, model.StateRequiresConfig)
	}
	if !strings.Contains(s.Reason, "running database data dir cannot be copied raw consistently") {
		t.Fatalf("reason = %q", s.Reason)
	}
	for _, other := range inv.Sources {
		if other.Path == canon(data) && other.State == model.StateDetected {
			t.Fatalf("live DB data dir was left as a raw %q source: %+v", other.State, other)
		}
	}
}

// Same, but the bind mount lives inside a configured host_dirs project: the parent archive
// must exclude it and the manifest must report the gap as its own blocked source (GK-12).
func TestBindMountedLiveDBDataDirInsideProject(t *testing.T) {
	root := tempRoot(t)
	proj := filepath.Join(root, "proj")
	data := filepath.Join(proj, "data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, "app.yml"), []byte("x: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inv := buildInv(t, data, root, "auth", nil)

	var project *model.Source
	for _, s := range inv.Sources {
		if s.Kind == model.KindProject && s.Path == filepath.Join(root, "proj") {
			project = s
		}
	}
	if project == nil {
		t.Fatalf("project source missing: %+v", inv.Sources)
	}
	var excluded bool
	for _, e := range project.Excludes {
		if e == canon(data) {
			excluded = true
		}
	}
	if !excluded {
		t.Fatalf("project does not exclude the live DB data dir %s: %v", canon(data), project.Excludes)
	}
	var noted bool
	for _, n := range project.Notes {
		if strings.Contains(n, "excluded from parent archive") && strings.Contains(n, "cannot be copied raw consistently") {
			noted = true
		}
	}
	if !noted {
		t.Fatalf("missing explanation on the project source: %v", project.Notes)
	}

	binds := sourcesWithPath(inv, model.KindBind, canon(data))
	if len(binds) != 1 {
		t.Fatalf("want the blocked DB data dir reported as its own bind source, got %d", len(binds))
	}
	if binds[0].State != model.StateRequiresConfig || !strings.Contains(binds[0].Reason, "cannot be copied raw consistently") {
		t.Fatalf("blocked bind source = %+v", binds[0])
	}
}

// A successfully probed database is covered by its native dump instead: the project still
// excludes the raw dir, but no blocked source is emitted.
func TestBindMountedLiveDBDataDirCoveredByDump(t *testing.T) {
	root := tempRoot(t)
	proj := filepath.Join(root, "proj")
	data := filepath.Join(proj, "data")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	inv := buildInv(t, data, root, "ok", nil)

	var project *model.Source
	for _, s := range inv.Sources {
		if s.Kind == model.KindProject {
			project = s
		}
	}
	if project == nil {
		t.Fatalf("project source missing: %+v", inv.Sources)
	}
	var excluded bool
	for _, e := range project.Excludes {
		if e == canon(data) {
			excluded = true
		}
	}
	if !excluded {
		t.Fatalf("project does not exclude the dumped DB data dir: %v", project.Excludes)
	}
	for _, s := range inv.Sources {
		if s.Kind == model.KindBind {
			if s.State != model.StateProtected {
				t.Fatalf("dump-covered bind state = %q (%s)", s.State, s.Reason)
			}
			if s.Meta["covered_by"] != "app-db" {
				t.Fatalf("covered_by = %q", s.Meta["covered_by"])
			}
		}
	}
	var dumps int
	for _, s := range inv.Sources {
		if s.Kind == model.KindPostgres {
			dumps++
		}
	}
	if dumps == 0 {
		t.Fatal("no postgres dump source was emitted")
	}
}

// databases[].force is the documented escape hatch: the operator accepts a raw copy of a
// live data dir that cannot be dumped, so the source stays archivable but is annotated.
func TestBindMountedLiveDBDataDirForced(t *testing.T) {
	root := tempRoot(t)
	data := filepath.Join(root, "pgdata")
	if err := os.MkdirAll(data, 0o755); err != nil {
		t.Fatal(err)
	}
	inv := buildInv(t, data, "", "auth", func(cfg *config.Config) {
		cfg.Databases = []config.DBOverride{{Container: "app-db", Force: true}}
	})
	binds := sourcesWithPath(inv, model.KindBind, canon(data))
	if len(binds) != 1 {
		t.Fatalf("want one bind source, got %d", len(binds))
	}
	if binds[0].State != model.StateDetected || binds[0].Reason != "" {
		t.Fatalf("forced bind = %q / %q, want an archivable detected source", binds[0].State, binds[0].Reason)
	}
	var noted bool
	for _, n := range binds[0].Notes {
		if strings.Contains(n, "forced by configuration") {
			noted = true
		}
	}
	if !noted {
		t.Fatalf("forced source is not annotated: %v", binds[0].Notes)
	}
}
