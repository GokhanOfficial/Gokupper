package stream

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gokupper/internal/rclone"
)

func rc(t *testing.T) (*rclone.Client, string) {
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone missing")
	}
	d := t.TempDir()
	c := rclone.New(":local:", d, "", nil)
	c.Retries = 0
	return c, d
}

func TestUploadGzipLevel1AndChecksum(t *testing.T) {
	c, d := rc(t)
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "a.txt"), []byte("hello hello hello"), 0o644)
	res, err := Upload(context.Background(), c, "x/a.tar.gz", 1, TarProducer(TarOpts{Root: src, Names: []string{"."}}))
	if err != nil {
		t.Fatal(err)
	}
	f, _ := os.Open(filepath.Join(d, "x/a.tar.gz"))
	defer f.Close()
	b, _ := io.ReadAll(f)
	sum := sha256.Sum256(b)
	if hex.EncodeToString(sum[:]) != res.SHA256 || int64(len(b)) != res.Size {
		t.Fatal("checksum/size computed on the stream differs from the stored object")
	}
	lvl, _ := GzipHeaderLevel(bytesReader(b))
	if lvl != 4 {
		t.Fatalf("gzip header says level flag %d, want 4 (fastest, level 1)", lvl)
	}
	if _, err := gzip.NewReader(bytesReader(b)); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("tar", "tzf", filepath.Join(d, "x/a.tar.gz")).CombinedOutput(); err != nil {
		t.Fatalf("standard tar cannot read archive: %v %s", err, out)
	}
}

type br struct {
	b []byte
	i int
}

func (r *br) Read(p []byte) (int, error) {
	if r.i >= len(r.b) {
		return 0, io.EOF
	}
	n := copy(p, r.b[r.i:])
	r.i += n
	return n, nil
}
func bytesReader(b []byte) io.Reader { return &br{b: b} }

func TestTarFailureFailsUpload(t *testing.T) {
	c, _ := rc(t)
	_, err := Upload(context.Background(), c, "x/b.tar.gz", 1, TarProducer(TarOpts{Root: "/nonexistent-root-dir", Names: []string{"x"}}))
	if err == nil {
		t.Fatal("tar failure must fail the upload even if rclone succeeded")
	}
}

func TestProducerErrorAndRcloneFailure(t *testing.T) {
	c, _ := rc(t)
	_, err := Upload(context.Background(), c, "x/c.tar.gz", 1, func(ctx context.Context, w io.Writer) ([]string, error) {
		w.Write([]byte("partial"))
		return nil, errors.New("boom")
	})
	if err == nil {
		t.Fatal("producer error ignored")
	}
	bad := rclone.New(":local:", "/proc/definitely/not/writable", "", nil)
	bad.Retries = 0
	if _, err := Upload(context.Background(), bad, "x/d.tar.gz", 1, FilesProducer([]Entry{{Name: "a", Data: []byte("x")}})); err == nil {
		t.Fatal("rclone failure ignored")
	}
}

func TestLargeFileStreamsWithoutLocalCopy(t *testing.T) {
	c, remote := rc(t)
	src := t.TempDir()
	big := filepath.Join(src, "big.bin")
	f, _ := os.Create(big)
	chunk := make([]byte, 1<<20)
	for i := range chunk {
		chunk[i] = byte(i * 7)
	}
	for i := 0; i < 128; i++ { // 128 MiB
		f.Write(chunk)
	}
	f.Close()
	watch := t.TempDir() // stands in for Gokupper tmp: must stay empty
	t.Setenv("TMPDIR", watch)
	res, err := Upload(context.Background(), c, "big.tar.gz", 1, TarProducer(TarOpts{Root: src, Names: []string{"big.bin"}}))
	if err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(watch); len(ents) != 0 {
		t.Fatalf("streaming left local files: %v", ents)
	}
	if res.RawSize < 128<<20 {
		t.Fatalf("raw size %d", res.RawSize)
	}
	if st, _ := os.Stat(filepath.Join(remote, "big.tar.gz")); st.Size() != res.Size {
		t.Fatal("remote size mismatch")
	}
}

func contains(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}

func indexOf(hay []string, needle string) int {
	for i, h := range hay {
		if h == needle {
			return i
		}
	}
	return -1
}

