package dbs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"gokupper/internal/config"
	"gokupper/internal/dockerx"
	"gokupper/internal/sysutil"
)

// fakeDockerScript answers `docker exec` with stubbed database clients. It never talks to a
// real daemon: TEST_TOOLS decides which `command -v` probes succeed and the remaining
// TEST_* variables drive the stub behaviour.
const fakeDockerScript = `#!/bin/sh
set -u
if [ -n "${TEST_ARGS_FILE:-}" ]; then
    printf '%s PGPORT=%s PGHOST=%s MYSQL_TCP_PORT=%s\n' "$*" "${PGPORT:-}" "${PGHOST:-}" "${MYSQL_TCP_PORT:-}" >> "$TEST_ARGS_FILE"
fi
if [ "${1:-}" = cp ]; then
    cat > /dev/null
    exit 0
fi
if [ "${1:-}" = run ]; then
    if [ "${TEST_DOCKER_RUN_FAIL:-}" = 1 ]; then
        echo 'fake docker: run failed' >&2
        exit 1
    fi
    printf '%s' "${TEST_OCCUPIED:-}"
    exit 0
fi
if [ "$1" != "exec" ]; then
    echo "fake docker: unsupported command: $*" >&2
    exit 1
fi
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

tool_available() {
    case " ${TEST_TOOLS:-} " in
    *" $1 "*) return 0 ;;
    esac
    return 1
}

case "$prog" in
sh)
    script="$2"
    case "$script" in
    "command -v "*)
        name=$(printf '%s' "${script#command -v }" | tr -d "'")
        if tool_available "$name"; then
            printf '/usr/bin/%s\n' "$name"
            exit 0
        fi
        exit 1
        ;;
    *mongodump*)
        printf 'MONGO-ARCHIVE:%s' "${GOKUPPER_DB:-}"
        ;;
    *mongorestore*)
        cat > /dev/null
        ;;
    *)
        case "${GOKUPPER_JS:-}" in
        *getCollectionNames*) printf '%s\n' "${TEST_OCCUPIED:-0}" ;;
        *listDatabases*) printf 'app\ngoogle_test\nadmin\nlocal\n' ;;
        *hello*) printf '||7.0.5\n' ;;
        *)
            echo "fake docker: unsupported shell script: $script" >&2
            exit 1
            ;;
        esac
        ;;
    esac
    ;;
psql)
    sql=""
    while [ $# -gt 0 ]; do
        case "$1" in
        -c) sql="$2"; shift 2 ;;
        *) shift ;;
        esac
    done
    case "$sql" in
    "SELECT 1")
        if [ "${PGPASSWORD:-}" = "${TEST_PG_PASSWORD:-}" ]; then
            printf '1\n'
            exit 0
        fi
        echo 'psql: error: connection failed: no password supplied' >&2
        exit 2
        ;;
    "SHOW server_version") printf '16.2\n' ;;
    *pg_catalog.pg_database*) printf 'app|postgres\ngoogle_test|postgres\n' ;;
    *pg_largeobject_metadata*) printf '%s\n' "${TEST_OCCUPIED:-0}" ;;
    *)
        echo "fake psql: unsupported statement: $sql" >&2
        exit 1
        ;;
    esac
    ;;
pg_dump)
    db=""
    while [ $# -gt 0 ]; do
        case "$1" in
        -d) db="$2"; shift 2 ;;
        *) shift ;;
        esac
    done
    printf 'PGDUMP:%s' "$db"
    ;;
pg_dumpall) printf -- '-- globals\nCREATE ROLE app;\n' ;;
pg_restore) cat > /dev/null ;;
mysql|mariadb)
    sql=""
    while [ $# -gt 0 ]; do
        case "$1" in
        -e) sql="$2"; shift 2 ;;
        *) shift ;;
        esac
    done
    case "$sql" in
    "SELECT 1")
        if [ "${MYSQL_PWD:-}" = "${TEST_MYSQL_PASSWORD:-}" ]; then
            printf '1\n'
            exit 0
        fi
        echo 'ERROR 1045 (28000): Access denied for user' >&2
        exit 1
        ;;
    "SELECT VERSION()") printf '8.0.36\n' ;;
    "SHOW DATABASES") printf 'app\ninformation_schema\nmysql\nperformance_schema\nsys\n' ;;
    *information_schema.routines*) printf '%s\n' "${TEST_OCCUPIED:-0}" ;;
    *information_schema.tables*) ;;
    *mysql.user*) printf 'appuser\t%%\n' ;;
    "SHOW CREATE USER"*)
        acct=${sql#SHOW CREATE USER }
        case "$acct" in
        *root*) echo "fake mysql: root must never be dumped" >&2; exit 1 ;;
        esac
        if [ -n "${TEST_MYSQL_RAW_HASH:-}" ]; then
            printf "CREATE USER '%s'@'%%' IDENTIFIED WITH 'caching_sha2_password' AS 0x2441243030352411 22 33\tFF REQUIRE NONE\n" "$(printf '%s' "$acct" | tr -d "'" | cut -d@ -f1)"
            exit 0
        fi
        printf "CREATE USER '%s' IDENTIFIED BY 'appuser-secret'\n" "$(printf '%s' "$acct" | tr -d "'" | cut -d@ -f1)"
        ;;
    "SHOW GRANTS"*) printf 'GRANT ALL PRIVILEGES ON app.* TO appuser\n' ;;
    *)
        echo "fake $prog: unsupported statement: $sql" >&2
        exit 1
        ;;
    esac
    ;;
mysqldump|mariadb-dump)
    db=""
    for a in "$@"; do
        db="$a"
    done
    printf -- '-- mysqldump %s\n-- table data\n' "$db"
    ;;
redis-cli|valkey-cli)
    while [ $# -gt 0 ]; do
        case "$1" in
        --no-auth-warning) shift ;;
        -p|-s) shift 2 ;;
        *) break ;;
        esac
    done
    cmd="${1:-}"; shift || true
    case "$cmd" in
    PING) printf 'PONG\n' ;;
    INFO)
        case "${1:-}" in
        server) printf 'redis_version:7.2.4\r\nredis_mode:standalone\r\n' ;;
        persistence) printf 'rdb_bgsave_in_progress:0\r\naof_rewrite_in_progress:0\r\n' ;;
        esac
        ;;
    CONFIG)
        if [ "${TEST_REDIS_CONFIG_DISABLED:-}" = 1 ]; then
            echo "ERR unknown command 'CONFIG', with args beginning with: 'GET'" >&2
            exit 1
        fi
        key="${2:-}"
        val=""
        case "$key" in
        save) val="${TEST_REDIS_SAVE:-}" ;;
        appendonly) val="${TEST_REDIS_APPENDONLY:-no}" ;;
        esac
        printf '%s\n%s\n' "$key" "$val"
        ;;
    --rdb) printf 'REDIS0009fixturesnapshot' > "$1" ;;
    *)
        echo "fake redis-cli: unsupported command: $cmd" >&2
        exit 1
        ;;
    esac
    ;;
*)
    # cat/rm of the RDB staging file and anything else harmless: run it for real.
    exec "$prog" "$@"
    ;;
esac
`

