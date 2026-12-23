// Package rclone wraps the rclone CLI. Gokupper never implements its own cloud client.
package rclone

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"gokupper/internal/sysutil"
)

var ErrNotFound = errors.New("rclone: not found")

type Client struct {
	Bin        string
	Remote     string // "name:" or ":local:" etc.
	Base       string // path prefix inside the remote
	ConfigFile string
	Extra      []string
	Retries    int
	Backoff    time.Duration

	// noSHA256 is set (atomically) once the backend said that it has no SHA-256 at all, as every
	// crypt remote does. Asking again would cost one rclone process per archive.
	noSHA256 uint32
}

func New(remote, base, cfgFile string, extra []string) *Client {
	return &Client{Bin: "rclone", Remote: remote, Base: base, ConfigFile: cfgFile, Extra: extra, Retries: 2, Backoff: 5 * time.Second}
}

// At returns a client for another repository that uses the same rclone settings.
func (c *Client) At(remote, base string) *Client {
	return &Client{Bin: c.Bin, Remote: remote, Base: base, ConfigFile: c.ConfigFile, Extra: c.Extra, Retries: c.Retries, Backoff: c.Backoff}
}

// NormalizeRemote makes "name" -> "name:".
func NormalizeRemote(r string) string {
	if r != "" && !strings.Contains(r, ":") {
		return r + ":"
	}
	return r
}

// Full builds remote:base/rel.
func (c *Client) Full(rel string) string {
	r := NormalizeRemote(c.Remote)
	p := path.Join(c.Base, rel)
	if p == "." {
		p = ""
	}
	if strings.HasSuffix(r, ":") || p == "" {
		return r + p
	}
	return r + "/" + p
}

// base assembles every rclone argument list: user extra flags first, then the
// optional --config, then the subcommand and its arguments.
func (c *Client) base(sub ...string) []string {
	a := append([]string{}, c.Extra...)
	if c.ConfigFile != "" {
		a = append(a, "--config", c.ConfigFile)
	}
	a = append(a, sub...)
	return a
}

type CmdError struct {
	Args   string
	Code   int
	Stderr string
}

func (e *CmdError) Error() string {
	return fmt.Sprintf("rclone %s: exit %d: %s", e.Args, e.Code, strings.TrimSpace(e.Stderr))
}

// NewCmdError describes a failed rclone process: err is what exec returned.
func NewCmdError(sub string, err error, stderr string) *CmdError {
	code := -1
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	}
	if strings.TrimSpace(stderr) == "" {
		stderr = err.Error() // rclone was killed or did not start
	}
	return &CmdError{Args: sub, Code: code, Stderr: stderr}
}

// notFound reports rclone's exit codes for a missing directory or file.
func (e *CmdError) notFound() bool { return e.Code == 3 || e.Code == 4 }

func (c *Client) exec(ctx context.Context, stdin io.Reader, stdout io.Writer, sub ...string) *CmdError {
	cmd := exec.CommandContext(ctx, c.Bin, c.base(sub...)...)
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	errb := sysutil.NewLimitedBuffer(4096)
	cmd.Stderr = errb
	if err := cmd.Run(); err != nil {
		return NewCmdError(sub[0], err, errb.String())
	}
	return nil
}

// run is exec for commands that work on a single object or directory.
func (c *Client) run(ctx context.Context, stdin io.Reader, stdout io.Writer, sub ...string) error {
	ce := c.exec(ctx, stdin, stdout, sub...)
	if ce == nil {
		return nil
	}
	if ce.notFound() || strings.Contains(ce.Stderr, "directory not found") || strings.Contains(ce.Stderr, "object not found") {
		return ErrNotFound
	}
	return ce
}

