package sysutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAcquireLockContentionAndRelease(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "gokupper.lock")
	l1, err := AcquireLock(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AcquireLock(p); err == nil {
		t.Fatal("second AcquireLock must fail while the first is held")
	} else if !strings.Contains(err.Error(), "another gokupper") {
		t.Fatalf("unexpected contention error: %v", err)
	}
	l1.Release()
	l2, err := AcquireLock(p)
	if err != nil {
		t.Fatalf("lock not released: %v", err)
	}
	l2.Release()
	var nilLock *Lock
	nilLock.Release() // must not panic
}

func TestWriteFileAtomic(t *testing.T) {
	p := filepath.Join(t.TempDir(), "nested", "status.json")
	if err := WriteFileAtomic(p, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "hello" {
		t.Fatalf("content = %q", b)
	}
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("mode = %o, want 600", perm)
	}
	// Overwrite and make sure no temp leftovers are kept.
	if err := WriteFileAtomic(p, []byte("again"), 0o644); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "again" {
		t.Fatalf("overwrite failed: %q", b)
	}
	ents, _ := os.ReadDir(filepath.Dir(p))
	if len(ents) != 1 {
		t.Fatalf("temporary files left behind: %v", ents)
	}
}

func TestRedact(t *testing.T) {
	cases := map[string]string{
		"password=hunter2":               "***",
		`{"token": "abc"}`:               "***",
		"postgres://user:pw@db:5432/app": "postgres://user:***@db:5432/app",
		"rclone api_key: AKIA1234":       "***",
		"nothing sensitive here":         "nothing sensitive here",
		"mysql --password=abc123":        "***",
	}
	for in, want := range cases {
		got := Redact(in)
		if strings.Contains(want, "***") && !strings.Contains(got, "***") {
			t.Errorf("Redact(%q) = %q, credentials not masked", in, got)
		}
		if want == in && got != in {
			t.Errorf("Redact(%q) = %q, clean text changed", in, got)
		}
	}
}

func TestLoggerWritesAndRedacts(t *testing.T) {
	dir := t.TempDir()
	var out strings.Builder
	l := NewLogger(dir, 0, &out)
	l.AddSecret("s3cr3t-value")
	l.AddSecret("ab") // too short to be a secret; ignored
	l.Printf("backup %s token=abc", "s3cr3t-value")
	l.Logf("second line")
	l.Warnf("warning %d", 7)
	l.Errorf("failure")
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "gokupper.log"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if strings.Contains(s, "s3cr3t-value") || strings.Contains(s, "token=abc") {
		t.Fatalf("log leaks secrets: %s", s)
	}
	for _, want := range []string{"backup ***", "token=***", "second line", "WARN: warning 7", "ERROR: failure"} {
		if !strings.Contains(s, want) {
			t.Errorf("log missing %q: %s", want, s)
		}
	}
	if !strings.Contains(out.String(), "second line") {
		t.Error("stderr copy missing")
	}
	if err := l.Close(); err != nil {
		t.Fatalf("second Close must be a no-op, got %v", err)
	}
}

func TestLoggerKeepsHandleOpen(t *testing.T) {
	dir := t.TempDir()
	l := NewLogger(dir, 0, nil)
	l.Printf("first")
	l.mu.Lock()
	first := l.f
	l.mu.Unlock()
	if first == nil {
		t.Fatal("logger must keep an open file handle")
	}
	p := filepath.Join(dir, "gokupper.log")
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	l.Printf("second")
	l.mu.Lock()
	same := l.f == first
	l.mu.Unlock()
	if !same {
		t.Fatal("logger reopened the file instead of writing through the open handle")
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("expected the unlinked path to stay absent while the handle is open")
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	// After Close the handle is released; the logger stays silent instead of reopening.
	l.Printf("after close")
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatal("closed logger must not recreate the file")
	}
}

func TestLoggerRotates(t *testing.T) {
	dir := t.TempDir()
	l := NewLogger(dir, 200, nil)
	line := strings.Repeat("x", 60)
	for i := 0; i < 20; i++ {
		l.Printf(line)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "gokupper.log")
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() > 200 {
		t.Fatalf("active log grew to %d bytes, max is 200", st.Size())
	}
	rot, err := os.Stat(p + ".1")
	if err != nil {
		t.Fatalf("log was never rotated: %v", err)
	}
	if rot.Size() == 0 {
		t.Fatal("rotated file is empty")
	}
}

func TestLoggerNilSafety(t *testing.T) {
	var l *Logger
	l.Printf("no panic")
	l.Logf("no panic")
	l.Warnf("no panic")
	l.Errorf("no panic")
	l.AddSecret("value")
	if err := l.Close(); err != nil {
		t.Fatalf("nil Close = %v", err)
	}
	// A logger without a path still prints to its writer.
	var out strings.Builder
	noPath := &Logger{out: &out}
	noPath.Printf("hello")
	if !strings.Contains(out.String(), "hello") {
		t.Fatal("path-less logger must still write to out")
	}
}

func TestLimitedBufferTruncates(t *testing.T) {
	b := NewLimitedBuffer(10)
	if _, err := b.Write([]byte("abcdefghij")); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write([]byte("klmno")); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); got != "fghijklmno" {
		t.Fatalf("buffer = %q, want the last 10 bytes", got)
	}
}

func TestResolveTmpDir(t *testing.T) {
	root := t.TempDir()
	withTmp := filepath.Join(root, "home")
	if err := os.MkdirAll(filepath.Join(withTmp, "tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := ResolveTmpDir(withTmp); got != filepath.Join(withTmp, "tmp") {
		t.Fatalf("ResolveTmpDir = %q, want <home>/tmp", got)
	}

	// Nothing under the nested path exists: fall back to the nearest existing
	// ancestor and create nothing on the way.
	missing := filepath.Join(root, "no", "such", "deep", "home")
	got := ResolveTmpDir(missing)
	if st, err := os.Stat(got); err != nil || !st.IsDir() {
		t.Fatalf("resolved %q is not an existing directory: %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(root, "no")); !os.IsNotExist(err) {
		t.Fatalf("ResolveTmpDir created directories: %v", err)
	}
	if strings.HasPrefix(got, missing) {
		t.Fatalf("resolved %q must not be inside the missing path", got)
	}

	if got := ResolveTmpDir(""); got != os.TempDir() {
		t.Fatalf("ResolveTmpDir(\"\") = %q, want %q", got, os.TempDir())
	}
}

func TestTmpTracking(t *testing.T) {
	tp, err := NewTmp(filepath.Join(t.TempDir(), "tmp"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := tp.Create("dump")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte(strings.Repeat("a", 4096))); err != nil {
		t.Fatal(err)
	}
	f.Track()
	if tp.Peak() < 4096 {
		t.Fatalf("peak = %d, want >= 4096", tp.Peak())
	}
	f.Remove()
	if tp.Peak() < 4096 {
		t.Fatal("peak must not decrease after removal")
	}
}
