// Package sysutil contains small OS helpers: locking, disk space, logging, atomic writes, tmp tracking.
package sysutil

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Lock is an OS-level flock on a file.
type Lock struct{ f *os.File }

// AcquireLock takes an exclusive non-blocking flock. Released automatically when the process dies.
func AcquireLock(path string) (*Lock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another gokupper backup/restore is running (lock %s): %w", path, err)
	}
	return &Lock{f: f}, nil
}

// AcquireLockWait is AcquireLock for short critical sections: it waits up to timeout.
func AcquireLockWait(path string, timeout time.Duration) (*Lock, error) {
	deadline := time.Now().Add(timeout)
	for {
		l, err := AcquireLock(path)
		if err == nil || !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			return l, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (l *Lock) Release() {
	if l != nil && l.f != nil {
		_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
		l.f.Close()
	}
}

// FreeBytes returns the free bytes for the filesystem containing path.
func FreeBytes(path string) (uint64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

// WriteFileAtomic writes data to path via temp file, fsync and rename.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".tmp-"+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	name := f.Name()
	ok := false
	defer func() {
		if !ok {
			os.Remove(name)
		}
	}()
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	ok = true
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

// RandHex returns n random bytes hex-encoded.
func RandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ResolveTmpDir returns the temporary directory Gokupper may use for a given
// home without creating anything: <home>/tmp when it exists, otherwise the
// nearest existing ancestor of home, otherwise os.TempDir().
func ResolveTmpDir(home string) string {
	if home == "" {
		return os.TempDir()
	}
	if isDir(filepath.Join(home, "tmp")) {
		return filepath.Join(home, "tmp")
	}
	for d := filepath.Clean(home); ; {
		if isDir(d) {
			return d
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return os.TempDir()
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// ---- tmp tracking ----

// Tmp manages the tmp directory and tracks the peak size of temporary files.
type Tmp struct {
	Dir  string
	cur  atomic.Int64
	peak atomic.Int64
}

func NewTmp(dir string) (*Tmp, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	_ = os.Chmod(dir, 0o700)
	return &Tmp{Dir: dir}, nil
}

// CleanStale removes leftovers of crashed runs.
func (t *Tmp) CleanStale() int {
	ents, _ := os.ReadDir(t.Dir)
	n := 0
	for _, e := range ents {
		if os.RemoveAll(filepath.Join(t.Dir, e.Name())) == nil {
			n++
		}
	}
	return n
}

// File is a tracked temp file.
type File struct {
	*os.File
	t    *Tmp
	size int64
}

func (t *Tmp) Create(prefix string) (*File, error) {
	f, err := os.CreateTemp(t.Dir, prefix+"-*")
	if err != nil {
		return nil, err
	}
	_ = f.Chmod(0o600)
	return &File{File: f, t: t}, nil
}

// Sync records the current on-disk size in the peak statistics.
func (f *File) Track() {
	st, err := f.Stat()
	if err != nil {
		return
	}
	delta := st.Size() - f.size
	f.size = st.Size()
	cur := f.t.cur.Add(delta)
	for {
		p := f.t.peak.Load()
		if cur <= p || f.t.peak.CompareAndSwap(p, cur) {
			break
		}
	}
}

// Remove closes and deletes the file.
func (f *File) Remove() {
	f.File.Close()
	os.Remove(f.Name())
	f.t.cur.Add(-f.size)
	f.size = 0
}

func (t *Tmp) Peak() int64 { return t.peak.Load() }

// ---- logging ----

var secretRe = regexp.MustCompile(`(?i)(password|passwd|pwd|token|secret|apikey|api_key)(["']?\s*[:=]\s*)\S+`)
var uriCredRe = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://[^:/@\s]+):[^@/\s]+@`)

// Redact removes obvious credentials from a log line.
func Redact(s string) string {
	s = uriCredRe.ReplaceAllString(s, "$1:***@")
	return secretRe.ReplaceAllString(s, "$1$2***")
}

// Logger writes size-limited logs to logs/gokupper.log and stderr.
// The log file handle is kept open between writes; rotation closes it, renames
// the file to .1 and reopens on the next write.
type Logger struct {
	mu     sync.Mutex
	path   string
	max    int64
	out    io.Writer
	f      *os.File
	size   int64
	closed bool
	Quiet  bool
	secret [][]byte
}

func NewLogger(dir string, maxBytes int64, out io.Writer) *Logger {
	_ = os.MkdirAll(dir, 0o700)
	return &Logger{path: filepath.Join(dir, "gokupper.log"), max: maxBytes, out: out}
}

// AddSecret registers a literal that must never be logged.
func (l *Logger) AddSecret(s string) {
	if l == nil || len(s) < 4 {
		return
	}
	l.mu.Lock()
	l.secret = append(l.secret, []byte(s))
	l.mu.Unlock()
}

// Printf writes an informational line.
func (l *Logger) Printf(format string, a ...any) { l.writeLine("", format, a...) }

// Logf is an alias of Printf, kept for call sites that prefer the shorter name.
func (l *Logger) Logf(format string, a ...any) { l.writeLine("", format, a...) }

// Warnf writes a line prefixed with "WARN: ".
func (l *Logger) Warnf(format string, a ...any) { l.writeLine("WARN: ", format, a...) }

// Errorf writes a line prefixed with "ERROR: ".
func (l *Logger) Errorf(format string, a ...any) { l.writeLine("ERROR: ", format, a...) }

// writeLine redacts and appends one line; it is nil-safe and never panics on a
// logger without a path (stderr only).
func (l *Logger) writeLine(prefix, format string, a ...any) {
	if l == nil {
		return
	}
	line := Redact(fmt.Sprintf(format, a...))
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	b := []byte(line)
	for _, s := range l.secret {
		b = bytes.ReplaceAll(b, s, []byte("***"))
	}
	stamp := time.Now().Format("2006-01-02T15:04:05Z07:00")
	full := make([]byte, 0, len(stamp)+len(prefix)+len(b)+2)
	full = append(full, stamp+" "+prefix...)
	full = append(full, b...)
	full = append(full, '\n')
	if !l.Quiet && l.out != nil {
		_, _ = l.out.Write(full)
	}
	if l.path == "" {
		return
	}
	if l.f == nil {
		if err := l.openLocked(); err != nil {
			return
		}
	}
	if l.max > 0 && l.size > 0 && l.size+int64(len(full)) > l.max {
		l.rotateLocked()
	}
	if l.f == nil {
		return
	}
	n, err := l.f.Write(full)
	l.size += int64(n)
	if err != nil {
		// A broken handle must not silence later writes: drop it and reopen lazily.
		_ = l.f.Close()
		l.f = nil
		l.size = 0
	}
}

// openLocked opens the log file in append mode and records its current size.
func (l *Logger) openLocked() error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	size := int64(0)
	if st, err := f.Stat(); err == nil {
		size = st.Size()
	}
	l.f, l.size = f, size
	return nil
}

// rotateLocked closes the handle, moves the log to .1 and reopens a fresh file.
func (l *Logger) rotateLocked() {
	if l.f != nil {
		_ = l.f.Close()
		l.f = nil
	}
	l.size = 0
	_ = os.Rename(l.path, l.path+".1")
	_ = l.openLocked()
}

// Close releases the log file handle. It is idempotent and nil-safe.
func (l *Logger) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	l.size = 0
	return err
}

// LimitedBuffer keeps only the last N bytes written (bounded stderr capture).
type LimitedBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func NewLimitedBuffer(max int) *LimitedBuffer { return &LimitedBuffer{max: max} }

func (b *LimitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.max {
		b.buf = b.buf[len(b.buf)-b.max:]
	}
	return len(p), nil
}

func (b *LimitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}

// PeakRSSKB reads VmHWM of this process (Linux).
func PeakRSSKB() int64 {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return -1
	}
	for _, line := range bytes.Split(b, []byte("\n")) {
		if bytes.HasPrefix(line, []byte("VmHWM:")) {
			var kb int64
			fmt.Sscanf(string(line), "VmHWM: %d kB", &kb)
			return kb
		}
	}
	return -1
}
