package dbs

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	"gokupper/internal/config"
)

type pgAdapter struct{}

func (pgAdapter) DumpEntry() string    { return "dump.pgdump" }
func (pgAdapter) GlobalsEntry() string { return "globals.sql" }

func pgEnv(in *Instance) map[string]string {
	env := map[string]string{}
	if in.Creds.Password != "" {
		env["PGPASSWORD"] = in.Creds.Password
	}
	if in.Creds.Port > 0 {
		env["PGPORT"] = strconv.Itoa(in.Creds.Port)
	}
	if in.Creds.Socket != "" {
		env["PGHOST"] = in.Creds.Socket
	}
	if len(env) == 0 {
		return nil
	}
	return env
}

// resolvePGConn decides how the client tools reach the server. Precedence:
// databases[] override, container environment (PGPORT), the server command line
// (-p/--port/-c port=), then the default port 5432.
func resolvePGConn(in *Instance, ov *config.DBOverride) (port int, socket string) {
	if ov != nil {
		socket = strings.TrimSpace(ov.Socket)
	}
	if socket == "" {
		toks := containerArgs(in.C)
		socket = firstNonEmpty(
			sniffFlagValue(toks, "--unix_socket_directories", "-k"),
			sniffSetting(toks, "unix_socket_directories"),
		)
	}
	if ov != nil && ov.Port > 0 {
		port = validPort(ov.Port)
	}
	if port == 0 {
		port = atoiPort(in.C.Env["PGPORT"])
	}
	if port == 0 {
		toks := containerArgs(in.C)
		port = firstNonZero(validPort(sniffFlagInt(toks, "--port", "-p")), atoiPort(sniffSetting(toks, "port")))
	}
	if port == 0 && socket == "" {
		port = 5432
	}
	return port, socket
}

func firstNonZero(v ...int) int {
	for _, n := range v {
		if n != 0 {
			return n
		}
	}
	return 0
}

func (pgAdapter) psql(ctx context.Context, e *Env, in *Instance, db, sql string) ([]byte, error) {
	return e.D.ExecOut(ctx, in.C.Name, pgEnv(in), "psql", "-X", "-w", "-U", in.Creds.User, "-d", db, "-At", "-F", "|", "-c", sql)
}

func (p pgAdapter) Probe(ctx context.Context, e *Env, in *Instance) error {
	if !in.C.Running {
		in.Cold = true
		return nil
	}
	if miss := missingTools(ctx, e, in, "psql", "pg_dump", "pg_restore", "pg_dumpall"); len(miss) > 0 {
		return fail(in, "unsupported", "native tools missing in container: "+strings.Join(miss, ","))
	}
	ov := applyOverride(ctx, e, in)
	pport, psock := resolvePGConn(in, ov)
	var users, pws, mdbs []string
	var pwOrigin string
	if ov != nil {
		users = append(users, ov.User)
		mdbs = append(mdbs, ov.Database)
		if ov.Password != "" {
			pws = append(pws, ov.Password)
		}
	}
	pw, origin := envOrFile(ctx, e, in.C, "POSTGRES_PASSWORD")
	pwOrigin = origin
	users = append(users, in.C.Env["POSTGRES_USER"], "postgres")
	mdbs = append(mdbs, in.C.Env["POSTGRES_DB"], "postgres", "template1")
	pws = append(pws, pw, "")
	users, mdbs, pws = uniq(nonEmpty(users)), uniq(nonEmpty(mdbs)), uniq(pws)
	for _, u := range users {
		for _, pass := range pws {
			for _, d := range mdbs {
				in.Creds = Creds{User: u, Password: pass, DB: d, Origin: firstNonEmpty(pwOrigin, "default"), Port: pport, Socket: psock}
				if _, err := p.psql(ctx, e, in, d, "SELECT 1"); err == nil {
					goto connected
				}
			}
		}
	}
	return fail(in, "auth_failed", "no working credential (env/secret/override); configure databases[] override")
connected:
	e.registerSecret(in.Creds.Password)
	if b, err := p.psql(ctx, e, in, in.Creds.DB, "SHOW server_version"); err == nil {
		in.Version = strings.TrimSpace(string(b))
		in.Major = strings.SplitN(in.Version, ".", 2)[0]
	}
	b, err := p.psql(ctx, e, in, in.Creds.DB,
		"SELECT d.datname, pg_catalog.pg_get_userbyid(d.datdba) FROM pg_catalog.pg_database d WHERE NOT d.datistemplate AND d.datallowconn ORDER BY 1")
	if err != nil {
		return fail(in, "unreachable", "cannot list databases: "+err.Error())
	}
	for _, l := range lines(b) {
		name, owner, _ := strings.Cut(l, "|")
		in.DBs = append(in.DBs, DBInfo{Name: name, Owner: owner})
	}
	in.State = "ok"
	return nil
}

