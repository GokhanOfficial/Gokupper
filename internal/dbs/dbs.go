// Package dbs detects database containers and implements per-engine backup/restore adapters
// that run native tools through `docker exec` (no ports, no extra networks, no TTY).
package dbs

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"path"
	"strings"

	"gokupper/internal/config"
	"gokupper/internal/dockerx"
	"gokupper/internal/sysutil"
)

// Engine kinds.
const (
	Postgres = "postgres"
	Mongo    = "mongodb"
	MySQL    = "mysql"
	MariaDB  = "mariadb"
	Redis    = "redis"
	Valkey   = "valkey"
)

// DBInfo is one logical database in an instance.
type DBInfo struct {
	Name  string
	Owner string
	Note  string
}

type Creds struct {
	User     string
	Password string
	AuthDB   string
	DB       string
	Origin   string // where it came from (env, secret file, override) - never the value
	// Port is the TCP port the client talks to (0 = engine default / socket only).
	Port int
	// Socket is a unix socket path the client connects to instead of TCP ("" = TCP).
	Socket string
}

// Instance is a database server found inside a container.
type Instance struct {
	C        *dockerx.Container
	Kind     string
	Evidence []string
	DataDirs []string // container paths that hold raw data (covered by native dump)
	Creds    Creds
	Version  string
	Major    string
	DBs      []DBInfo
	State    string // "ok", "auth_failed", "unsupported", "unreachable", "cache_only", "skipped"
	Reason   string
	Notes    []string
	Cold     bool // container not running
	Extra    map[string]string
}

func (i *Instance) Note(s string) { i.Notes = append(i.Notes, s) }

// hasDB reports whether Probe listed the database.
func (i *Instance) hasDB(name string) bool {
	for _, d := range i.DBs {
		if d.Name == name {
			return true
		}
	}
	return false
}

// Env bundles the dependencies of adapters.
type Env struct {
	D   *dockerx.Docker
	Cfg *config.Config
	// Log is optional. When set, every credential an adapter resolves is registered
	// as a secret so it can never reach the log file.
	Log *sysutil.Logger
}

// registerSecret tells the logger that s must never be written out. It is nil-safe:
// adapters stay usable with an Env that has no logger (tests, one-shot callers).
func (e *Env) registerSecret(s string) {
	if e != nil && e.Log != nil && s != "" {
		e.Log.AddSecret(s)
	}
}

// Adapter is implemented once per database engine. Adding an engine = one new file.
type Adapter interface {
	Probe(ctx context.Context, e *Env, in *Instance) error
	DumpDB(ctx context.Context, e *Env, in *Instance, db string, w io.Writer) error
	DumpGlobals(ctx context.Context, e *Env, in *Instance, w io.Writer) (bool, error)
	RestoreGlobals(ctx context.Context, e *Env, in *Instance, r io.Reader) error
	RestoreDB(ctx context.Context, e *Env, in *Instance, db DBInfo, r io.Reader) error
	// Occupied describes the existing data a restore of db would replace, or returns "" when
	// there is none. It runs after Probe (Redis: on the not yet started container) and only
	// reads. An error means "unknown", which callers must not treat as empty.
	Occupied(ctx context.Context, e *Env, in *Instance, db DBInfo) (string, error)
	DumpEntry() string    // file name inside the archive for a database dump
	GlobalsEntry() string // ditto for globals ("" if none)
}

// AdapterFor returns the adapter for a kind.
func AdapterFor(kind string) Adapter {
	switch kind {
	case Postgres:
		return pgAdapter{}
	case Mongo:
		return mongoAdapter{}
	case MySQL, MariaDB:
		return mysqlAdapter{}
	case Redis, Valkey:
		return redisAdapter{}
	}
	return nil
}

// ---- detection (multiple evidence, never name only) ----

