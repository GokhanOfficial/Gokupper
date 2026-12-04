package dbs

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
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
    *information_schema.tables*) ;;
    *mysql.user*) printf 'appuser\t%%\n' ;;
    "SHOW CREATE USER"*)
        acct=${sql#SHOW CREATE USER }
        case "$acct" in
        *root*) echo "fake mysql: root must never be dumped" >&2; exit 1 ;;
        esac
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
redis-cli)
    case "${1:-}" in
    --no-auth-warning) shift ;;
    esac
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
        key="${2:-}"
        val=""
        case "$key" in
        save) val="${TEST_REDIS_SAVE:-}" ;;
        appendonly) val=no ;;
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
