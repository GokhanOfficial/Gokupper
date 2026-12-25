package dbs

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"gokupper/internal/config"
	"gokupper/internal/sysutil"
)

type redisAdapter struct{}

func (redisAdapter) DumpEntry() string    { return "dump.rdb" }
func (redisAdapter) GlobalsEntry() string { return "" }

func (redisAdapter) DumpGlobals(context.Context, *Env, *Instance, io.Writer) (bool, error) {
	return false, nil
}
func (redisAdapter) RestoreGlobals(context.Context, *Env, *Instance, io.Reader) error { return nil }

func redisEnv(in *Instance) map[string]string {
	if in.Creds.Password == "" {
		return nil
	}
	return map[string]string{"REDISCLI_AUTH": in.Creds.Password}
}

func (redisAdapter) cli(in *Instance) string { return in.Extra["cli"] }

// cliArgs returns the connection flags for redis-cli/valkey-cli.
func cliArgs(in *Instance) []string {
	var args []string
	if p := validPort(in.Creds.Port); p > 0 {
		args = append(args, "-p", strconv.Itoa(p))
	}
	if in.Creds.Socket != "" {
		args = append(args, "-s", in.Creds.Socket)
	}
	return args
}

func (r redisAdapter) run(ctx context.Context, e *Env, in *Instance, args ...string) (string, error) {
	argv := append([]string{r.cli(in), "--no-auth-warning"}, cliArgs(in)...)
	argv = append(argv, args...)
	b, err := e.D.ExecOut(ctx, in.C.Name, redisEnv(in), argv...)
	return strings.TrimSpace(string(b)), err
}

// resolveRedisConn decides how the client reaches the server. Precedence:
// databases[] override, container environment (REDIS_PORT), the server command
// line, then the default port 6379.
func resolveRedisConn(in *Instance, ov *config.DBOverride) (port int, socket string) {
	if ov != nil {
		socket = strings.TrimSpace(ov.Socket)
	}
	toks := containerArgs(in.C)
	if socket == "" {
		socket = sniffFlagValue(toks, "--unixsocket")
	}
	if ov != nil && ov.Port > 0 {
		port = validPort(ov.Port)
	}
	if port == 0 {
		port = atoiPort(in.C.Env["REDIS_PORT"])
	}
	if port == 0 {
		port = validPort(sniffFlagInt(toks, "--port"))
	}
	if port == 0 && socket == "" {
		port = 6379
	}
	return port, socket
}

func (r redisAdapter) Probe(ctx context.Context, e *Env, in *Instance) error {
	if !in.C.Running {
		in.Cold = true
		return nil
	}
	in.Extra = map[string]string{}
	for _, n := range []string{"redis-cli", "valkey-cli"} {
		if e.D.HasExecutable(ctx, in.C.Name, n) {
			in.Extra["cli"] = n
			break
		}
	}
	if in.Extra["cli"] == "" {
		return fail(in, "unsupported", "no redis-cli/valkey-cli in container")
	}
	ov := applyOverride(ctx, e, in)
	if ov != nil && ov.Skip {
		return fail(in, "skipped", "excluded by configuration (cache-only)")
	}
	rport, rsock := resolveRedisConn(in, ov)
	var pws []string
	if ov != nil && ov.Password != "" {
		pws = append(pws, ov.Password)
	}
	for _, n := range []string{"REDIS_PASSWORD", "VALKEY_PASSWORD", "REDISCLI_AUTH"} {
		if v, _ := envOrFile(ctx, e, in.C, n); v != "" {
			pws = append(pws, v)
		}
	}
	toks := append(append([]string{}, in.C.Entrypoint...), in.C.Cmd...)
	for i, t := range toks {
		if t == "--requirepass" && i+1 < len(toks) {
			pws = append(pws, toks[i+1])
		}
	}
	pws = append(pws, "")
	ok := false
	for _, p := range uniq(pws) {
		in.Creds = Creds{Password: p, Origin: "env", Port: rport, Socket: rsock}
		if out, err := r.run(ctx, e, in, "PING"); err == nil && out == "PONG" {
			e.registerSecret(p)
			ok = true
			break
		}
	}
	if !ok {
		return fail(in, "auth_failed", "no working credential; configure databases[] override")
	}
	info, _ := r.run(ctx, e, in, "INFO", "server")
	in.Version = infoField(info, "valkey_version", "redis_version")
	in.Major = strings.SplitN(in.Version, ".", 2)[0]
	if infoField(info, "redis_mode") == "cluster" {
		return fail(in, "unsupported", "redis cluster mode is not supported")
	}
	save, saveErr := configGet(r, ctx, e, in, "save")
	aof, aofErr := configGet(r, ctx, e, in, "appendonly")
	in.Extra["aof"] = aof
	in.Extra["save"] = save
	e.registerSecret(in.Creds.Password)
	cacheOnly := false
	switch {
	case saveErr != nil || aofErr != nil:
		// reinterpreted as persistent: a renamed/blocked CONFIG command (rename-command
		// CONFIG "", or an ACL without @admin) says nothing about persistence, so treat the
		// instance as persistent instead of silently skipping a real dataset.
		msg := "CONFIG command unavailable; assuming persistent"
		if saveErr == nil || aofErr == nil {
			key := "save"
			if saveErr == nil {
				key = "appendonly"
			}
			msg = "CONFIG GET " + key + " failed; assuming persistent"
		}
		in.Note(msg)
		if e.Log != nil {
			e.Log.Printf("%s: %s", in.C.Name, msg)
		}
	case save == "" && aof != "yes":
		cacheOnly = true
	}
	if cacheOnly {
		// No persistence at all: the dataset is a cache and is skipped unless the operator
		// explicitly asks for it. A forced cache-only Redis is backed up via BGSAVE/RDB.
		if ov == nil || !ov.Force {
			return fail(in, "cache_only", "cache-only Redis (no RDB/AOF persistence); set databases[].force=true to back up anyway")
		}
		in.Note("cache-only Redis forced by databases[].force")
	}
	if aof == "yes" {
		in.Note("AOF enabled: backup uses a fresh RDB snapshot via replication sync; stale AOF files are removed on restore")
	}
	in.DBs = []DBInfo{{Name: "dataset"}}
	in.State = "ok"
	return nil
}

