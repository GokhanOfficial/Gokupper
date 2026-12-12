package rclone

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeScript records its argv and answers each subcommand with canned output.
// Env knobs: REC_LOG (record file), ABOUT_JSON, ABOUT_ERR, RCAT_OUT.
const fakeScript = `#!/bin/sh
set -u
{
  printf 'CMD\n'
  for a in "$@"; do printf '%s\n' "$a"; done
} >> "$REC_LOG"

sub=""
skip=""
for a in "$@"; do
  if [ "$skip" = "1" ]; then skip=""; continue; fi
  case "$a" in
    --config) skip=1 ;;
    -*) ;;
    *) sub="$a"; break ;;
  esac
done

case "$sub" in
  version) echo "rclone v9.9.9-fake" ;;
  lsjson) echo "[]" ;;
  cat) echo "payload" ;;
  about)
    if [ -n "${ABOUT_ERR:-}" ]; then printf '%s\n' "$ABOUT_ERR" >&2; exit 1; fi
    printf '%s\n' "${ABOUT_JSON:-}"
    ;;
  rcat) cat > "${RCAT_OUT:-/dev/null}" ;;
  size) echo '{"count":3,"bytes":1234}' ;;
  deletefile|purge|mkdir|delete) exit 0 ;;
  *) exit 0 ;;
esac
`

type recorder struct {
	bin string
	log string
}

func newFake(t *testing.T, extra []string) (*Client, *recorder) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "rclone")
	if err := os.WriteFile(bin, []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "record.log")
	t.Setenv("REC_LOG", log)
	t.Setenv("ABOUT_ERR", "")
	t.Setenv("ABOUT_JSON", `{"total":1,"used":1,"free":0}`)
	t.Setenv("RCAT_OUT", filepath.Join(dir, "rcat.out"))
	c := New("remote", "base", filepath.Join(dir, "rclone.conf"), extra)
	c.Bin = bin
	c.Retries = 0
	return c, &recorder{bin: bin, log: log}
}

// calls returns the recorded argument lists, one per rclone invocation.
func (r *recorder) calls(t *testing.T) [][]string {
	t.Helper()
	b, err := os.ReadFile(r.log)
	if err != nil {
		t.Fatalf("no rclone invocation recorded: %v", err)
	}
	var out [][]string
	var cur []string
	started := false
	for _, line := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
		if line == "CMD" {
			if started {
				out = append(out, cur)
			}
			cur, started = nil, true
			continue
		}
		cur = append(cur, line)
	}
	if started {
		out = append(out, cur)
	}
	return out
}

// assertExtra checks that every invocation carries the extra flags first and
// the --config pair right after them.
func assertExtra(t *testing.T, calls [][]string, extra []string, cfg string) {
	t.Helper()
	if len(calls) == 0 {
		t.Fatal("no invocations recorded")
	}
	for i, args := range calls {
		if len(args) < len(extra)+2 {
			t.Fatalf("call %d too short: %v", i, args)
		}
		for j, e := range extra {
			if args[j] != e {
				t.Fatalf("call %d (sub %q): extra flag %d = %q, want %q (args %v)", i, args[len(extra)+2], j, args[j], e, args)
			}
		}
		if args[len(extra)] != "--config" || args[len(extra)+1] != cfg {
			t.Fatalf("call %d: config pair = %v, want --config %q (args %v)", i, args[len(extra):len(extra)+2], cfg, args)
		}
	}
}

func TestExtraFlagsAppliedToEveryInvocation(t *testing.T) {
	extra := []string{"--transfers=4", "--fast-list"}
	c, rec := newFake(t, extra)
	ctx := context.Background()

	if _, err := c.Version(ctx); err != nil {
		t.Fatalf("version: %v", err)
	}
	if _, err := c.List(ctx, "", false); err != nil {
		t.Fatalf("lsjson: %v", err)
	}
	if err := c.Cat(ctx, "x/a.json", os.Stdout); err != nil {
		t.Fatalf("cat: %v", err)
	}
	if _, err := c.About(ctx); err != nil {
		t.Fatalf("about: %v", err)
	}
	cmd, stdin, _, err := c.RcatCmd(ctx, "x/up.tar.gz")
	if err != nil {
		t.Fatalf("rcat: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("rcat start: %v", err)
	}
	if _, err := stdin.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("rcat wait: %v", err)
	}
	if err := c.DeleteFile(ctx, "x/old.tar.gz"); err != nil {
		t.Fatalf("deletefile: %v", err)
	}
	if err := c.Purge(ctx, "x/sets"); err != nil {
		t.Fatalf("purge: %v", err)
	}

	calls := rec.calls(t)
	subs := map[string]bool{}
	for _, args := range calls {
		// The subcommand is the first non-flag argument after the config pair.
		for _, a := range args[len(extra)+2:] {
			if !strings.HasPrefix(a, "-") {
				subs[a] = true
				break
			}
		}
	}
	for _, want := range []string{"version", "lsjson", "cat", "about", "rcat", "deletefile", "purge"} {
		if !subs[want] {
			t.Errorf("rclone %s was not invoked; recorded %v", want, subs)
		}
	}
	assertExtra(t, calls, extra, c.ConfigFile)

	// The upload target must not repeat the extra flags in the middle of the args.
	for _, args := range calls {
		for i := len(extra); i < len(args); i++ {
			if args[i] == extra[0] {
				t.Fatalf("extra flags injected twice: %v", args)
			}
		}
	}
	body, err := os.ReadFile(os.Getenv("RCAT_OUT"))
	if err != nil || string(body) != "hello" {
		t.Fatalf("rcat body = %q, %v", body, err)
	}
}

