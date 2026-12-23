package dbs

import (
	"context"
	"encoding/json"
	"io"
	"net/url"
	"strconv"
	"strings"
)

type mongoAdapter struct{}

func (mongoAdapter) DumpEntry() string    { return "dump.archive" }
func (mongoAdapter) GlobalsEntry() string { return "" }

func (mongoAdapter) DumpGlobals(context.Context, *Env, *Instance, io.Writer) (bool, error) {
	return false, nil
}
func (mongoAdapter) RestoreGlobals(context.Context, *Env, *Instance, io.Reader) error { return nil }

// encodeURIUserinfo percent-encodes a userinfo component for a connection URI.
// url.QueryEscape encodes a space as "+", which is a literal plus inside URI
// userinfo (the query-string convention does not apply there), so the password
// would be sent wrong. Spaces must be "%20" instead.
func encodeURIUserinfo(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

func mongoURI(in *Instance, port string) string {
	host := "localhost:" + port
	if in.Creds.User == "" {
		return "mongodb://" + host + "/?directConnection=true"
	}
	auth := firstNonEmpty(in.Creds.AuthDB, "admin")
	return "mongodb://" + encodeURIUserinfo(in.Creds.User) + ":" + encodeURIUserinfo(in.Creds.Password) + "@" + host +
		"/?authSource=" + encodeURIUserinfo(auth) + "&directConnection=true"
}

func mongoPort(in *Instance) string {
	if p := validPort(in.Creds.Port); p > 0 {
		return strconv.Itoa(p)
	}
	if p := validPort(sniffFlagInt(containerArgs(in.C), "--port")); p > 0 {
		return strconv.Itoa(p)
	}
	return "27017"
}

// The URI travels in the exec environment, never in process arguments.
func mongoEnv(in *Instance) map[string]string {
	return map[string]string{"GOKUPPER_MONGO_URI": mongoURI(in, mongoPort(in))}
}

func (mongoAdapter) shell(in *Instance) string {
	if in.Extra["shell"] != "" {
		return in.Extra["shell"]
	}
	return "mongosh"
}

func (m mongoAdapter) eval(ctx context.Context, e *Env, in *Instance, js string) (string, error) {
	env := mongoEnv(in)
	env["GOKUPPER_JS"] = js
	b, err := e.D.ExecOut(ctx, in.C.Name, env, "sh", "-c", `exec `+m.shell(in)+` "$GOKUPPER_MONGO_URI" --quiet --eval "$GOKUPPER_JS"`)
	return strings.TrimSpace(string(b)), err
}

func (m mongoAdapter) Probe(ctx context.Context, e *Env, in *Instance) error {
	if !in.C.Running {
		in.Cold = true
		return nil
	}
	in.Extra = map[string]string{}
	switch {
	case e.D.HasExecutable(ctx, in.C.Name, "mongosh"):
		in.Extra["shell"] = "mongosh"
	case e.D.HasExecutable(ctx, in.C.Name, "mongo"):
		in.Extra["shell"] = "mongo"
	default:
		return fail(in, "unsupported", "no mongosh/mongo shell in container")
	}
	if miss := missingTools(ctx, e, in, "mongodump", "mongorestore"); len(miss) > 0 {
		return fail(in, "unsupported", "native tools missing in container: "+strings.Join(miss, ","))
	}
	ov := applyOverride(ctx, e, in)
	mport := 0
	if ov != nil {
		mport = validPort(ov.Port)
	}
	type cand struct{ u, p, a, o string }
	var cands []cand
	if ov != nil && ov.User != "" {
		cands = append(cands, cand{ov.User, ov.Password, ov.AuthDatabase, "override"})
	}
	u, o1 := envOrFile(ctx, e, in.C, "MONGO_INITDB_ROOT_USERNAME")
	p, o2 := envOrFile(ctx, e, in.C, "MONGO_INITDB_ROOT_PASSWORD")
	if u != "" {
		cands = append(cands, cand{u, p, "admin", firstNonEmpty(o2, o1)})
	}
	cands = append(cands, cand{"", "", "", "no-auth"})
	for _, c := range cands {
		in.Creds = Creds{User: c.u, Password: c.p, AuthDB: c.a, Origin: c.o, Port: mport}
		// listDatabases needs auth when enabled, so success proves the credential works.
		out, err := m.eval(ctx, e, in, `db.adminCommand({listDatabases:1,nameOnly:true}).databases.map(d=>d.name).join("\n")`)
		if err != nil {
			continue
		}
		for _, n := range lines([]byte(out)) {
			if n == "local" || n == "config" {
				continue
			}
			note := ""
			if n == "admin" {
				note = "users-and-roles"
			}
			in.DBs = append(in.DBs, DBInfo{Name: n, Note: note})
		}
		hello, _ := m.eval(ctx, e, in, `var h=db.hello(); print((h.msg||"")+"|"+(h.setName||"")+"|"+db.version())`)
		parts := strings.Split(lastLine(hello), "|")
		if len(parts) == 3 {
			in.Version = parts[2]
			in.Major = strings.SplitN(parts[2], ".", 2)[0]
			if parts[0] == "isdbgrid" {
				return fail(in, "unsupported", "sharded cluster (mongos) is not supported by Gokupper")
			}
			if parts[1] != "" {
				in.Note("replica set " + "member: per-database dumps are not a single point-in-time snapshot")
			}
		}
		in.Note("per-database dumps are not point-in-time consistent across databases")
		e.registerSecret(in.Creds.Password)
		in.State = "ok"
		return nil
	}
	return fail(in, "auth_failed", "no working credential (env/secret/override); configure databases[] override")
}

func lastLine(s string) string {
	l := lines([]byte(s))
	if len(l) == 0 {
		return ""
	}
	return l[len(l)-1]
}

func (mongoAdapter) DumpDB(ctx context.Context, e *Env, in *Instance, db string, w io.Writer) error {
	e.registerSecret(in.Creds.Password)
	script := `exec mongodump --uri="$GOKUPPER_MONGO_URI" --db="$GOKUPPER_DB" --archive --quiet`
	env := mongoEnv(in)
	env["GOKUPPER_DB"] = db
	if db == "admin" {
		script += " --dumpDbUsersAndRoles"
	}
	cmd := e.D.ExecCmd(ctx, in.C.Name, env, false, "sh", "-c", script)
	return runTo(cmd, w, in.Creds.Password, encodeURIUserinfo(in.Creds.Password))
}

func (m mongoAdapter) Occupied(ctx context.Context, e *Env, in *Instance, db DBInfo) (string, error) {
	if !in.hasDB(db.Name) {
		return "", nil
	}
	name, _ := json.Marshal(db.Name) // a JSON string is a valid JavaScript literal
	js := `var d=db.getSiblingDB(` + string(name) + `); print(d.getCollectionNames().length)`
	what := "collections"
	if db.Name == "admin" {
		// A new server already has system.version and, with authentication, the root user this
		// restore connects as. Any other account would be overwritten by the dumped one.
		self, _ := json.Marshal(firstNonEmpty(in.Creds.AuthDB, "admin") + "." + in.Creds.User)
		js = `var d=db.getSiblingDB("admin"); print(d.getCollectionNames().filter(function(c){return c.indexOf("system.")!==0}).length` +
			`+d.getCollection("system.users").find({_id:{$ne:` + string(self) + `}}).toArray().length` +
			`+d.getCollection("system.roles").find({}).toArray().length)`
		what = "collections, users or roles"
	}
	out, err := m.eval(ctx, e, in, js)
	if err != nil {
		return "", err
	}
	return describeCount(lastLine(out), what)
}

func (mongoAdapter) RestoreDB(ctx context.Context, e *Env, in *Instance, db DBInfo, r io.Reader) error {
	script := `exec mongorestore --uri="$GOKUPPER_MONGO_URI" --archive --quiet`
	// Restoring the admin database merges its users and roles by itself. mongorestore rejects
	// --restoreDbUsersAndRoles there, and --drop would delete accounts missing from the dump.
	if db.Name != "admin" {
		script += " --drop"
	}
	cmd := e.D.ExecCmd(ctx, in.C.Name, mongoEnv(in), true, "sh", "-c", script)
	return runIn(cmd, r, in.Creds.Password, encodeURIUserinfo(in.Creds.Password))
}