var imageKinds = map[string]string{
	"postgres": Postgres, "postgresql": Postgres, "pgvector": Postgres, "postgis": Postgres, "timescaledb": Postgres,
	"mongo": Mongo, "mongodb": Mongo, "mongodb-community-server": Mongo,
	"mysql": MySQL, "percona-server": MySQL, "mysql-server": MySQL,
	"mariadb": MariaDB,
	"redis":   Redis, "redis-stack-server": Redis, "valkey": Valkey,
}

var mountHints = map[string]string{
	"/var/lib/postgresql": Postgres, "/bitnami/postgresql": Postgres,
	"/data/db": Mongo, "/bitnami/mongodb": Mongo,
	"/var/lib/mysql": MySQL, "/bitnami/mysql": MySQL, "/bitnami/mariadb": MariaDB,
}

var cmdHints = map[string]string{
	"postgres": Postgres, "mongod": Mongo, "mysqld": MySQL, "mariadbd": MariaDB,
	"redis-server": Redis, "valkey-server": Valkey,
}

var portHints = map[string]string{"5432/tcp": Postgres, "27017/tcp": Mongo, "3306/tcp": MySQL, "6379/tcp": Redis}

func imageBase(img string) string {
	if i := strings.Index(img, "@"); i >= 0 {
		img = img[:i]
	}
	b := path.Base(img)
	if i := strings.Index(b, ":"); i >= 0 {
		b = b[:i]
	}
	return strings.ToLower(b)
}

// Detect scores image, command, mounts, environment and ports. Threshold 3 (image/cmd/mount=2, env/port=1).
func Detect(c *dockerx.Container) (kind string, evidence []string, ok bool) {
	score := map[string]int{}
	ev := map[string][]string{}
	add := func(k string, n int, why string) { score[k] += n; ev[k] = append(ev[k], why) }
	if k, ok := imageKinds[imageBase(c.Image)]; ok {
		add(k, 2, "image")
	}
	for _, tok := range append(append([]string{}, c.Entrypoint...), c.Cmd...) {
		if k, ok := cmdHints[path.Base(tok)]; ok {
			add(k, 2, "command")
			break
		}
	}
	for _, m := range c.Mounts {
		for pfx, k := range mountHints {
			if m.Destination == pfx || strings.HasPrefix(m.Destination, pfx+"/") {
				add(k, 2, "mount")
				break
			}
		}
	}
	for k, prefixes := range map[string][]string{
		Postgres: {"POSTGRES_USER", "POSTGRES_PASSWORD", "POSTGRES_DB", "PGDATA", "POSTGRES_PASSWORD_FILE"},
		Mongo:    {"MONGO_INITDB_ROOT_USERNAME", "MONGO_INITDB_ROOT_PASSWORD", "MONGO_INITDB_DATABASE"},
		MySQL:    {"MYSQL_ROOT_PASSWORD", "MYSQL_ROOT_PASSWORD_FILE", "MYSQL_ALLOW_EMPTY_PASSWORD", "MYSQL_RANDOM_ROOT_PASSWORD"},
		MariaDB:  {"MARIADB_ROOT_PASSWORD", "MARIADB_ROOT_PASSWORD_FILE", "MARIADB_ALLOW_EMPTY_ROOT_PASSWORD", "MARIADB_RANDOM_ROOT_PASSWORD"},
	} {
		for _, p := range prefixes {
			if _, ok := c.Env[p]; ok {
				add(k, 1, "env")
				break
			}
		}
	}
	for _, p := range c.ExposedPorts {
		if k, ok := portHints[p]; ok {
			add(k, 1, "port")
		}
	}
	best, bs := "", 0
	for k, s := range score {
		if s > bs || (s == bs && k < best) {
			best, bs = k, s
		}
	}
	// A MySQL image with MARIADB_ env (or vice versa) is resolved by the image evidence already.
	if bs >= 3 {
		return best, ev[best], true
	}
	return "", nil, false
}