// out runs rclone and captures stdout.
func (c *Client) out(ctx context.Context, sub ...string) ([]byte, error) {
	var out bytes.Buffer
	if err := c.run(ctx, nil, &out, sub...); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Rate-limit backoff bounds: Google Drive and similar backends need far longer than the
// configured base backoff once they answer HTTP 429 / rateLimitExceeded.
const (
	RateLimitMinBackoff = 30 * time.Second
	MaxBackoff          = 5 * time.Minute
)

var (
	backoffJitter = func() float64 { return rand.Float64()*0.4 - 0.2 }
	retryAfter    = regexp.MustCompile(`(?i)\bretry[- ]after(?:[[:blank:]]*:[[:blank:]]*|[[:blank:]]+)([0-9]+)\b`)
)

// IsRateLimited reports whether err looks like a transient remote rate-limit / throttling error.
func IsRateLimited(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	for _, k := range []string{"http response code 429", "status code 429", "error 429", "429 too many requests", "too many requests",
		"ratelimitexceeded", "rate limit exceeded", "rate_limit_exceeded", "slowdown", "http response code 503", "serviceunavailable"} {
		if strings.Contains(m, k) {
			return true
		}
	}
	return false
}

// NextBackoff returns the delay to wait before the next attempt. base is the configured backoff and
// cur is the current retry delay before jitter. Rate-limit errors impose a
// minimum cooldown; Retry-After can raise the minimum up to the backoff cap.
func NextBackoff(base, cur time.Duration, err error) time.Duration {
	limit := max(MaxBackoff, base)
	floor := time.Duration(0)
	if base > MaxBackoff {
		floor = base
	}
	if IsRateLimited(err) {
		floor = max(floor, RateLimitMinBackoff)
	}
	delay := min(max(cur, floor), limit)
	if err != nil {
		for _, match := range retryAfter.FindAllStringSubmatch(err.Error(), -1) {
			seconds, err := strconv.ParseUint(match[1], 10, 64)
			if err != nil || seconds > uint64(MaxBackoff/time.Second) {
				floor = max(floor, MaxBackoff)
				break
			}
			floor = max(floor, time.Duration(seconds)*time.Second)
		}
	}
	jittered := float64(delay) * (1 + backoffJitter())
	if jittered >= float64(limit) {
		return limit
	}
	if jittered <= float64(floor) {
		return floor
	}
	return time.Duration(jittered)
}

// Retry runs fn with exponential backoff (not for streaming uploads). A missing object is final.
func (c *Client) Retry(ctx context.Context, fn func() error) error {
	var err error
	d := c.Backoff
	for i := 0; i <= c.Retries; i++ {
		err = fn()
		if err == nil || errors.Is(err, ErrNotFound) || ctx.Err() != nil {
			return err
		}
		if i < c.Retries {
			d = NextBackoff(c.Backoff, d, err)
			if err := sysutil.Sleep(ctx, d); err != nil {
				return err
			}
			d *= 2
		}
	}
	return err
}

// Version checks rclone availability.
func (c *Client) Version(ctx context.Context) (string, error) {
	b, err := c.out(ctx, "version")
	if err != nil {
		return "", err
	}
	line, _, _ := strings.Cut(string(b), "\n")
	return strings.TrimSpace(line), nil
}

// RcatCmd prepares `rclone rcat` for a streaming upload. Caller owns the process lifecycle.
func (c *Client) RcatCmd(ctx context.Context, rel string) (*exec.Cmd, io.WriteCloser, *sysutil.LimitedBuffer, error) {
	args := c.base("rcat", c.Full(rel))
	cmd := exec.CommandContext(ctx, c.Bin, args...)
	errb := sysutil.NewLimitedBuffer(4096)
	cmd.Stderr = errb
	w, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, err
	}
	return cmd, w, errb, nil
}

// PutBytes uploads small content (JSON documents) with retries.
func (c *Client) PutBytes(ctx context.Context, rel string, data []byte) error {
	return c.Retry(ctx, func() error {
		return c.run(ctx, bytes.NewReader(data), nil, "rcat", c.Full(rel))
	})
}

// Cat streams a remote object to w.
func (c *Client) Cat(ctx context.Context, rel string, w io.Writer) error {
	return c.run(ctx, nil, w, "cat", c.Full(rel))
}

// GetBytes downloads a small object.
func (c *Client) GetBytes(ctx context.Context, rel string) ([]byte, error) {
	var buf bytes.Buffer
	err := c.Retry(ctx, func() error { buf.Reset(); return c.Cat(ctx, rel, &buf) })
	return buf.Bytes(), err
}

type Entry struct {
	Path    string `json:"Path"`
	Name    string `json:"Name"`
	Size    int64  `json:"Size"`
	IsDir   bool   `json:"IsDir"`
	ModTime string `json:"ModTime"`
}

// CopyTo downloads the listed files (relative to rel) into the local directory dir with one
// rclone process. Files that do not exist are left out without an error. After any other error,
// the files that could be read are in dir nevertheless.
func (c *Client) CopyTo(ctx context.Context, rel string, files []string, dir string) error {
	if len(files) == 0 {
		return nil
	}
	list := strings.Join(files, "\n") + "\n"
	return c.Retry(ctx, func() error {
		// A message about one missing object can come with a failure of the others, so only the
		// exit code counts here.
		if ce := c.exec(ctx, strings.NewReader(list), nil, "copy", "--files-from-raw", "-", "--no-traverse", c.Full(rel), dir); ce != nil && !ce.notFound() {
			return ce
		}
		return nil
	})
}

// List lists rel (non-recursive unless recursive).
func (c *Client) List(ctx context.Context, rel string, recursive bool) ([]Entry, error) {
	if recursive {
		return c.list(ctx, "-R", c.Full(rel))
	}
	return c.list(ctx, c.Full(rel))
}

// ListDepth lists rel and the directories below it, depth levels in total.
func (c *Client) ListDepth(ctx context.Context, rel string, depth int) ([]Entry, error) {
	return c.list(ctx, "-R", "--max-depth", strconv.Itoa(depth), c.Full(rel))
}

