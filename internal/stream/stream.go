// Package stream implements the Tar -> gzip -> sha256 -> rclone rcat pipeline.
package stream

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"gokupper/internal/rclone"
	"gokupper/internal/sysutil"
)

// Result of one streamed archive.
type Result struct {
	Size     int64 // compressed bytes uploaded
	RawSize  int64 // uncompressed tar bytes
	SHA256   string
	Duration time.Duration
	Warnings []string
}

// Producer writes an (uncompressed) tar stream to w. It may return warnings (non-fatal).
type Producer func(ctx context.Context, w io.Writer) (warnings []string, err error)

type countWriter struct {
	w io.Writer
	n atomic.Int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n.Add(int64(n))
	return n, err
}

// uploadBuffer collects compressed data before it is hashed and written to rclone. compress/flate
// emits about 240 bytes at a time, and each write would otherwise be a system call of its own.
const uploadBuffer = 64 << 10

// Upload runs producer -> gzip(level) -> sha256 -> rclone rcat rel. Every stage's failure fails the upload.
func Upload(ctx context.Context, rc *rclone.Client, rel string, level int, p Producer) (Result, error) {
	start := time.Now()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd, stdin, errb, err := rc.RcatCmd(ctx, rel)
	if err != nil {
		return Result{}, err
	}
	if err := cmd.Start(); err != nil {
		return Result{}, rclone.NewCmdError("rcat", err, "")
	}
	h := sha256.New()
	comp := &countWriter{w: io.MultiWriter(h, stdin)}
	buf := bufio.NewWriterSize(comp, uploadBuffer)
	gz, err := gzip.NewWriterLevel(buf, level)
	if err != nil {
		cancel()
		_ = cmd.Wait()
		return Result{}, err
	}
	raw := &countWriter{w: gz}
	warns, perr := p(ctx, raw)
	var gerr error
	if perr == nil {
		gerr = errors.Join(gz.Close(), buf.Flush())
	}
	_ = stdin.Close()
	if perr != nil || gerr != nil {
		cancel() // abort the upload; caller removes the partial remote object
	}
	werr := cmd.Wait()
	switch {
	case perr != nil && werr != nil && isBrokenPipe(perr):
		// The producer only died because rclone closed the pipe: the rclone failure is the root cause
		// (e.g. HTTP 429), and it must be what callers classify and back off on.
		return Result{Warnings: warns}, fmt.Errorf("%w (producer: %v)", rclone.NewCmdError("rcat", werr, errb.String()), perr)
	case perr != nil:
		return Result{Warnings: warns}, perr
	case gerr != nil && werr != nil && isBrokenPipe(gerr):
		// With small archives, the first write to rclone happens when the buffer is flushed.
		return Result{Warnings: warns}, fmt.Errorf("%w (gzip: %v)", rclone.NewCmdError("rcat", werr, errb.String()), gerr)
	case gerr != nil:
		return Result{Warnings: warns}, gerr
	case werr != nil:
		return Result{Warnings: warns}, rclone.NewCmdError("rcat", werr, errb.String())
	}
	return Result{
		Size: comp.n.Load(), RawSize: raw.n.Load(), SHA256: hex.EncodeToString(h.Sum(nil)),
		Duration: time.Since(start), Warnings: warns,
	}, nil
}

func isBrokenPipe(err error) bool {
	return errors.Is(err, syscall.EPIPE) || errors.Is(err, io.ErrClosedPipe) || strings.Contains(err.Error(), "broken pipe")
}

// ---- GNU tar producer ----

// TarOpts configures a GNU tar run.
type TarOpts struct {
	Bin      string
	Root     string   // -C directory
	Names    []string // paths relative to Root (ignored if Files set)
	Files    []string // explicit relative file list, archived with --no-recursion
	Anchored []string // exclude patterns relative to Root (anchored)
	Floating []string // exclude name patterns (match at any depth)
	CrossMnt bool     // allow crossing mount points (default: stay on one fs)
}

func escapeTarPattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)
	return r.Replace(s)
}