func nonEmpty(v []string) []string {
	var o []string
	for _, s := range v {
		if s != "" {
			o = append(o, s)
		}
	}
	return o
}

func (pgAdapter) DumpDB(ctx context.Context, e *Env, in *Instance, db string, w io.Writer) error {
	e.registerSecret(in.Creds.Password)
	cmd := e.D.ExecCmd(ctx, in.C.Name, pgEnv(in), false, "pg_dump", "-w", "-U", in.Creds.User, "-d", db, "-Fc", "-Z", "0")
	return runTo(cmd, w, in.Creds.Password)
}

func (pgAdapter) DumpGlobals(ctx context.Context, e *Env, in *Instance, w io.Writer) (bool, error) {
	e.registerSecret(in.Creds.Password)
	cmd := e.D.ExecCmd(ctx, in.C.Name, pgEnv(in), false, "pg_dumpall", "-w", "-U", in.Creds.User, "--globals-only")
	return true, runTo(cmd, w, in.Creds.Password)
}

func (pgAdapter) RestoreGlobals(ctx context.Context, e *Env, in *Instance, r io.Reader) error {
	// Roles that already exist produce errors we intentionally tolerate (no ON_ERROR_STOP).
	// The superuser's own password is filtered out: it is set from POSTGRES_PASSWORD on the
	// target, and replaying the source hash would silently lock the operator out.
	cmd := e.D.ExecCmd(ctx, in.C.Name, pgEnv(in), true, "psql", "-X", "-w", "-U", in.Creds.User, "-d", in.Creds.DB, "-q")
	return runIn(cmd, filterPGGlobals(r, in.Creds.User), in.Creds.Password)
}

// filterPGGlobals drops ALTER ROLE/USER ... PASSWORD statements aimed at superuser from a
// `pg_dumpall --globals-only` stream, leaving every other role, grant and attribute intact.
// superuser is the role the restore connects as; matching is case-insensitive and accepts
// both the bare and the double-quoted spelling.
func filterPGGlobals(r io.Reader, superuser string) io.Reader {
	if superuser == "" || r == nil {
		return r
	}
	return &pgGlobalsFilter{r: bufio.NewReader(r), superuser: superuser}
}

type pgGlobalsFilter struct {
	r         *bufio.Reader
	superuser string
	out       bytes.Buffer
}

func (f *pgGlobalsFilter) Read(p []byte) (int, error) {
	for f.out.Len() == 0 {
		line, err := f.r.ReadString('\n')
		if line != "" {
			f.out.WriteString(filterPGGlobalsLine(line, f.superuser))
		}
		if err != nil {
			if f.out.Len() == 0 {
				return 0, err
			}
			break
		}
	}
	return f.out.Read(p)
}

// filterPGGlobalsLine blanks one line when it sets the superuser's password.
func filterPGGlobalsLine(line, superuser string) string {
	trimmed := strings.TrimSpace(line)
	upper := strings.ToUpper(trimmed)
	var rest string
	switch {
	case strings.HasPrefix(upper, "ALTER ROLE "):
		rest = trimmed[len("ALTER ROLE "):]
	case strings.HasPrefix(upper, "ALTER USER "):
		rest = trimmed[len("ALTER USER "):]
	default:
		return line
	}
	role, ok := leadingPGIdent(rest)
	if !ok || !strings.EqualFold(role, superuser) {
		return line
	}
	if !strings.Contains(strings.ToUpper(rest), "PASSWORD") {
		return line
	}
	// pg_dumpall emits one statement per line; keep the line terminator so the
	// stream stays line-oriented for psql.
	if strings.HasSuffix(line, "\n") {
		return "-- gokupper: skipped superuser password alter for " + role + "\n"
	}
	return "-- gokupper: skipped superuser password alter for " + role
}

