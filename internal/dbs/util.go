package dbs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"

	"gokupper/internal/dockerx"
	"gokupper/internal/sysutil"
)

// AuthFailed reports whether err is a client tool whose credentials the server refused. It looks
// for the messages of the supported engines instead of a bare "auth", which also occurs in
// database and table names.
func AuthFailed(err error) bool {
	var ee *dockerx.ExecError
	if !errors.As(err, &ee) {
		return false
	}
	m := strings.ToLower(ee.Stderr)
	for _, s := range []string{"authentication failed", "authentication required", "no password supplied", "access denied for user", "auth error", "noauth", "wrongpass"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

// runTo runs cmd with stdout streamed to w (no buffering of dumps) and bounded stderr.
func runTo(cmd *exec.Cmd, w io.Writer, secrets ...string) error {
	out := &failingWriter{w: w}
	cmd.Stdout = out
	eb := sysutil.NewLimitedBuffer(4096)
	cmd.Stderr = eb
	if err := cmd.Run(); err != nil {
		if out.err != nil {
			err = out.err
		}
		return &dockerx.ExecError{Tool: cmd.Args[len(cmd.Args)-1], Err: err, Stderr: scrub(eb.String(), secrets)}
	}
	return nil
}

// failingWriter remembers why w failed. The tool then dies of a closed pipe, and exec reports only
// that, although a full disk is the cause.
type failingWriter struct {
	w   io.Writer
	err error
}

func (f *failingWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if err != nil {
		f.err = err
	}
	return n, err
}

func runIn(cmd *exec.Cmd, r io.Reader, secrets ...string) error {
	cmd.Stdin = r
	eb := sysutil.NewLimitedBuffer(4096)
	cmd.Stderr = eb
	cmd.Stdout = eb
	if err := cmd.Run(); err != nil {
		return &dockerx.ExecError{Tool: "restore", Err: err, Stderr: scrub(eb.String(), secrets)}
	}
	return nil
}

func scrub(s string, secrets []string) string {
	for _, sec := range secrets {
		if len(sec) >= 3 {
			s = strings.ReplaceAll(s, sec, "***")
		}
	}
	return strings.TrimSpace(sysutil.Redact(s))
}

func sqlLit(s string) string   { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
func sqlIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func lines(b []byte) []string {
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

func uniq(v []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range v {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// describeCount turns the output of a "how many objects" query into an Occupied answer.
func describeCount(out, what string) (string, error) {
	n, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return "", fmt.Errorf("unexpected answer while counting %s: %q", what, out)
	}
	if n == 0 {
		return "", nil
	}
	return fmt.Sprintf("%d %s", n, what), nil
}

func missingTools(ctx context.Context, e *Env, in *Instance, tools ...string) []string {
	var miss []string
	for _, t := range tools {
		if !e.D.HasExecutable(ctx, in.C.Name, t) {
			miss = append(miss, t)
		}
	}
	return miss
}

// containerArgs returns the container's entrypoint and command tokens, which is
// where an operator's non-default port / socket ends up.
func containerArgs(c *dockerx.Container) []string {
	if c == nil {
		return nil
	}
	return append(append([]string{}, c.Entrypoint...), c.Cmd...)
}

// sniffFlagInt finds the first numeric value given as "flag <n>" or "flag=<n>".
// It returns 0 when the flag is absent or its value is not a number.
func sniffFlagInt(toks []string, flags ...string) int {
	for i, t := range toks {
		for _, f := range flags {
			if t == f && i+1 < len(toks) {
				if p, err := strconv.Atoi(strings.TrimSpace(toks[i+1])); err == nil {
					return p
				}
			}
			if v, ok := strings.CutPrefix(t, f+"="); ok {
				if p, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
					return p
				}
			}
		}
	}
	return 0
}

// sniffFlagValue finds the first value given as "flag <v>" or "flag=<v>".
func sniffFlagValue(toks []string, flags ...string) string {
	for i, t := range toks {
		for _, f := range flags {
			if t == f && i+1 < len(toks) {
				if v := strings.TrimSpace(toks[i+1]); v != "" {
					return v
				}
			}
			if v, ok := strings.CutPrefix(t, f+"="); ok {
				if v = strings.TrimSpace(v); v != "" {
					return v
				}
			}
		}
	}
	return ""
}

// sniffSetting finds "key=value" / "key value" passed through a "name" flag
// (postgres -c port=5433 and -cport=5433 style options).
func sniffSetting(toks []string, name string) string {
	for i, t := range toks {
		if t == "-c" && i+1 < len(toks) {
			if v, ok := strings.CutPrefix(strings.TrimSpace(toks[i+1]), name+"="); ok {
				return strings.TrimSpace(v)
			}
			continue
		}
		if v, ok := strings.CutPrefix(t, "-c"+name+"="); ok {
			return strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(t, "-c="+name+"="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// atoiPort converts a sniffed setting into a valid TCP port (0 when not a port).
func atoiPort(s string) int {
	p, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return 0
	}
	return validPort(p)
}

// validPort keeps only usable TCP ports (0 meaning "not configured").
func validPort(p int) int {
	if p < 1 || p > 65535 {
		return 0
	}
	return p
}