// TarArgs builds the argument list (exposed for dry-run output and tests).
func TarArgs(o TarOpts) []string {
	a := []string{"--create", "--file=-", "--format=posix", "--numeric-owner", "--acls", "--xattrs", "--xattrs-exclude=security.*",
		"--warning=no-file-ignored", "--warning=no-xdev"}
	if !o.CrossMnt {
		a = append(a, "--one-file-system")
	}
	a = append(a, "--anchored")
	for _, e := range o.Anchored {
		a = append(a, "--exclude="+escapeTarPattern(e))
	}
	a = append(a, "--no-anchored")
	for _, e := range o.Floating {
		a = append(a, "--exclude="+escapeTarPattern(e))
	}
	a = append(a, "-C", o.Root)
	if len(o.Files) > 0 {
		a = append(a, "--no-recursion", "--null", "-T", "-")
	} else {
		a = append(a, "--")
		a = append(a, o.Names...)
	}
	return a
}

// TarProducer runs GNU tar and streams its stdout. Exit 1 (file changed) is a warning; >=2 is fatal.
func TarProducer(o TarOpts) Producer {
	return func(ctx context.Context, w io.Writer) ([]string, error) {
		bin := o.Bin
		if bin == "" {
			bin = "tar"
		}
		cmd := exec.CommandContext(ctx, bin, TarArgs(o)...)
		cmd.Stdout = w
		errb := sysutil.NewLimitedBuffer(8192)
		cmd.Stderr = errb
		if len(o.Files) > 0 {
			cmd.Stdin = strings.NewReader(strings.Join(o.Files, "\x00") + "\x00")
		}
		err := cmd.Run()
		if err == nil {
			return nil, nil
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return []string{"FILES_CHANGED_DURING_BACKUP: " + firstLines(errb.String(), 5)}, nil
		}
		return nil, fmt.Errorf("tar failed: %w: %s", err, firstLines(errb.String(), 5))
	}
}

func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, " | ")
}

// ---- Go tar producer for single-file (DB dump) archives ----

// Entry is one regular file in a Go-generated tar.
type Entry struct {
	Digest hash.Hash // optional digest of the bytes actually sent, reset on each attempt
	Name   string
	Path   string // read from disk (size known) ...
	Data   []byte // ... or in-memory data
}

// FilesProducer writes the entries as a standard tar (sizes are known up front).
func FilesProducer(entries []Entry) Producer {
	return func(ctx context.Context, w io.Writer) ([]string, error) {
		tw := tar.NewWriter(w)
		for _, e := range entries {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if e.Path != "" {
				f, err := os.Open(e.Path)
				if err != nil {
					return nil, err
				}
				st, err := f.Stat()
				if err != nil {
					f.Close()
					return nil, err
				}
				hdr := &tar.Header{Name: e.Name, Mode: 0o600, Size: st.Size(), ModTime: time.Now(), Typeflag: tar.TypeReg}
				if err := tw.WriteHeader(hdr); err != nil {
					f.Close()
					return nil, err
				}
				var dst io.Writer = tw
				if e.Digest != nil {
					e.Digest.Reset()
					dst = io.MultiWriter(tw, e.Digest)
				}
				n, err := io.Copy(dst, f)
				f.Close()
				if err != nil {
					return nil, err
				}
				if n != st.Size() {
					return nil, fmt.Errorf("short read of %s", e.Path)
				}
				continue
			}
			hdr := &tar.Header{Name: e.Name, Mode: 0o600, Size: int64(len(e.Data)), ModTime: time.Now(), Typeflag: tar.TypeReg}
			if err := tw.WriteHeader(hdr); err != nil {
				return nil, err
			}
			if _, err := tw.Write(e.Data); err != nil {
				return nil, err
			}
		}
		return nil, tw.Close()
	}
}

// CmdProducer runs a command whose stdout is already a tar stream (e.g. `docker save`).
func CmdProducer(name string, args ...string) Producer {
	return func(ctx context.Context, w io.Writer) ([]string, error) {
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Stdout = w
		errb := sysutil.NewLimitedBuffer(4096)
		cmd.Stderr = errb
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("%s failed: %w: %s", name, err, firstLines(errb.String(), 3))
		}
		return nil, nil
	}
}

// CleanRel converts an absolute path into a tar-relative name (no leading slash).
func CleanRel(abs string) string {
	return strings.TrimPrefix(filepath.Clean(abs), "/")
}
