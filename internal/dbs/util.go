package dbs

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"gokupper/internal/sysutil"
)

// runTo runs cmd with stdout streamed to w (no buffering of dumps) and bounded stderr.
func runTo(cmd *exec.Cmd, w io.Writer, secrets ...string) error {
	cmd.Stdout = w
	eb := sysutil.NewLimitedBuffer(4096)
	cmd.Stderr = eb
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %v: %s", cmd.Args[len(cmd.Args)-1], err, scrub(eb.String(), secrets))
	}
	return nil
}

func runIn(cmd *exec.Cmd, r io.Reader, secrets ...string) error {
	cmd.Stdin = r
	eb := sysutil.NewLimitedBuffer(4096)
	cmd.Stderr = eb
	cmd.Stdout = eb
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("restore: %v: %s", err, scrub(eb.String(), secrets))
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

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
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

func missingTools(ctx context.Context, e *Env, in *Instance, tools ...string) []string {
	var miss []string
	for _, t := range tools {
		if !e.D.HasExecutable(ctx, in.C.Name, t) {
			miss = append(miss, t)
		}
	}
	return miss
}