// leadingPGIdent reads a leading SQL identifier, bare or "double quoted".
func leadingPGIdent(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	if s[0] != '"' {
		if i := strings.IndexAny(s, " \t"); i >= 0 {
			s = s[:i]
		}
		return s, s != ""
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		if s[i] == '"' {
			if i+1 < len(s) && s[i+1] == '"' {
				b.WriteByte('"')
				i++
				continue
			}
			return b.String(), true
		}
		b.WriteByte(s[i])
	}
	return "", false
}

// pgUserObjects counts what `pg_restore --clean` could drop. Objects owned by an extension are
// ignored: images such as postgis or timescaledb create them on a brand new server.
const pgUserObjects = `SELECT
(SELECT count(*) FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
 WHERE c.relkind IN ('r','p','v','m','S','f') AND n.nspname !~ '^pg_' AND n.nspname<>'information_schema'
 AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_depend d WHERE d.classid='pg_catalog.pg_class'::regclass AND d.objid=c.oid AND d.deptype='e'))
+(SELECT count(*) FROM pg_catalog.pg_proc f JOIN pg_catalog.pg_namespace n ON n.oid=f.pronamespace
 WHERE n.nspname !~ '^pg_' AND n.nspname<>'information_schema'
 AND NOT EXISTS (SELECT 1 FROM pg_catalog.pg_depend d WHERE d.classid='pg_catalog.pg_proc'::regclass AND d.objid=f.oid AND d.deptype='e'))
+(SELECT count(*) FROM pg_catalog.pg_largeobject_metadata)`

func (p pgAdapter) Occupied(ctx context.Context, e *Env, in *Instance, db DBInfo) (string, error) {
	if !in.hasDB(db.Name) {
		return "", nil
	}
	out, err := p.psql(ctx, e, in, db.Name, pgUserObjects)
	if err != nil {
		return "", err
	}
	return describeCount(string(out), "tables, functions or large objects")
}

func (p pgAdapter) RestoreDB(ctx context.Context, e *Env, in *Instance, db DBInfo, r io.Reader) error {
	exists, err := p.psql(ctx, e, in, in.Creds.DB, "SELECT 1 FROM pg_database WHERE datname="+sqlLit(db.Name))
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(exists)) != "1" {
		q := "CREATE DATABASE " + sqlIdent(db.Name)
		if db.Owner != "" {
			// Owner role must exist (restored from globals); otherwise fall back to the connecting user.
			if ok, _ := p.psql(ctx, e, in, in.Creds.DB, "SELECT 1 FROM pg_roles WHERE rolname="+sqlLit(db.Owner)); strings.TrimSpace(string(ok)) == "1" {
				q += " OWNER " + sqlIdent(db.Owner)
			}
		}
		if _, err := p.psql(ctx, e, in, in.Creds.DB, q); err != nil {
			return err
		}
	}
	cmd := e.D.ExecCmd(ctx, in.C.Name, pgEnv(in), true, "pg_restore", "-w", "-U", in.Creds.User, "-d", db.Name, "--clean", "--if-exists")
	return runIn(cmd, r, in.Creds.Password)
}

// CheckPGVersion verifies a dump of major `from` can be restored into a server of major `to`.
func CheckPGVersion(from, to string) error {
	f, e1 := strconv.Atoi(from)
	t, e2 := strconv.Atoi(to)
	if e1 != nil || e2 != nil {
		return nil // unknown: do not block, pg_restore will report
	}
	if t < f {
		return fmt.Errorf("PostgreSQL %d dump cannot be restored into older server %d", f, t)
	}
	return nil
}