// fixtureLogger returns a logger whose output is captured for redaction assertions.
func fixtureLogger(t *testing.T) (*sysutil.Logger, *bytes.Buffer) {
	t.Helper()
	buf := &bytes.Buffer{}
	return sysutil.NewLogger(filepath.Join(t.TempDir(), "logs"), 0, buf), buf
}

// fixtureDocker installs the fake docker binary and returns a client pointing at it.
func fixtureDocker(t *testing.T, log *sysutil.Logger, cfg *config.Config) *Env {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(bin, []byte(fakeDockerScript), 0o700); err != nil {
		t.Fatal(err)
	}
	if cfg == nil {
		cfg = config.Default()
	}
	return &Env{D: &dockerx.Docker{Bin: bin}, Cfg: cfg, Log: log}
}

func pgFixtureContainer() *dockerx.Container {
	return &dockerx.Container{
		Name: "app-db", Image: "postgres:16", Running: true,
		Env: map[string]string{"POSTGRES_USER": "postgres", "POSTGRES_PASSWORD": "pg-fixture-secret", "POSTGRES_DB": "app"},
	}
}

func TestPostgresProbeDumpAndGlobals(t *testing.T) {
	t.Setenv("TEST_TOOLS", "psql pg_dump pg_restore pg_dumpall")
	t.Setenv("TEST_PG_PASSWORD", "pg-fixture-secret")
	log, out := fixtureLogger(t)
	e := fixtureDocker(t, log, nil)
	c := pgFixtureContainer()
	in := &Instance{C: c, Kind: Postgres, DataDirs: DataDirsFor(c, Postgres)}

	a := AdapterFor(Postgres)
	if err := a.Probe(context.Background(), e, in); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if in.State != "ok" {
		t.Fatalf("state = %q (%s), want ok", in.State, in.Reason)
	}
	if in.Version != "16.2" || in.Major != "16" {
		t.Fatalf("version = %q major %q", in.Version, in.Major)
	}
	var names []string
	for _, db := range in.DBs {
		names = append(names, db.Name)
	}
	if strings.Join(names, ",") != "app,google_test" {
		t.Fatalf("databases = %v", names)
	}
	if in.Creds.Password != "pg-fixture-secret" || in.Creds.User != "postgres" {
		t.Fatalf("creds = %+v", in.Creds)
	}

	var dump bytes.Buffer
	if err := a.DumpDB(context.Background(), e, in, "google_test", &dump); err != nil {
		t.Fatalf("dump: %v", err)
	}
	if dump.String() != "PGDUMP:google_test" {
		t.Fatalf("dump = %q", dump.String())
	}

	var globals bytes.Buffer
	if ok, err := a.DumpGlobals(context.Background(), e, in, &globals); err != nil || !ok {
		t.Fatalf("globals: %v ok=%v", err, ok)
	}
	if !strings.Contains(globals.String(), "CREATE ROLE app;") {
		t.Fatalf("globals = %q", globals.String())
	}

	// The resolved password must be registered as a secret: it can never reach the log.
	log.Printf("dump finished with credential %s", in.Creds.Password)
	if strings.Contains(out.String(), "pg-fixture-secret") {
		t.Fatalf("password leaked into the log: %q", out.String())
	}
	if !strings.Contains(out.String(), "***") {
		t.Fatalf("password was not redacted: %q", out.String())
	}
}

func TestPostgresProbeAuthFailure(t *testing.T) {
	t.Setenv("TEST_TOOLS", "psql pg_dump pg_restore pg_dumpall")
	t.Setenv("TEST_PG_PASSWORD", "some-other-password")
	e := fixtureDocker(t, nil, nil)
	c := pgFixtureContainer()
	in := &Instance{C: c, Kind: Postgres, DataDirs: DataDirsFor(c, Postgres)}
	if err := AdapterFor(Postgres).Probe(context.Background(), e, in); err == nil {
		t.Fatal("expected the probe to fail")
	}
	if in.State != "auth_failed" || !strings.Contains(in.Reason, "no working credential") {
		t.Fatalf("state = %q reason %q", in.State, in.Reason)
	}
}

func TestPostgresProbeUnsupportedWithoutTools(t *testing.T) {
	t.Setenv("TEST_TOOLS", "")
	e := fixtureDocker(t, nil, nil)
	c := pgFixtureContainer()
	in := &Instance{C: c, Kind: Postgres, DataDirs: DataDirsFor(c, Postgres)}
	if err := AdapterFor(Postgres).Probe(context.Background(), e, in); err == nil || in.State != "unsupported" {
		t.Fatalf("state = %q err %v", in.State, err)
	}
}