// configGet reads one CONFIG GET value. The error is returned rather than swallowed:
// the caller must tell "persistence disabled" apart from "CONFIG not available".
func configGet(r redisAdapter, ctx context.Context, e *Env, in *Instance, key string) (string, error) {
	out, err := r.run(ctx, e, in, "CONFIG", "GET", key)
	if err != nil {
		return "", err
	}
	l := lines([]byte(out))
	if len(l) == 0 {
		return "", fmt.Errorf("CONFIG GET %s: empty reply", key)
	}
	// An empty value is a legitimate answer ("save" is empty when RDB snapshots are off).
	if len(l) < 2 {
		return "", nil
	}
	return strings.TrimSpace(l[1]), nil
}

func infoField(info string, keys ...string) string {
	for _, k := range keys {
		for _, l := range lines([]byte(info)) {
			if v, ok := strings.CutPrefix(l, k+":"); ok {
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}

type rdbCheck struct {
	w     io.Writer
	n     int64
	magic []byte
}

func (c *rdbCheck) Write(p []byte) (int, error) {
	if len(c.magic) < 5 {
		need := 5 - len(c.magic)
		if need > len(p) {
			need = len(p)
		}
		c.magic = append(c.magic, p[:need]...)
	}
	c.n += int64(len(p))
	return c.w.Write(p)
}

func (r redisAdapter) DumpDB(ctx context.Context, e *Env, in *Instance, _ string, w io.Writer) error {
	e.registerSecret(in.Creds.Password)
	// Wait for any running background save to finish before taking a new snapshot.
	for i := 0; i < 60; i++ {
		info, err := r.run(ctx, e, in, "INFO", "persistence")
		if err != nil {
			return err
		}
		if infoField(info, "rdb_bgsave_in_progress") != "1" && infoField(info, "aof_rewrite_in_progress") != "1" {
			break
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	tmp := "/tmp/gokupper-" + sysutil.RandHex(6) + ".rdb"
	if _, err := r.run(ctx, e, in, "--rdb", tmp); err != nil {
		return fmt.Errorf("redis --rdb failed: %w", err)
	}
	defer e.D.ExecOut(context.WithoutCancel(ctx), in.C.Name, nil, "rm", "-f", tmp)
	chk := &rdbCheck{w: w}
	if err := runTo(e.D.ExecCmd(ctx, in.C.Name, nil, false, "cat", tmp), chk); err != nil {
		return err
	}
	if chk.n < 10 || string(chk.magic) != "REDIS" {
		return errors.New("redis snapshot is not a valid RDB file")
	}
	return nil
}

// RestoreDB places dump.rdb into /data of a (not yet started) container; redis loads it on first start.
func (r redisAdapter) RestoreDB(ctx context.Context, e *Env, in *Instance, _ DBInfo, rd io.Reader) error {
	if in.C.Running {
		return errors.New("refusing to replace the dataset of a running redis; stop it first")
	}
	// A stale append-only file wins over dump.rdb at startup (appendonly yes), which would
	// hide the restored snapshot and, with an empty AOF, wipe the dataset.
	r.removeStaleAOF(ctx, e, in)
	// `docker cp -` reads a tar stream, whose header needs the size up front. The snapshot can be
	// larger than the free memory, so it is never loaded as a whole.
	size, err := readerSize(rd)
	if err != nil {
		return err
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(writeRDBTar(pw, rd, size)) }()
	defer pr.Close() // unblocks the writer when docker stops reading early
	return runIn(exec.CommandContext(ctx, e.D.Bin, "cp", "-", in.C.Name+":/data"), pr)
}

func writeRDBTar(w io.Writer, rd io.Reader, size int64) error {
	tw := tar.NewWriter(w)
	if err := tw.WriteHeader(&tar.Header{Name: "dump.rdb", Mode: 0o644, Size: size, Uid: 999, Gid: 999, ModTime: time.Now(), Typeflag: tar.TypeReg}); err != nil {
		return err
	}
	if _, err := io.Copy(tw, rd); err != nil {
		return err
	}
	return tw.Close() // fails when rd was shorter than size
}

// readerSize returns how many bytes rd holds without consuming it.
func readerSize(rd io.Reader) (int64, error) {
	switch r := rd.(type) {
	case interface{ Stat() (os.FileInfo, error) }:
		st, err := r.Stat()
		if err != nil {
			return 0, err
		}
		return st.Size(), nil
	case interface{ Len() int }:
		return int64(r.Len()), nil
	}
	return 0, errors.New("the size of the redis snapshot is unknown")
}

// redisDataScript lists the files a restore replaces or deletes.
const redisDataScript = `for f in /data/dump.rdb /data/appendonlydir /data/appendonly.aof; do if [ -e "$f" ]; then echo "$f"; fi; done`

// Occupied looks for an existing dataset in the stopped container's /data. A running server is
// left to RestoreDB, which always refuses it.
func (r redisAdapter) Occupied(ctx context.Context, e *Env, in *Instance, _ DBInfo) (string, error) {
	if in.C.Running {
		return "", nil
	}
	out, err := r.runWithVolumes(ctx, e, in, redisDataScript)
	if err != nil {
		return "", err
	}
	return strings.Join(lines(out), ", "), nil
}

// RedisKeyspace describes the data of a running server, or returns "" when it has none.
func RedisKeyspace(ctx context.Context, e *Env, in *Instance) (string, error) {
	r := redisAdapter{}
	if err := r.Probe(ctx, e, in); err != nil && in.State != "cache_only" {
		return "", err
	}
	out, err := r.run(ctx, e, in, "INFO", "keyspace")
	if err != nil {
		return "", err
	}
	keys := slices.DeleteFunc(lines([]byte(out)), func(l string) bool { return !strings.Contains(l, ":keys=") })
	return strings.Join(keys, ", "), nil
}

// runWithVolumes runs a script in a throwaway container that mounts the volumes of the stopped
// one, because a stopped container cannot be exec'd.
func (redisAdapter) runWithVolumes(ctx context.Context, e *Env, in *Instance, script string) ([]byte, error) {
	if in.C.Image == "" {
		return nil, errors.New("container image unknown")
	}
	return e.D.Run(ctx, "run", "--rm", "--network", "none", "--user", "0",
		"--volumes-from", in.C.Name, "--entrypoint", "sh", in.C.Image, "-c", script)
}

// aofCleanupScript drops the append-only files that would otherwise be replayed instead of
// the restored dump.rdb.
const aofCleanupScript = "rm -rf /data/appendonlydir /data/appendonly.aof*"

// removeStaleAOF deletes leftover AOF files inside the container's /data. Missing files are fine (rm -f) and a failure here is recorded, never fatal:
// the RDB copy is still the best available dataset.
func (r redisAdapter) removeStaleAOF(ctx context.Context, e *Env, in *Instance) {
	if _, err := r.runWithVolumes(ctx, e, in, aofCleanupScript); err != nil {
		in.Note("could not remove stale AOF files (" + err.Error() + "); an active AOF may override the restored RDB")
		return
	}
	in.Note("removed stale AOF files before restoring dump.rdb")
}