func (c *Client) list(ctx context.Context, args ...string) ([]Entry, error) {
	args = append([]string{"lsjson"}, args...)
	var ents []Entry
	err := c.Retry(ctx, func() error {
		b, err := c.out(ctx, args...)
		if err != nil {
			return err
		}
		ents = nil
		return json.Unmarshal(b, &ents)
	})
	return ents, err
}

// Stat returns a single object entry.
func (c *Client) Stat(ctx context.Context, rel string) (*Entry, error) {
	dir, name := path.Split(rel)
	ents, err := c.List(ctx, dir, false)
	if err != nil {
		return nil, err
	}
	for i := range ents {
		if ents[i].Name == name {
			return &ents[i], nil
		}
	}
	return nil, ErrNotFound
}

// Sha256 asks the backend for a SHA-256. supported=false if the backend lacks it.
func (c *Client) Sha256(ctx context.Context, rel string) (sum string, supported bool, err error) {
	if atomic.LoadUint32(&c.noSHA256) != 0 {
		return "", false, nil
	}
	b, err := c.out(ctx, "hashsum", "sha256", c.Full(rel))
	if err != nil {
		var ce *CmdError
		if errors.As(err, &ce) {
			if strings.Contains(ce.Stderr, "hash type not supported") {
				atomic.StoreUint32(&c.noSHA256, 1)
			}
			return "", false, nil
		}
		return "", false, err
	}
	f := strings.Fields(string(b))
	if len(f) < 1 || len(f[0]) != 64 {
		return "", false, nil // backend printed blank/unsupported hash
	}
	return strings.ToLower(f[0]), true, nil
}

func (c *Client) DeleteFile(ctx context.Context, rel string) error {
	err := c.Retry(ctx, func() error { _, e := c.out(ctx, "deletefile", c.Full(rel)); return e })
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// Purge removes a directory and its content.
func (c *Client) Purge(ctx context.Context, rel string) error {
	if rel == "" || rel == "." || rel == "/" {
		return errors.New("refusing to purge repository root")
	}
	err := c.Retry(ctx, func() error { _, e := c.out(ctx, "purge", c.Full(rel)); return e })
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// About is the remote capacity. Unknown values are nil, never 0 and never -1.
//
// rclone emits -1 for every value a backend cannot report (local, crypt over a
// backend without quota, many S3 endpoints). Those sentinels are dropped:
// a negative Total/Used always means "unknown", and a negative Free is only
// meaningful when the backend reported a real Total - Google Drive reports
// total > 0 with negative free when the account is genuinely over quota, and
// that case is preserved as a negative Free.
type About struct {
	Total *int64 `json:"total"`
	Used  *int64 `json:"used"`
	Free  *int64 `json:"free"`
}

// About queries `rclone about --json`. Returns (nil, nil) if the backend does not support it.
func (c *Client) About(ctx context.Context) (*About, error) {
	b, err := c.out(ctx, "about", "--json", NormalizeRemote(c.Remote))
	if err != nil {
		var ce *CmdError
		if errors.As(err, &ce) && (strings.Contains(ce.Stderr, "doesn't support about") || strings.Contains(ce.Stderr, "not supported")) {
			return nil, nil
		}
		return nil, err
	}
	var a About
	if err := json.Unmarshal(b, &a); err != nil {
		return nil, err
	}
	if a.Total != nil && *a.Total < 0 {
		a.Total = nil
	}
	if a.Used != nil && *a.Used < 0 {
		a.Used = nil
	}
	// Negative free is a synthetic "-1 unknown" sentinel unless the backend
	// reported a real total, where it means "over quota".
	if a.Total == nil && a.Free != nil && *a.Free < 0 {
		a.Free = nil
	}
	return &a, nil
}

// ListRemotes returns configured remotes ("name:").
func (c *Client) ListRemotes(ctx context.Context) ([]string, error) {
	b, err := c.out(ctx, "listremotes")
	if err != nil {
		return nil, err
	}
	var r []string
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			r = append(r, l)
		}
	}
	return r, nil
}

// RemoteType returns the backend type of the configured remote ("crypt", "s3", ...).
// For connection-string remotes (":local:") the type is parsed from the string.
func (c *Client) RemoteType(ctx context.Context) (string, error) {
	r := NormalizeRemote(c.Remote)
	if strings.HasPrefix(r, ":") {
		t, _, _ := strings.Cut(strings.TrimPrefix(r, ":"), ":")
		t, _, _ = strings.Cut(t, ",")
		return t, nil
	}
	name := strings.TrimSuffix(strings.SplitN(r, ":", 2)[0], ":")
	b, err := c.out(ctx, "config", "dump")
	if err != nil {
		return "", err
	}
	var dump map[string]map[string]string
	if err := json.Unmarshal(b, &dump); err != nil {
		return "", err
	}
	sec, ok := dump[name]
	if !ok {
		return "", fmt.Errorf("rclone remote %q is not configured", name)
	}
	t := sec["type"]
	if t == "alias" || t == "chunker" || t == "union" {
		return "alias:" + t, nil
	}
	return t, nil
}