func TestMySQLProbeDumpAndGlobals(t *testing.T) {
	t.Setenv("TEST_TOOLS", "mysql mysqldump")
	t.Setenv("TEST_MYSQL_PASSWORD", "my-fixture-secret")
	log, out := fixtureLogger(t)
	e := fixtureDocker(t, log, nil)
	c := &dockerx.Container{
		Name: "app-mysql", Image: "mysql:8", Running: true,
		Env: map[string]string{"MYSQL_ROOT_PASSWORD": "my-fixture-secret"},
	}
	in := &Instance{C: c, Kind: MySQL, DataDirs: DataDirsFor(c, MySQL)}

	a := AdapterFor(MySQL)
	if err := a.Probe(context.Background(), e, in); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if in.State != "ok" || in.Version != "8.0.36" {
		t.Fatalf("state = %q version %q (%s)", in.State, in.Version, in.Reason)
	}
	if in.Extra["client"] != "mysql" || in.Extra["dumper"] != "mysqldump" {
		t.Fatalf("tools = %+v", in.Extra)
	}
	if len(in.DBs) != 1 || in.DBs[0].Name != "app" {
		t.Fatalf("databases = %+v", in.DBs)
	}

	var globals bytes.Buffer
	if ok, err := a.DumpGlobals(context.Background(), e, in, &globals); err != nil || !ok {
		t.Fatalf("globals: %v ok=%v", err, ok)
	}
	sql := globals.String()
	if !strings.Contains(sql, "-- NOTE: root accounts intentionally excluded from automated grant restore") {
		t.Fatalf("globals header = %q", sql)
	}
	if !strings.Contains(sql, "CREATE USER IF NOT EXISTS") || !strings.Contains(sql, "GRANT ALL PRIVILEGES") {
		t.Fatalf("globals body = %q", sql)
	}
	if strings.Contains(sql, "CREATE USER IF NOT EXISTS 'root'") || strings.Contains(sql, "TO 'root'") {
		t.Fatalf("root account leaked into the grants dump: %q", sql)
	}

	var dump bytes.Buffer
	if err := a.DumpDB(context.Background(), e, in, "app", &dump); err != nil {
		t.Fatalf("dump: %v", err)
	}
	if !strings.Contains(dump.String(), "-- mysqldump app") {
		t.Fatalf("dump = %q", dump.String())
	}

	log.Printf("mysql dump completed with %s", in.Creds.Password)
	if strings.Contains(out.String(), "my-fixture-secret") {
		t.Fatalf("password leaked into the log: %q", out.String())
	}
}

func TestMongoProbeAndDump(t *testing.T) {
	t.Setenv("TEST_TOOLS", "mongosh mongodump mongorestore")
	log, out := fixtureLogger(t)
	e := fixtureDocker(t, log, nil)
	c := &dockerx.Container{
		Name: "app-mongo", Image: "mongo:7", Running: true,
		Env: map[string]string{"MONGO_INITDB_ROOT_USERNAME": "root", "MONGO_INITDB_ROOT_PASSWORD": "mongo-fixture-secret"},
	}
	in := &Instance{C: c, Kind: Mongo, DataDirs: DataDirsFor(c, Mongo)}

	a := AdapterFor(Mongo)
	if err := a.Probe(context.Background(), e, in); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if in.State != "ok" {
		t.Fatalf("state = %q (%s)", in.State, in.Reason)
	}
	var names []string
	for _, db := range in.DBs {
		names = append(names, db.Name)
	}
	if strings.Join(names, ",") != "app,google_test,admin" {
		t.Fatalf("databases = %v", names)
	}
	if in.Version != "7.0.5" {
		t.Fatalf("version = %q", in.Version)
	}

	var dump bytes.Buffer
	if err := a.DumpDB(context.Background(), e, in, "google_test", &dump); err != nil {
		t.Fatalf("dump: %v", err)
	}
	if dump.String() != "MONGO-ARCHIVE:google_test" {
		t.Fatalf("dump = %q", dump.String())
	}

	log.Printf("mongo dump used %s", in.Creds.Password)
	if strings.Contains(out.String(), "mongo-fixture-secret") {
		t.Fatalf("password leaked into the log: %q", out.String())
	}
}

func redisFixtureContainer() *dockerx.Container {
	return &dockerx.Container{Name: "app-cache", Image: "redis:7", Running: true}
}