func TestNoExtraFlagsStillPassesConfig(t *testing.T) {
	c, rec := newFake(t, nil)
	if _, err := c.Version(context.Background()); err != nil {
		t.Fatal(err)
	}
	calls := rec.calls(t)
	if len(calls) != 1 {
		t.Fatalf("calls = %v", calls)
	}
	if calls[0][0] != "--config" || calls[0][1] != c.ConfigFile || calls[0][2] != "version" {
		t.Fatalf("args = %v", calls[0])
	}
}

func TestAboutDropsNegativeSentinels(t *testing.T) {
	c, _ := newFake(t, nil)
	t.Setenv("ABOUT_JSON", `{"total":-1,"used":1000,"free":-1001}`)
	a, err := c.About(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if a == nil {
		t.Fatal("About returned nil for a parseable response")
	}
	if a.Total != nil {
		t.Errorf("total = %d, want nil (rclone -1 sentinel)", *a.Total)
	}
	if a.Used == nil || *a.Used != 1000 {
		t.Errorf("used = %v, want 1000", a.Used)
	}
	if a.Free != nil {
		t.Errorf("free = %d, want nil (unknown total means synthetic free)", *a.Free)
	}
}

func TestAboutPreservesGenuineOverQuota(t *testing.T) {
	c, _ := newFake(t, nil)
	t.Setenv("ABOUT_JSON", `{"total":5000,"used":6000,"free":-1000}`)
	a, err := c.About(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if a.Total == nil || *a.Total != 5000 {
		t.Fatalf("total = %v, want 5000", a.Total)
	}
	if a.Used == nil || *a.Used != 6000 {
		t.Fatalf("used = %v, want 6000", a.Used)
	}
	if a.Free == nil || *a.Free != -1000 {
		t.Fatalf("free = %v, want -1000 (over quota must be preserved)", a.Free)
	}
}

func TestAboutUnsupportedIsNotAnError(t *testing.T) {
	c, _ := newFake(t, nil)
	t.Setenv("ABOUT_JSON", "")
	t.Setenv("ABOUT_ERR", "ERROR : about : doesn't support about")
	a, err := c.About(context.Background())
	if err != nil {
		t.Fatalf("unsupported about must not be an error: %v", err)
	}
	if a == nil {
		return // (nil, nil) is the documented "unsupported" answer
	}
	if a.Total != nil || a.Used != nil || a.Free != nil {
		t.Fatalf("unsupported about must yield nil fields, got %+v", a)
	}
}

func TestAboutOtherErrorsSurface(t *testing.T) {
	c, _ := newFake(t, nil)
	t.Setenv("ABOUT_JSON", "")
	t.Setenv("ABOUT_ERR", "ERROR : failed to create file system: bad token")
	if _, err := c.About(context.Background()); err == nil {
		t.Fatal("auth failures must surface")
	}
}

func TestNormalizeRemote(t *testing.T) {
	cases := map[string]string{
		"":                 "",
		"name":             "name:",
		"name:":            "name:",
		"name:path":        "name:path",
		":local:":          ":local:",
		":s3,provider=xx:": ":s3,provider=xx:",
	}
	for in, want := range cases {
		if got := NormalizeRemote(in); got != want {
			t.Errorf("NormalizeRemote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFull(t *testing.T) {
	cases := []struct {
		remote, base, rel, want string
	}{
		{"remote", "gokupper", "a/b.tar.gz", "remote:gokupper/a/b.tar.gz"},
		{"remote:", "gokupper", "a", "remote:gokupper/a"},
		{"remote", "gokupper", "", "remote:gokupper"},
		{"remote", "", "a/b", "remote:a/b"},
		{"remote", "", "", "remote:"},
		{":local:", "/tmp/x", "y", ":local:/tmp/x/y"},
	}
	for _, tc := range cases {
		c := &Client{Remote: tc.remote, Base: tc.base}
		if got := c.Full(tc.rel); got != tc.want {
			t.Errorf("Full(%q, %q, %q) = %q, want %q", tc.remote, tc.base, tc.rel, got, tc.want)
		}
	}
}

func TestIsNotFound(t *testing.T) {
	if !IsNotFound(ErrNotFound) {
		t.Fatal("ErrNotFound must satisfy IsNotFound")
	}
	if IsNotFound(nil) {
		t.Fatal("nil is not a not-found error")
	}
	if IsNotFound(&CmdError{Args: "cat", Code: 1, Stderr: "broken"}) {
		t.Fatal("a plain command error is not a not-found error")
	}
	c, _ := newFake(t, nil)
	// Purge refuses the repository root.
	if err := c.Purge(context.Background(), ""); err == nil {
		t.Fatal("Purge(\"\") must be refused")
	}
}

func TestVersionParsesFirstLine(t *testing.T) {
	c, _ := newFake(t, nil)
	v, err := c.Version(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(v, "rclone v9.9.9-fake") {
		t.Fatalf("version = %q", v)
	}
}

func TestIsRateLimited(t *testing.T) {
	for _, m := range []string{
		"rclone rcat failed: exit status 1: googleapi: got HTTP response code 429 with body: rateLimitExceeded",
		"googleapi: Error 403: User rate limit exceeded, userRateLimitExceeded",
		"429 Too Many Requests",
	} {
		if !IsRateLimited(errors.New(m)) {
			t.Errorf("not detected as rate limited: %s", m)
		}
	}
	for _, m := range []string{"permission denied", "directory not found", "exit status 1: no space left on device"} {
		if IsRateLimited(errors.New(m)) {
			t.Errorf("false positive: %s", m)
		}
	}
	if IsRateLimited(nil) {
		t.Error("nil is not rate limited")
	}
}

func TestNextBackoff(t *testing.T) {
	setTestBackoffJitter(t, 0)
	rl := errors.New("googleapi: got HTTP response code 429")
	other := errors.New("boom")
	if got := NextBackoff(5*time.Second, 5*time.Second, other); got != 5*time.Second {
		t.Errorf("plain error must keep base backoff, got %v", got)
	}
	d := NextBackoff(5*time.Second, 5*time.Second, rl)
	if d != 30*time.Second {
		t.Errorf("first 429 backoff = %v, want 30s", d)
	}
	d = NextBackoff(5*time.Second, d*2, rl)
	if d != 60*time.Second {
		t.Errorf("second 429 backoff = %v, want 60s", d)
	}
	if got := NextBackoff(10*time.Minute, 10*time.Minute, rl); got != 10*time.Minute {
		t.Errorf("configured base above cap must be respected, got %v", got)
	}
	if got := NextBackoff(5*time.Second, 4*time.Minute*2, rl); got != 5*time.Minute {
		t.Errorf("cap = %v, want 5m", got)
	}
}

func TestNextBackoffHonorsRetryAfter(t *testing.T) {
	setTestBackoffJitter(t, -0.2)
	for _, tc := range []struct {
		message string
		want    time.Duration
	}{
		{"429 Too Many Requests: Retry-After: 80", 80 * time.Second},
		{"429 Too Many Requests; retry after 90 seconds", 90 * time.Second},
		{"429 Too Many Requests\nRetry-After: 999999999999999999999", 5 * time.Minute},
	} {
		if got := NextBackoff(time.Second, time.Second, errors.New(tc.message)); got != tc.want {
			t.Errorf("%q: got %v, want %v", tc.message, got, tc.want)
		}
	}
}

func TestNextBackoffJitter(t *testing.T) {
	for _, tc := range []struct {
		jitter float64
		want   time.Duration
	}{
		{-0.2, 8 * time.Second},
		{0.2, 12 * time.Second},
	} {
		setTestBackoffJitter(t, tc.jitter)
		if got := NextBackoff(10*time.Second, 10*time.Second, errors.New("temporary error")); got != tc.want {
			t.Errorf("jitter %v: got %v, want %v", tc.jitter, got, tc.want)
		}
	}
}

func setTestBackoffJitter(t *testing.T, jitter float64) {
	t.Helper()
	original := backoffJitter
	backoffJitter = func() float64 { return jitter }
	t.Cleanup(func() { backoffJitter = original })
}