// DataDirsFor returns container paths holding raw data for a kind.
func DataDirsFor(c *dockerx.Container, kind string) []string {
	switch kind {
	case Postgres:
		d := []string{"/var/lib/postgresql/data", "/var/lib/postgresql", "/bitnami/postgresql"}
		if p := c.Env["PGDATA"]; p != "" {
			d = append(d, p)
		}
		return d
	case Mongo:
		return []string{"/data/db", "/bitnami/mongodb"}
	case MySQL, MariaDB:
		return []string{"/var/lib/mysql", "/bitnami/mysql", "/bitnami/mariadb"}
	case Redis, Valkey:
		return []string{"/data"}
	}
	return nil
}

// ---- credential discovery ----

// envOrFile resolves VAR or VAR_FILE (Docker secrets, /run/secrets) from the container.
func envOrFile(ctx context.Context, e *Env, c *dockerx.Container, name string) (val, origin string) {
	if v, ok := c.Env[name]; ok && v != "" {
		e.registerSecret(v)
		return v, "env:" + name
	}
	if f, ok := c.Env[name+"_FILE"]; ok && f != "" {
		if c.Running {
			if v, err := e.D.ReadFile(ctx, c.Name, f); err == nil {
				e.registerSecret(v)
				return v, "secret:" + name + "_FILE"
			}
		}
		// Stopped container: the secret normally lives in a host bind mount, but the
		// inspect data only exposes the container-side destination for it and a stopped
		// container cannot be exec'd. Configure databases[].password/password_file for
		// such containers instead of guessing a host path.
	}
	return "", ""
}

// applyOverride returns a copy of the configured override with its password_file resolved. The
// configuration itself is never changed: it is hashed into the manifest and can be archived.
func applyOverride(ctx context.Context, e *Env, in *Instance) *config.DBOverride {
	configured := e.Cfg.Override(in.C.Name)
	if configured == nil {
		return nil
	}
	ov := *configured
	if ov.PasswordFile != "" && ov.Password == "" {
		if v, err := e.D.ReadFile(ctx, in.C.Name, ov.PasswordFile); err == nil {
			ov.Password = v
		}
	}
	e.registerSecret(ov.Password)
	return &ov
}

// AppDependencies parses typical application variables (DATABASE_URL, DB_HOST, MONGODB_URI ...)
// and returns host names the application connects to, with the db kind guessed from the scheme.
func AppDependencies(env map[string]string) []Dep {
	var deps []Dep
	seen := map[string]bool{}
	add := func(host, kind string) {
		if host == "" || host == "localhost" || host == "127.0.0.1" || seen[host+kind] {
			return
		}
		seen[host+kind] = true
		deps = append(deps, Dep{Host: host, Kind: kind})
	}
	for k, v := range env {
		uk := strings.ToUpper(k)
		if strings.Contains(v, "://") && (strings.Contains(uk, "URL") || strings.Contains(uk, "URI") || strings.Contains(uk, "DSN")) {
			if u, err := url.Parse(v); err == nil && u.Host != "" {
				switch u.Scheme {
				case "postgres", "postgresql":
					add(u.Hostname(), Postgres)
				case "mongodb", "mongodb+srv":
					add(u.Hostname(), Mongo)
				case "mysql", "mariadb":
					add(u.Hostname(), MySQL)
				case "redis", "rediss", "valkey":
					add(u.Hostname(), Redis)
				}
			}
		}
		switch uk {
		case "DB_HOST", "DATABASE_HOST", "POSTGRES_HOST", "PGHOST", "MYSQL_HOST", "MONGO_HOST", "REDIS_HOST":
			add(v, strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(uk, "_HOST"), "DB")))
		}
	}
	return deps
}

// Dep is an application -> database host dependency.
type Dep struct {
	Host string
	Kind string
}

func fail(in *Instance, state, reason string) error {
	in.State, in.Reason = state, reason
	return fmt.Errorf("%s: %s", state, reason)
}