func TestRedisCacheOnlyNeedsForce(t *testing.T) {
	t.Setenv("TEST_TOOLS", "redis-cli")
	c := redisFixtureContainer()

	t.Run("skipped by default", func(t *testing.T) {
		in := &Instance{C: c, Kind: Redis, DataDirs: DataDirsFor(c, Redis)}
		e := fixtureDocker(t, nil, nil)
		if err := AdapterFor(Redis).Probe(context.Background(), e, in); err == nil {
			t.Fatal("cache-only redis must not be backed up by default")
		}
		if in.State != "cache_only" {
			t.Fatalf("state = %q", in.State)
		}
		if !strings.Contains(in.Reason, "databases[].force=true") {
			t.Fatalf("reason = %q", in.Reason)
		}
	})

	t.Run("forced by databases[].force", func(t *testing.T) {
		cfg := config.Default()
		cfg.Databases = []config.DBOverride{{Container: "app-cache", Force: true}}
		e := fixtureDocker(t, nil, cfg)
		in := &Instance{C: c, Kind: Redis, DataDirs: DataDirsFor(c, Redis)}
		a := AdapterFor(Redis)
		if err := a.Probe(context.Background(), e, in); err != nil {
			t.Fatalf("probe: %v", err)
		}
		if in.State != "ok" {
			t.Fatalf("state = %q", in.State)
		}
		var noted bool
		for _, n := range in.Notes {
			if strings.Contains(n, "cache-only Redis forced by databases[].force") {
				noted = true
			}
		}
		if !noted {
			t.Fatalf("force note missing: %v", in.Notes)
		}
		var dump bytes.Buffer
		if err := a.DumpDB(context.Background(), e, in, "dataset", &dump); err != nil {
			t.Fatalf("dump: %v", err)
		}
		if !strings.HasPrefix(dump.String(), "REDIS") {
			t.Fatalf("dump = %q, want RDB bytes", dump.String())
		}
	})

	t.Run("persistent redis needs no force", func(t *testing.T) {
		t.Setenv("TEST_REDIS_SAVE", "3600 1")
		e := fixtureDocker(t, nil, nil)
		in := &Instance{C: c, Kind: Redis, DataDirs: DataDirsFor(c, Redis)}
		if err := AdapterFor(Redis).Probe(context.Background(), e, in); err != nil {
			t.Fatalf("probe: %v", err)
		}
		if in.State != "ok" || len(in.DBs) != 1 {
			t.Fatalf("state = %q dbs = %+v", in.State, in.DBs)
		}
	})

	t.Run("explicit skip wins", func(t *testing.T) {
		cfg := config.Default()
		cfg.Databases = []config.DBOverride{{Container: "app-cache", Skip: true}}
		e := fixtureDocker(t, nil, cfg)
		in := &Instance{C: c, Kind: Redis, DataDirs: DataDirsFor(c, Redis)}
		if err := AdapterFor(Redis).Probe(context.Background(), e, in); err == nil {
			t.Fatal("skip override must not probe successfully")
		}
		if in.State != "skipped" {
			t.Fatalf("state = %q", in.State)
		}
	})
}

func TestDatabaseDirsCoverNativeTools(t *testing.T) {
	cases := map[string][]string{
		Postgres: {"/var/lib/postgresql/data"},
		Mongo:    {"/data/db"},
		MySQL:    {"/var/lib/mysql"},
		Redis:    {"/data"},
	}
	for kind, want := range cases {
		c := &dockerx.Container{Image: kind + ":1"}
		dirs := DataDirsFor(c, kind)
		if len(dirs) == 0 || dirs[0] != want[0] {
			t.Errorf("%s: dirs = %v, want %v", kind, dirs, want)
		}
	}
	pg := &dockerx.Container{Image: "postgres:16", Env: map[string]string{"PGDATA": "/custom/pgdata"}}
	if !contains(DataDirsFor(pg, Postgres), "/custom/pgdata") {
		t.Errorf("PGDATA not covered: %v", DataDirsFor(pg, Postgres))
	}
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// MariaDB reaches the same adapter through MARIADB_* variables instead of MYSQL_*.
func TestMariaDBProbe(t *testing.T) {
	t.Setenv("TEST_TOOLS", "mariadb mariadb-dump")
	t.Setenv("TEST_MYSQL_PASSWORD", "maria-fixture-secret")
	e := fixtureDocker(t, nil, nil)
	c := &dockerx.Container{
		Name: "app-mariadb", Image: "mariadb:11", Running: true,
		Env: map[string]string{"MARIADB_ROOT_PASSWORD": "maria-fixture-secret"},
	}
	in := &Instance{C: c, Kind: MariaDB, DataDirs: DataDirsFor(c, MariaDB)}
	if err := AdapterFor(MariaDB).Probe(context.Background(), e, in); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if in.State != "ok" || in.Version != "8.0.36" {
		t.Fatalf("state = %q version %q (%s)", in.State, in.Version, in.Reason)
	}
	if in.Extra["client"] != "mariadb" || in.Extra["dumper"] != "mariadb-dump" {
		t.Fatalf("tools = %+v", in.Extra)
	}
}

// recordedInvocation returns every fake `docker` command line issued so far.
func recordedInvocations(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(b)
}

// recordArgs points the fake docker binary at a fresh log file.
func recordArgs(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "docker-args.log")
	t.Setenv("TEST_ARGS_FILE", p)
	return p
}

func TestMySQLQueryUsesRawAndPreservesBinaryHashes(t *testing.T) {
	t.Setenv("TEST_TOOLS", "mysql mysqldump")
	t.Setenv("TEST_MYSQL_PASSWORD", "my-fixture-secret")
	t.Setenv("TEST_MYSQL_RAW_HASH", "1")
	argsPath := recordArgs(t)
	cfg := config.Default()
	cfg.Databases = []config.DBOverride{{Container: "app-mysql", Port: 3307}}
	e := fixtureDocker(t, nil, cfg)
	c := &dockerx.Container{
		Name: "app-mysql", Image: "mysql:8", Running: true,
		Env: map[string]string{"MYSQL_ROOT_PASSWORD": "my-fixture-secret"},
	}
	in := &Instance{C: c, Kind: MySQL, DataDirs: DataDirsFor(c, MySQL)}
	a := AdapterFor(MySQL)
	if err := a.Probe(context.Background(), e, in); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if in.Creds.Port != 3307 {
		t.Fatalf("port = %d, want the databases[] override 3307", in.Creds.Port)
	}

	var globals bytes.Buffer
	if ok, err := a.DumpGlobals(context.Background(), e, in, &globals); err != nil || !ok {
		t.Fatalf("globals: %v ok=%v", err, ok)
	}
	want := "CREATE USER IF NOT EXISTS 'appuser'@'%' IDENTIFIED WITH 'caching_sha2_password' AS 0x2441243030352411 22 33\tFF REQUIRE NONE;"
	if !strings.Contains(globals.String(), want) {
		t.Fatalf("binary hash statement was mangled:\n got %q\nwant %q", globals.String(), want)
	}

	log := recordedInvocations(t, argsPath)
	if !strings.Contains(log, "-N -B --raw -e SHOW CREATE USER") {
		t.Fatalf("--raw is missing from the client invocation: %s", log)
	}
	if !strings.Contains(log, "-P 3307") {
		t.Fatalf("override port not passed to the client: %s", log)
	}
}

