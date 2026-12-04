package dbs

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
)

type pgAdapter struct{}

func (pgAdapter) DumpEntry() string    { return "dump.pgdump" }
func (pgAdapter) GlobalsEntry() string { return "globals.sql" }

func pgEnv(in *Instance) map[string]string {
	if in.Creds.Password == "" {
		return nil
	}
	return map[string]string{"PGPASSWORD": in.Creds.Password}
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
				in.Creds = Creds{User: u, Password: pass, DB: d, Origin: firstNonEmpty(pwOrigin, "default")}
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
	cmd := e.D.ExecCmd(ctx, in.C.Name, pgEnv(in), true, "psql", "-X", "-w", "-U", in.Creds.User, "-d", in.Creds.DB, "-q")
	return runIn(cmd, r, in.Creds.Password)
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