func TestTarArgs(t *testing.T) {
	cases := []struct {
		name    string
		opts    TarOpts
		want    []string
		notWant []string
		// ordered lists must appear in this order
		ordered []string
	}{
		{
			name:    "whole directory stays on one filesystem",
			opts:    TarOpts{Root: "/srv", Names: []string{"."}},
			want:    []string{"--create", "--file=-", "--format=posix", "--numeric-owner", "--acls", "--xattrs", "--one-file-system", "--anchored", "--no-anchored", "-C", "/srv", "--", "."},
			ordered: []string{"--anchored", "--no-anchored", "-C", "--"},
		},
		{
			name:    "crossing mount points omits --one-file-system",
			opts:    TarOpts{Root: "/", Names: []string{"srv"}, CrossMnt: true},
			want:    []string{"-C", "/", "--", "srv"},
			notWant: []string{"--one-file-system"},
		},
		{
			name:    "anchored and floating excludes are escaped",
			opts:    TarOpts{Root: "/srv", Names: []string{"app"}, Anchored: []string{"app/data/downloads"}, Floating: []string{"*.log", "node_modules"}},
			want:    []string{"--exclude=app/data/downloads", `--exclude=\*.log`, "--exclude=node_modules"},
			ordered: []string{"--anchored", "--exclude=app/data/downloads", "--no-anchored", `--exclude=\*.log`, "--exclude=node_modules"},
		},
		{
			name:    "explicit file list uses --no-recursion and stdin",
			opts:    TarOpts{Root: "/srv", Files: []string{"a", "b"}},
			want:    []string{"--no-recursion", "--null", "-T", "-"},
			ordered: []string{"-C", "/srv", "--no-recursion", "--null", "-T", "-"},
		},
		{
			name: "glob characters in exclude patterns are escaped literally",
			opts: TarOpts{Root: "/srv", Names: []string{"."}, Floating: []string{"a[0]*"}},
			want: []string{`--exclude=a\[0]\*`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := TarArgs(tc.opts)
			for _, w := range tc.want {
				if !contains(got, w) {
					t.Errorf("missing %q in %v", w, got)
				}
			}
			for _, w := range tc.notWant {
				if contains(got, w) {
					t.Errorf("unexpected %q in %v", w, got)
				}
			}
			prev := -1
			for _, w := range tc.ordered {
				i := indexOf(got, w)
				if i < 0 {
					t.Fatalf("missing %q in %v", w, got)
				}
				if i < prev {
					t.Fatalf("%q out of order in %v", w, got)
				}
				prev = i
			}
			if got[0] != "--create" || got[1] != "--file=-" {
				t.Fatalf("archive must be written to stdin/stdout: %v", got[:2])
			}
		})
	}
}

func TestCleanRel(t *testing.T) {
	cases := map[string]string{
		"/srv/apps":       "srv/apps",
		"/srv/apps/":      "srv/apps",
		"/srv//apps/../x": "srv/x",
		"srv/apps":        "srv/apps",
		"/":               "",
		".":               ".",
	}
	for in, want := range cases {
		if got := CleanRel(in); got != want {
			t.Errorf("CleanRel(%q) = %q, want %q", in, got, want)
		}
	}
}

func gzipBytes(t *testing.T, level int) []byte {
	t.Helper()
	var buf gzipBuffer
	w, err := gzip.NewWriterLevel(&buf, level)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte("hello hello hello")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.b
}

type gzipBuffer struct{ b []byte }

func (g *gzipBuffer) Write(p []byte) (int, error) {
	g.b = append(g.b, p...)
	return len(p), nil
}

func TestGzipHeaderLevel(t *testing.T) {
	cases := []struct {
		name  string
		level int
		want  byte
	}{
		{"fastest is level 1", 1, 4},
		{"default keeps xfl zero", 5, 0},
		{"best compression is level 9", 9, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := GzipHeaderLevel(bytesReader(gzipBytes(t, tc.level)))
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("XFL = %d, want %d for level %d", got, tc.want, tc.level)
			}
		})
	}
	if _, err := GzipHeaderLevel(bytesReader([]byte("plain text, not gzip"))); err == nil {
		t.Fatal("non-gzip input must fail")
	}
	if _, err := GzipHeaderLevel(bytesReader([]byte{0x1f, 0x8b})); err == nil {
		t.Fatal("truncated header must fail")
	}
}

func fakeBin(t *testing.T, script string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestTarExit1IsWarningExit2IsFatal(t *testing.T) {
	c, _ := rc(t)
	warn := fakeBin(t, "echo data\necho 'tar: x/f: file changed as we read it' >&2\nexit 1\n")
	res, err := Upload(context.Background(), c, "x/w.tar.gz", 1, TarProducer(TarOpts{Bin: warn, Root: "/", Names: []string{"x"}}))
	if err != nil {
		t.Fatalf("tar exit 1 must be tolerated: %v", err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "file changed") {
		t.Fatalf("warning missing: %v", res.Warnings)
	}
	fatal := fakeBin(t, "echo 'tar: I/O error' >&2\nexit 2\n")
	if _, err := Upload(context.Background(), c, "x/f.tar.gz", 1, TarProducer(TarOpts{Bin: fatal, Root: "/", Names: []string{"x"}})); err == nil {
		t.Fatal("tar exit 2 must fail the upload")
	}
}

// When rclone dies mid-stream (e.g. HTTP 429), tar is killed by SIGPIPE. The reported error must be
// the rclone failure so that it is classified and backed off as rate limiting.
func TestRcloneFailureReportedOverBrokenPipe(t *testing.T) {
	c, _ := rc(t)
	c.Bin = fakeBin(t, "exec 0<&-\necho 'googleapi: got HTTP response code 429' >&2\nexit 1\n")
	big := t.TempDir()
	buf := make([]byte, 1<<20)
	f, err := os.Create(filepath.Join(big, "big"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 16; i++ {
		_, _ = rand.Read(buf)
		f.Write(buf)
	}
	f.Close()
	_, err = Upload(context.Background(), c, "x/p.tar.gz", 1, TarProducer(TarOpts{Root: big, Names: []string{"big"}}))
	if err == nil {
		t.Fatal("expected failure")
	}
	if !rclone.IsRateLimited(err) || !strings.Contains(err.Error(), "rclone rcat failed") {
		t.Fatalf("rclone root cause not surfaced: %v", err)
	}
}