func TestMySQLSniffsPortAndSocket(t *testing.T) {
	t.Setenv("TEST_TOOLS", "mysql mysqldump")
	t.Setenv("TEST_MYSQL_PASSWORD", "my-fixture-secret")
	argsPath := recordArgs(t)
	e := fixtureDocker(t, nil, nil)
	c := &dockerx.Container{
		Name: "app-mysql", Image: "mysql:8", Running: true,
		Cmd: []string{"mysqld", "--port=3310", "--socket", "/run/mysqld/custom.sock"},
		Env: map[string]string{"MYSQL_ROOT_PASSWORD": "my-fixture-secret"},
	}
	in := &Instance{C: c, Kind: MySQL, DataDirs: DataDirsFor(c, MySQL)}
	if err := AdapterFor(MySQL).Probe(context.Background(), e, in); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if in.Creds.Port != 3310 {
		t.Fatalf("port = %d, want 3310 sniffed from the command line", in.Creds.Port)
	}
	if in.Creds.Socket != "/run/mysqld/custom.sock" {
		t.Fatalf("socket = %q", in.Creds.Socket)
	}
	log := recordedInvocations(t, argsPath)
	for _, want := range []string{"-P 3310", "-S /run/mysqld/custom.sock"} {
		if !strings.Contains(log, want) {
			t.Fatalf("client invocation misses %q: %s", want, log)
		}
	}
}

func TestPostgresConnectionTargeting(t *testing.T) {
	t.Setenv("TEST_TOOLS", "psql pg_dump pg_restore pg_dumpall")
	t.Setenv("TEST_PG_PASSWORD", "pg-fixture-secret")
	cases := []struct {
		name       string
		cmd        []string
		env        map[string]string
		ov         *config.DBOverride
		wantPort   int
		wantSocket string
	}{
		{name: "default", wantPort: 5432},
		{name: "cmd -c port", cmd: []string{"postgres", "-c", "port=5433"}, wantPort: 5433},
		{name: "cmd -cport compact", cmd: []string{"postgres", "-cport=5434"}, wantPort: 5434},
		{name: "cmd --port", cmd: []string{"postgres", "--port", "5435"}, wantPort: 5435},
		{name: "cmd -p", cmd: []string{"postgres", "-p", "5436"}, wantPort: 5436},
		{name: "PGPORT env", env: map[string]string{"PGPORT": "5437"}, wantPort: 5437},
		{name: "override wins", cmd: []string{"postgres", "-p", "5433"}, ov: &config.DBOverride{Port: 5499}, wantPort: 5499},
		{name: "override socket", ov: &config.DBOverride{Socket: "/var/run/postgresql"}, wantSocket: "/var/run/postgresql"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argsPath := recordArgs(t)
			cfg := config.Default()
			if tc.ov != nil {
				o := *tc.ov
				o.Container = "app-db"
				cfg.Databases = []config.DBOverride{o}
			}
			e := fixtureDocker(t, nil, cfg)
			c := pgFixtureContainer()
			c.Cmd = tc.cmd
			for k, v := range tc.env {
				c.Env[k] = v
			}
			in := &Instance{C: c, Kind: Postgres, DataDirs: DataDirsFor(c, Postgres)}
			if err := AdapterFor(Postgres).Probe(context.Background(), e, in); err != nil {
				t.Fatalf("probe: %v", err)
			}
			if in.Creds.Port != tc.wantPort {
				t.Fatalf("port = %d, want %d", in.Creds.Port, tc.wantPort)
			}
			if in.Creds.Socket != tc.wantSocket {
				t.Fatalf("socket = %q, want %q", in.Creds.Socket, tc.wantSocket)
			}
			log := recordedInvocations(t, argsPath)
			if tc.wantPort > 0 && !strings.Contains(log, "PGPORT="+strconv.Itoa(tc.wantPort)) {
				t.Fatalf("PGPORT=%d not passed to psql: %s", tc.wantPort, log)
			}
			if tc.wantSocket != "" && !strings.Contains(log, "PGHOST="+tc.wantSocket) {
				t.Fatalf("PGHOST not passed to psql: %s", log)
			}
		})
	}
}

