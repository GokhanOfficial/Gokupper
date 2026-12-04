package dbs

import (
	"context"
	"fmt"
	"io"
	"strings"
)

type mysqlAdapter struct{}

func (mysqlAdapter) DumpEntry() string    { return "dump.sql" }
func (mysqlAdapter) GlobalsEntry() string { return "users.sql" }

func myEnv(in *Instance) map[string]string {
	if in.Creds.Password == "" {
		return nil
	}
	return map[string]string{"MYSQL_PWD": in.Creds.Password}
}

func (mysqlAdapter) client(ctx context.Context, e *Env, in *Instance) string {
	for _, n := range []string{"mariadb", "mysql"} {
		if e.D.HasExecutable(ctx, in.C.Name, n) {
			return n
		}
	}
	return ""
}

func (mysqlAdapter) dumper(ctx context.Context, e *Env, in *Instance) string {
	for _, n := range []string{"mariadb-dump", "mysqldump"} {
		if e.D.HasExecutable(ctx, in.C.Name, n) {
			return n
		}
	}
	return ""
}

func (m mysqlAdapter) q(ctx context.Context, e *Env, in *Instance, sql string) ([]byte, error) {
	return e.D.ExecOut(ctx, in.C.Name, myEnv(in), in.Extra["client"], "-u", in.Creds.User, "-N", "-B", "-e", sql)
}

func mysqlLit(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return "'" + strings.ReplaceAll(s, "'", `\'`) + "'"
}

func mysqlIdent(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }

func (m mysqlAdapter) Probe(ctx context.Context, e *Env, in *Instance) error {
	if !in.C.Running {
		in.Cold = true
		return nil
	}
	in.Extra = map[string]string{"client": m.client(ctx, e, in), "dumper": m.dumper(ctx, e, in)}
	if in.Extra["client"] == "" || in.Extra["dumper"] == "" {
		return fail(in, "unsupported", "native mysql/mariadb client or dump tool missing in container")
	}
	ov := applyOverride(ctx, e, in)
	pfx := "MYSQL"
	if in.Kind == MariaDB {
		pfx = "MARIADB"
	}
	type cand struct{ u, p, o string }
	var cands []cand
	if ov != nil && ov.User != "" {
		cands = append(cands, cand{ov.User, ov.Password, "override"})
	}
	for _, p := range []string{pfx, "MYSQL", "MARIADB"} {
		rp, o := envOrFile(ctx, e, in.C, p+"_ROOT_PASSWORD")
		if rp != "" {
			cands = append(cands, cand{"root", rp, o})
		}
		up, o2 := envOrFile(ctx, e, in.C, p+"_PASSWORD")
		if u := in.C.Env[p+"_USER"]; u != "" && up != "" {
			cands = append(cands, cand{u, up, o2})
		}
	}
	cands = append(cands, cand{"root", "", "empty-root"})
	for _, c := range cands {
		in.Creds = Creds{User: c.u, Password: c.p, Origin: c.o}
		if _, err := m.q(ctx, e, in, "SELECT 1"); err != nil {
			continue
		}
		if b, err := m.q(ctx, e, in, "SELECT VERSION()"); err == nil {
			in.Version = strings.TrimSpace(string(b))
			in.Major = strings.Join(strings.SplitN(in.Version, ".", 3)[:min(2, len(strings.SplitN(in.Version, ".", 3)))], ".")
		}
		b, err := m.q(ctx, e, in, "SHOW DATABASES")
		if err != nil {
			return fail(in, "unreachable", err.Error())
		}
		for _, d := range lines(b) {
			switch d {
			case "information_schema", "performance_schema", "sys", "mysql":
				continue
			}
			in.DBs = append(in.DBs, DBInfo{Name: d})
		}
		if b, err := m.q(ctx, e, in, "SELECT DISTINCT engine FROM information_schema.tables WHERE table_type='BASE TABLE' AND table_schema NOT IN ('information_schema','performance_schema','sys','mysql') AND engine IS NOT NULL AND engine<>'InnoDB'"); err == nil && len(lines(b)) > 0 {
			in.Note("non-transactional storage engines present (" + strings.Join(lines(b), ",") + "): dump is not guaranteed consistent")
		}
		e.registerSecret(in.Creds.Password)
		in.State = "ok"
		return nil
	}
	return fail(in, "auth_failed", "no working credential (env/secret/override); configure databases[] override")
}

func (m mysqlAdapter) DumpDB(ctx context.Context, e *Env, in *Instance, db string, w io.Writer) error {
	e.registerSecret(in.Creds.Password)
	cmd := e.D.ExecCmd(ctx, in.C.Name, myEnv(in), false, in.Extra["dumper"], "-u", in.Creds.User,
		"--single-transaction", "--routines", "--triggers", "--events", "--hex-blob", "--default-character-set=utf8mb4", "--databases", db)
	return runTo(cmd, w, in.Creds.Password)
}

// DumpGlobals writes CREATE USER / GRANT statements (users, roles, grants).
//
// root accounts are excluded on purpose. A dump is restored into a freshly started
// server, and root's credentials there come from MYSQL_ROOT_PASSWORD / MARIADB_*_PASSWORD
// (or the image's generated socket auth). Replaying the dumped `ALTER USER 'root'@...`
// and grant rows would overwrite those restore-time credentials - including replacing the
// password or the auth plugin - and lock the restored container out before the operator
// can use it. Non-root accounts are replayed verbatim, so application users and their
// grants still survive a restore.
func (m mysqlAdapter) DumpGlobals(ctx context.Context, e *Env, in *Instance, w io.Writer) (bool, error) {
	e.registerSecret(in.Creds.Password)
	b, err := m.q(ctx, e, in, "SELECT user, host FROM mysql.user WHERE user NOT IN ('mysql.sys','mysql.session','mysql.infoschema','mariadb.sys','root') AND user<>''")
	if err != nil {
		return true, err
	}
	fmt.Fprintf(w, "-- gokupper users/grants dump\n")
	fmt.Fprintf(w, "-- NOTE: root accounts intentionally excluded from automated grant restore\n")
	for _, l := range lines(b) {
		f := strings.Split(l, "\t")
		if len(f) != 2 {
			continue
		}
		acct := mysqlLit(f[0]) + "@" + mysqlLit(f[1])
		cu, err := m.q(ctx, e, in, "SHOW CREATE USER "+acct)
		if err != nil {
			return true, err
		}
		stmt := strings.TrimSpace(string(cu))
		stmt = strings.Replace(stmt, "CREATE USER ", "CREATE USER IF NOT EXISTS ", 1)
		fmt.Fprintf(w, "%s;\n", stmt)
		gr, err := m.q(ctx, e, in, "SHOW GRANTS FOR "+acct)
		if err != nil {
			return true, err
		}
		for _, g := range lines(gr) {
			fmt.Fprintf(w, "%s;\n", g)
		}
	}
	return true, nil
}

func (m mysqlAdapter) RestoreGlobals(ctx context.Context, e *Env, in *Instance, r io.Reader) error {
	cmd := e.D.ExecCmd(ctx, in.C.Name, myEnv(in), true, in.Extra["client"], "-u", in.Creds.User)
	return runIn(cmd, r, in.Creds.Password)
}

func (m mysqlAdapter) RestoreDB(ctx context.Context, e *Env, in *Instance, db DBInfo, r io.Reader) error {
	cmd := e.D.ExecCmd(ctx, in.C.Name, myEnv(in), true, in.Extra["client"], "-u", in.Creds.User)
	return runIn(cmd, r, in.Creds.Password)
}
