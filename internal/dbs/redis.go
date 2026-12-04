package dbs

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"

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

func (r redisAdapter) run(ctx context.Context, e *Env, in *Instance, args ...string) (string, error) {
	b, err := e.D.ExecOut(ctx, in.C.Name, redisEnv(in), append([]string{r.cli(in), "--no-auth-warning"}, args...)...)
	return strings.TrimSpace(string(b)), err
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
		in.Creds = Creds{Password: p, Origin: "env"}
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
	save := configGet(r, ctx, e, in, "save")
	aof := configGet(r, ctx, e, in, "appendonly")
	in.Extra["aof"] = aof
	in.Extra["save"] = save
	e.registerSecret(in.Creds.Password)
	if save == "" && aof != "yes" {
		// No persistence at all: the dataset is a cache and is skipped unless the operator
		// explicitly asks for it. A forced cache-only Redis is backed up via BGSAVE/RDB.
		if ov == nil || !ov.Force {
			return fail(in, "cache_only", "cache-only Redis (no RDB/AOF persistence); set databases[].force=true to back up anyway")
		}
		in.Note("cache-only Redis forced by databases[].force")
	}
	if aof == "yes" {
		in.Note("AOF enabled: backup uses a fresh RDB snapshot via replication sync; restore needs a manual AOF re-enable (see RESTORE.md)")
	}
	in.DBs = []DBInfo{{Name: "dataset"}}
	in.State = "ok"
	return nil
}

func configGet(r redisAdapter, ctx context.Context, e *Env, in *Instance, key string) string {
	out, err := r.run(ctx, e, in, "CONFIG", "GET", key)
	if err != nil {
		return ""
	}
	l := lines([]byte(out))
	if len(l) >= 2 {
		return strings.TrimSpace(l[1])
	}
	return ""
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
	data, err := io.ReadAll(rd)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "dump.rdb", Mode: 0o644, Size: int64(len(data)), Uid: 999, Gid: 999, ModTime: time.Now(), Typeflag: tar.TypeReg})
	_, _ = tw.Write(data)
	_ = tw.Close()
	cmd := exec.CommandContext(ctx, e.D.Bin, "cp", "-", in.C.Name+":/data")
	return runIn(cmd, &buf)
}