func TestFilterPGGlobalsKeepsOtherRoles(t *testing.T) {
	const in = `-- globals
ALTER ROLE postgres WITH PASSWORD 'SCRAM-SHA-256$4096:abc';
ALTER ROLE "postgres" WITH SUPERUSER PASSWORD 'SCRAM-SHA-256$4096:def';
ALTER USER postgres PASSWORD 'md5ffff';
ALTER ROLE app WITH PASSWORD 'app-secret';
CREATE ROLE app WITH LOGIN PASSWORD 'app-secret';
ALTER ROLE postgres SET search_path TO public;
ALTER ROLE "POSTGRES" PASSWORD 'x';
GRANT app TO deployer;
`
	const want = `-- globals
-- gokupper: skipped superuser password alter for postgres
-- gokupper: skipped superuser password alter for postgres
-- gokupper: skipped superuser password alter for postgres
ALTER ROLE app WITH PASSWORD 'app-secret';
CREATE ROLE app WITH LOGIN PASSWORD 'app-secret';
ALTER ROLE postgres SET search_path TO public;
-- gokupper: skipped superuser password alter for POSTGRES
GRANT app TO deployer;
`
	got, err := io.ReadAll(filterPGGlobals(strings.NewReader(in), "postgres"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("filtered stream =\n%s\nwant\n%s", got, want)
	}

	// No superuser (unknown connection user): the stream must pass through untouched.
	raw, err := io.ReadAll(filterPGGlobals(strings.NewReader(in), ""))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != in {
		t.Fatalf("stream changed without a superuser:\n%s", raw)
	}

	// A stream without a trailing newline keeps its last line intact.
	got, err = io.ReadAll(filterPGGlobals(strings.NewReader("ALTER ROLE postgres PASSWORD 'x'"), "postgres"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "-- gokupper: skipped superuser password alter for postgres" {
		t.Fatalf("got %q", got)
	}
}

func TestFilterPGGlobalsIsStreamed(t *testing.T) {
	// A tiny read buffer exercises the incremental reader (no full-file buffering).
	r := filterPGGlobals(strings.NewReader("SELECT 1;\nALTER ROLE postgres PASSWORD 'x';\nSELECT 2;\n"), "postgres")
	buf := make([]byte, 5)
	var out strings.Builder
	for {
		n, err := r.Read(buf)
		out.Write(buf[:n])
		if err != nil {
			break
		}
	}
	want := "SELECT 1;\n-- gokupper: skipped superuser password alter for postgres\nSELECT 2;\n"
	if out.String() != want {
		t.Fatalf("streamed = %q, want %q", out.String(), want)
	}
}

func TestMongoURIEscapesSpaceAsPercent20(t *testing.T) {
	in := &Instance{Creds: Creds{User: "root", Password: "pa ss$wd+1/2@3", AuthDB: "admin"}}
	got := mongoURI(in, "27017")
	want := "mongodb://root:pa%20ss%24wd%2B1%2F2%403@localhost:27017/?authSource=admin&directConnection=true"
	if got != want {
		t.Fatalf("mongoURI = %q\nwant %q", got, want)
	}
	if strings.Contains(got, "+") {
		t.Fatalf("a space must never be encoded as '+' in userinfo: %q", got)
	}
	for _, enc := range []struct{ in, want string }{
		{"a b", "a%20b"},
		{"$", "%24"},
		{":", "%3A"},
		{"@", "%40"},
		{"/", "%2F"},
		{"%", "%25"},
		{"+", "%2B"},
	} {
		if got := encodeURIUserinfo(enc.in); got != enc.want {
			t.Fatalf("encodeURIUserinfo(%q) = %q, want %q", enc.in, got, enc.want)
		}
	}
}

func TestMongoPortResolution(t *testing.T) {
	c := &dockerx.Container{Name: "app-mongo", Image: "mongo:7", Cmd: []string{"mongod", "--port", "27019"}}
	if got := mongoPort(&Instance{C: c}); got != "27019" {
		t.Fatalf("sniffed port = %q", got)
	}
	if got := mongoPort(&Instance{C: c, Creds: Creds{Port: 27018}}); got != "27018" {
		t.Fatalf("override port = %q, want 27018", got)
	}
	if got := mongoPort(&Instance{C: &dockerx.Container{Name: "m"}}); got != "27017" {
		t.Fatalf("default port = %q", got)
	}
}

func TestRedisPortServerAndSocket(t *testing.T) {
	// Persistent (RDB saves configured) so the probe is not rejected as cache-only.
	t.Setenv("TEST_REDIS_SAVE", "3600 1")
	t.Run("sniffs --port and passes -p", func(t *testing.T) {
		t.Setenv("TEST_TOOLS", "redis-cli")
		argsPath := recordArgs(t)
		e := fixtureDocker(t, nil, nil)
		c := &dockerx.Container{Name: "app-cache", Image: "redis:7", Running: true, Cmd: []string{"redis-server", "--port", "6380"}}
		in := &Instance{C: c, Kind: Redis, DataDirs: DataDirsFor(c, Redis)}
		if err := AdapterFor(Redis).Probe(context.Background(), e, in); err != nil {
			t.Fatalf("probe: %v", err)
		}
		if in.Creds.Port != 6380 {
			t.Fatalf("port = %d", in.Creds.Port)
		}
		if log := recordedInvocations(t, argsPath); !strings.Contains(log, "-p 6380") {
			t.Fatalf("-p 6380 missing: %s", log)
		}
	})

	t.Run("override port wins", func(t *testing.T) {
		t.Setenv("TEST_TOOLS", "redis-cli")
		argsPath := recordArgs(t)
		cfg := config.Default()
		cfg.Databases = []config.DBOverride{{Container: "app-cache", Port: 6390}}
		e := fixtureDocker(t, nil, cfg)
		c := &dockerx.Container{Name: "app-cache", Image: "redis:7", Running: true, Cmd: []string{"redis-server", "--port", "6380"}}
		in := &Instance{C: c, Kind: Redis, DataDirs: DataDirsFor(c, Redis)}
		if err := AdapterFor(Redis).Probe(context.Background(), e, in); err != nil {
			t.Fatalf("probe: %v", err)
		}
		if in.Creds.Port != 6390 {
			t.Fatalf("port = %d, want the override 6390", in.Creds.Port)
		}
		if log := recordedInvocations(t, argsPath); !strings.Contains(log, "-p 6390") {
			t.Fatalf("-p 6390 missing: %s", log)
		}
	})

	t.Run("unix socket override", func(t *testing.T) {
		t.Setenv("TEST_TOOLS", "redis-cli")
		argsPath := recordArgs(t)
		cfg := config.Default()
		cfg.Databases = []config.DBOverride{{Container: "app-cache", Socket: "/run/redis/redis.sock"}}
		e := fixtureDocker(t, nil, cfg)
		c := &dockerx.Container{Name: "app-cache", Image: "redis:7", Running: true}
		in := &Instance{C: c, Kind: Redis, DataDirs: DataDirsFor(c, Redis)}
		if err := AdapterFor(Redis).Probe(context.Background(), e, in); err != nil {
			t.Fatalf("probe: %v", err)
		}
		log := recordedInvocations(t, argsPath)
		if !strings.Contains(log, "-s /run/redis/redis.sock") {
			t.Fatalf("-s socket missing: %s", log)
		}
		if strings.Contains(log, "-p ") {
			t.Fatalf("socket-only connection must not pass -p: %s", log)
		}
	})

	t.Run("valkey-cli fallback", func(t *testing.T) {
		t.Setenv("TEST_TOOLS", "valkey-cli")
		argsPath := recordArgs(t)
		e := fixtureDocker(t, nil, nil)
		c := &dockerx.Container{Name: "app-cache", Image: "valkey/valkey:8", Running: true}
		in := &Instance{C: c, Kind: Valkey, DataDirs: DataDirsFor(c, Valkey)}
		if err := AdapterFor(Valkey).Probe(context.Background(), e, in); err != nil {
			t.Fatalf("probe: %v", err)
		}
		if in.Extra["cli"] != "valkey-cli" {
			t.Fatalf("cli = %q", in.Extra["cli"])
		}
		if log := recordedInvocations(t, argsPath); !strings.Contains(log, "valkey-cli --no-auth-warning") {
			t.Fatalf("valkey-cli was not used: %s", log)
		}
	})
}

// A renamed CONFIG command says nothing about persistence: the instance must stay
// backup-able instead of being misclassified as a cache.
func TestRedisRenamedConfigIsPersistent(t *testing.T) {
	t.Setenv("TEST_TOOLS", "redis-cli")
	t.Setenv("TEST_REDIS_CONFIG_DISABLED", "1")
	e := fixtureDocker(t, nil, nil)
	c := redisFixtureContainer()
	in := &Instance{C: c, Kind: Redis, DataDirs: DataDirsFor(c, Redis)}
	if err := AdapterFor(Redis).Probe(context.Background(), e, in); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if in.State != "ok" {
		t.Fatalf("state = %q, want ok (CONFIG unavailable must not mean cache-only)", in.State)
	}
	var noted bool
	for _, n := range in.Notes {
		if strings.Contains(n, "CONFIG command unavailable; assuming persistent") {
			noted = true
		}
	}
	if !noted {
		t.Fatalf("persistence assumption not noted: %v", in.Notes)
	}
	if len(in.DBs) != 1 || in.DBs[0].Name != "dataset" {
		t.Fatalf("databases = %+v", in.DBs)
	}
}

func TestRedisAppendOnlyIsPersistent(t *testing.T) {
	t.Setenv("TEST_TOOLS", "redis-cli")
	t.Setenv("TEST_REDIS_APPENDONLY", "yes")
	e := fixtureDocker(t, nil, nil)
	c := redisFixtureContainer()
	in := &Instance{C: c, Kind: Redis, DataDirs: DataDirsFor(c, Redis)}
	if err := AdapterFor(Redis).Probe(context.Background(), e, in); err != nil {
		t.Fatalf("probe: %v", err)
	}
	if in.State != "ok" {
		t.Fatalf("state = %q, want ok", in.State)
	}
}

func TestRedisRestoreRemovesStaleAOF(t *testing.T) {
	t.Setenv("TEST_TOOLS", "redis-cli")
	t.Run("cleanup before the RDB copy", func(t *testing.T) {
		argsPath := recordArgs(t)
		e := fixtureDocker(t, nil, nil)
		c := &dockerx.Container{Name: "app-cache", Image: "redis:7", Running: false}
		in := &Instance{C: c, Kind: Redis, DataDirs: DataDirsFor(c, Redis)}
		if err := AdapterFor(Redis).RestoreDB(context.Background(), e, in, DBInfo{Name: "dataset"}, strings.NewReader("REDIS0009data")); err != nil {
			t.Fatalf("restore: %v", err)
		}
		log := recordedInvocations(t, argsPath)
		if !strings.Contains(log, "run --rm --network none") || !strings.Contains(log, "--volumes-from app-cache") {
			t.Fatalf("AOF cleanup container not started: %s", log)
		}
		if !strings.Contains(log, "rm -rf /data/appendonlydir /data/appendonly.aof*") {
			t.Fatalf("stale AOF paths not removed: %s", log)
		}
		if !strings.Contains(log, "cp - app-cache:/data") {
			t.Fatalf("dump.rdb was not copied into /data: %s", log)
		}
		var noted bool
		for _, n := range in.Notes {
			if strings.Contains(n, "removed stale AOF files") {
				noted = true
			}
		}
		if !noted {
			t.Fatalf("cleanup not recorded in notes: %v", in.Notes)
		}
	})

	t.Run("cleanup failure does not fail the restore", func(t *testing.T) {
		t.Setenv("TEST_DOCKER_RUN_FAIL", "1")
		e := fixtureDocker(t, nil, nil)
		c := &dockerx.Container{Name: "app-cache", Image: "redis:7", Running: false}
		in := &Instance{C: c, Kind: Redis, DataDirs: DataDirsFor(c, Redis)}
		if err := AdapterFor(Redis).RestoreDB(context.Background(), e, in, DBInfo{Name: "dataset"}, strings.NewReader("REDIS0009data")); err != nil {
			t.Fatalf("restore must still succeed: %v", err)
		}
		var noted bool
		for _, n := range in.Notes {
			if strings.Contains(n, "could not remove stale AOF files") {
				noted = true
			}
		}
		if !noted {
			t.Fatalf("failed cleanup not noted: %v", in.Notes)
		}
	})

	t.Run("running container is refused", func(t *testing.T) {
		e := fixtureDocker(t, nil, nil)
		c := redisFixtureContainer()
		in := &Instance{C: c, Kind: Redis, DataDirs: DataDirsFor(c, Redis)}
		if err := AdapterFor(Redis).RestoreDB(context.Background(), e, in, DBInfo{Name: "dataset"}, strings.NewReader("x")); err == nil {
			t.Fatal("restoring into a running redis must be refused")
		}
	})
}

// Occupied decides whether a restore may drop what is on the target, so "unknown" must surface
// as an error instead of looking like an empty database.
func TestOccupied(t *testing.T) {
	t.Setenv("TEST_TOOLS", "psql pg_dump pg_restore pg_dumpall mysql mysqldump mongosh mongodump mongorestore redis-cli")
	t.Setenv("TEST_PG_PASSWORD", "pg-fixture-secret")
	t.Setenv("TEST_MYSQL_PASSWORD", "my-fixture-secret")
	for _, tc := range []struct {
		kind    string
		c       *dockerx.Container
		db      string
		full    string // what the server answers when it holds data
		empty   string
		unknown string
	}{
		{Postgres, pgFixtureContainer(), "app", "3", "0", "garbage"},
		{MySQL, &dockerx.Container{Name: "app-my", Image: "mysql:8", Running: true, Env: map[string]string{"MYSQL_ROOT_PASSWORD": "my-fixture-secret"}}, "app", "3", "0", "garbage"},
		{Mongo, &dockerx.Container{Name: "app-mongo", Image: "mongo:7", Running: true}, "app", "3", "0", "garbage"},
		{Mongo, &dockerx.Container{Name: "app-mongo", Image: "mongo:7", Running: true}, "admin", "3", "0", "garbage"},
		{Redis, &dockerx.Container{Name: "app-cache", Image: "redis:7"}, "dataset", "/data/dump.rdb", "", ""},
	} {
		t.Run(tc.kind+"/"+tc.db, func(t *testing.T) {
			ctx := context.Background()
			e := fixtureDocker(t, nil, nil)
			a := AdapterFor(tc.kind)
			in := &Instance{C: tc.c, Kind: tc.kind}
			if err := a.Probe(ctx, e, in); err != nil {
				t.Fatal(err)
			}
			db := DBInfo{Name: tc.db}
			t.Setenv("TEST_OCCUPIED", tc.full)
			if got, err := a.Occupied(ctx, e, in, db); err != nil || !strings.Contains(got, tc.full) {
				t.Errorf("populated target: %q, %v", got, err)
			}
			t.Setenv("TEST_OCCUPIED", tc.empty)
			if got, err := a.Occupied(ctx, e, in, db); err != nil || got != "" {
				t.Errorf("empty target: %q, %v", got, err)
			}
			if tc.kind == Redis {
				t.Setenv("TEST_DOCKER_RUN_FAIL", "1")
			} else {
				t.Setenv("TEST_OCCUPIED", tc.unknown)
				if got, err := a.Occupied(ctx, e, in, DBInfo{Name: "not-on-this-server"}); err != nil || got != "" {
					t.Errorf("missing database: %q, %v", got, err)
				}
			}
			if got, err := a.Occupied(ctx, e, in, db); err == nil {
				t.Errorf("a failed check was reported as %q", got)
			}
		})
	}
}

// `docker cp -` gets the snapshot as a stream: it can be larger than the free memory.
func TestRedisRestoreStreamsTheSnapshot(t *testing.T) {
	dir := t.TempDir()
	docker := filepath.Join(dir, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\nif [ \"$1\" = cp ]; then exec tar -tvf - > '"+dir+"/listing'; fi\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	const size = 256 << 20
	rdb, err := os.Create(filepath.Join(dir, "dump.rdb"))
	if err != nil {
		t.Fatal(err)
	}
	defer rdb.Close()
	if err := rdb.Truncate(size); err != nil { // sparse: takes no disk space
		t.Fatal(err)
	}
	e := &Env{D: &dockerx.Docker{Bin: docker}, Cfg: config.Default()}
	in := &Instance{C: &dockerx.Container{Name: "app-cache", Image: "redis:7"}, Kind: Redis}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if err := AdapterFor(Redis).RestoreDB(context.Background(), e, in, DBInfo{Name: "dataset"}, rdb); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if used := after.TotalAlloc - before.TotalAlloc; used > 16<<20 {
		t.Errorf("restoring a %d MiB snapshot allocated %d MiB", size>>20, used>>20)
	}
	b, err := os.ReadFile(filepath.Join(dir, "listing"))
	if err != nil || !strings.Contains(string(b), strconv.Itoa(size)) || !strings.Contains(string(b), "999/999") || !strings.Contains(string(b), "dump.rdb") {
		t.Fatalf("docker received %q, %v", b, err)
	}
}

type shortReader struct{ io.Reader }

func (shortReader) Len() int { return 100 }

func TestRedisRestoreFailsOnShortSnapshot(t *testing.T) {
	e := fixtureDocker(t, nil, nil)
	in := &Instance{C: &dockerx.Container{Name: "app-cache", Image: "redis:7"}, Kind: Redis}
	if err := AdapterFor(Redis).RestoreDB(context.Background(), e, in, DBInfo{}, shortReader{strings.NewReader("REDIS")}); err == nil {
		t.Fatal("a truncated snapshot must fail the restore")
	}
}

func TestOverridePasswordStaysOutOfTheConfiguration(t *testing.T) {
	docker := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\necho from-file\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Databases = []config.DBOverride{{Container: "db", PasswordFile: "/run/secrets/db"}}
	e := &Env{D: &dockerx.Docker{Bin: docker}, Cfg: cfg}
	ov := applyOverride(context.Background(), e, &Instance{C: &dockerx.Container{Name: "db"}})
	if ov == nil || ov.Password != "from-file" {
		t.Fatalf("override = %+v", ov)
	}
	if got := cfg.Databases[0].Password; got != "" {
		t.Fatalf("the configuration now contains the password %q", got)
	}
}

func TestAuthFailedIgnoresNames(t *testing.T) {
	for stderr, want := range map[string]bool{
		`FATAL: password authentication failed for user "app"`:               true,
		`ERROR 1045 (28000): Access denied for user 'app'@'localhost'`:       true,
		`error parsing command line: sasl conversation error: auth error: x`: true,
		`relation "auth_users" does not exist`:                               false,
	} {
		err := fmt.Errorf("wrapped: %w", &dockerx.ExecError{Tool: "pg_dump", Err: errors.New("exit status 1"), Stderr: stderr})
		if got := AuthFailed(err); got != want {
			t.Errorf("AuthFailed(%s) = %v", stderr, got)
		}
	}
}
