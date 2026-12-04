package update

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"gokupper/internal/sysutil"
)

var (
	// ErrDevBuild reports a current build without a parseable semver version.
	ErrDevBuild = errors.New("current build has no release version")
	// ErrDowngrade reports a target older than the running version.
	ErrDowngrade = errors.New("refusing to downgrade")
	// ErrChecksumMismatch reports a downloaded binary whose sha256 does not match.
	ErrChecksumMismatch = errors.New("checksum mismatch")
	// ErrSelfCheckFailed reports that the new binary did not report the target version.
	ErrSelfCheckFailed = errors.New("self-check failed")
	// ErrLockTimeout reports that a lock could not be acquired in time.
	ErrLockTimeout = errors.New("timed out waiting for lock")
)

const (
	lockPollInterval = 100 * time.Millisecond
	selfCheckTimeout = 10 * time.Second
)

// Options configures one updater run.
type Options struct {
	// Repo is the GitHub repository, "owner/name".
	Repo string
	// CurrentVersion is the running build version (main.version).
	CurrentVersion string
	// Channel is "", "stable" or "prerelease".
	Channel string
	// AllowPrerelease treats the channel as prerelease even when Channel is "".
	AllowPrerelease bool
	// TargetVersion pins an explicit release tag or version.
	TargetVersion string
	// Force installs even for a dev build, a downgrade or an equal version.
	Force bool
	// CheckOnly resolves versions and stops before downloading.
	CheckOnly bool
	// DryRun downloads and verifies but writes nothing and executes nothing.
	DryRun bool
	// Home holds state/update.lock and state/gokupper.lock.
	Home string
	// ExePath overrides the installed binary path (defaults to this executable).
	ExePath string
	// WaitLock is how long to poll for state/gokupper.lock; 0 fails immediately.
	WaitLock time.Duration
	// GOOS overrides runtime.GOOS (tests).
	GOOS string
	// GOARCH overrides runtime.GOARCH (tests).
	GOARCH string
	// Client overrides the GitHub client; nil means NewClient.
	Client *Client
	// Out receives progress messages; nil discards them.
	Out io.Writer
}

// Result describes what the run resolved and did.
type Result struct {
	CurrentVersion  string
	LatestVersion   string
	TagName         string
	UpdateAvailable bool
	Updated         bool
	DryRun          bool
	AssetName       string
	SHA256          string
	InstalledPath   string
}

// Run resolves a release, verifies it and (unless CheckOnly/DryRun) atomically
// replaces the installed binary, keeping <exe>.prev as the rollback copy.
func Run(ctx context.Context, opts Options) (*Result, error) {
	if err := ValidateRepo(opts.Repo); err != nil {
		return nil, err
	}
	switch opts.Channel {
	case "", "stable", "prerelease":
	default:
		return nil, fmt.Errorf("%w: %q (want \"\", \"stable\" or \"prerelease\")", ErrInvalidChannel, opts.Channel)
	}
	goos := opts.GOOS
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := opts.GOARCH
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	if goos != "linux" {
		return nil, fmt.Errorf("%w: %s/%s (gokupper only installs on linux)", ErrUnsupportedPlatform, goos, goarch)
	}
	out := opts.Out
	if out == nil {
		out = io.Discard
	}
	c := opts.Client
	if c == nil {
		c = NewClient()
	}
	maxBytes := c.maxBytes()

	res := &Result{CurrentVersion: opts.CurrentVersion, DryRun: opts.DryRun}

	rel, err := resolveRelease(ctx, c, opts)
	if err != nil {
		return nil, err
	}
	res.TagName = rel.TagName
	target, err := Parse(rel.TagName)
	if err != nil {
		return nil, fmt.Errorf("release tag %q of %s: %w", rel.TagName, opts.Repo, err)
	}
	res.LatestVersion = target.String()

	current, curErr := Parse(opts.CurrentVersion)
	if curErr != nil {
		// A dev build cannot be compared, so any published release is "newer".
		res.UpdateAvailable = true
		if opts.CheckOnly {
			return res, nil
		}
		if !opts.Force {
			return res, fmt.Errorf("%w: %q (run with --force to install %s anyway)", ErrDevBuild, opts.CurrentVersion, res.LatestVersion)
		}
	} else {
		switch cmp := target.Compare(current); {
		case cmp == 0:
			res.UpdateAvailable = false
			if !opts.Force {
				fmt.Fprintf(out, "update: %s is already installed\n", current.String())
				return res, nil
			}
		case cmp < 0:
			if !opts.Force && opts.TargetVersion == "" {
				return res, fmt.Errorf("%w: current %s is newer than target %s (use --version to pin or --force to override)", ErrDowngrade, current.String(), target.String())
			}
			res.UpdateAvailable = false
		default:
			res.UpdateAvailable = true
		}
	}

	if opts.CheckOnly {
		fmt.Fprintf(out, "update: current %s, latest %s (%s)\n", opts.CurrentVersion, res.LatestVersion, res.TagName)
		return res, nil
	}

	binary, sumsAsset, err := SelectAssets(rel, goos, goarch)
	if err != nil {
		return nil, err
	}
	if binary.Size > maxBytes {
		return nil, fmt.Errorf("%w: %q is %d bytes (limit %d)", ErrAssetTooLarge, binary.Name, binary.Size, maxBytes)
	}
	res.AssetName = binary.Name

	if opts.DryRun {
		fmt.Fprintf(out, "update: verifying %s %s (dry run)\n", rel.TagName, binary.Name)
		expected, err := c.expectedChecksum(ctx, sumsAsset, binary.Name)
		if err != nil {
			return nil, err
		}
		got, size, err := c.downloadAsset(ctx, binary, io.Discard, maxBytes)
		if err != nil {
			return nil, err
		}
		if got != expected {
			return nil, checksumMismatch(binary.Name, expected, got)
		}
		res.SHA256 = got
		fmt.Fprintf(out, "update: %s verified (%d bytes, sha256 %s), nothing written\n", binary.Name, size, got)
		return res, nil
	}

	home, err := opts.homeDir()
	if err != nil {
		return nil, err
	}
	exe, err := resolveExe(opts.ExePath)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(out, "update: installing %s (%s) over %s\n", target.String(), rel.TagName, exe)

	// Serialize updater runs against each other first; the backup/restore lock
	// (gokupper.lock) is only taken for the swap itself.
	ul, err := sysutil.AcquireLock(filepath.Join(home, "state", "update.lock"))
	if err != nil {
		return nil, fmt.Errorf("acquire update lock: %w", err)
	}
	defer ul.Release()

	expected, err := c.expectedChecksum(ctx, sumsAsset, binary.Name)
	if err != nil {
		return nil, err
	}

	newP := exe + ".new"
	prevP := exe + ".prev"
	if err := os.Remove(newP); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("remove stale %s: %w", newP, err)
	}

	f, err := os.OpenFile(newP, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("create %s: %w", newP, err)
	}
	keep := false
	stopSignals := cleanupOnInterrupt(newP)
	defer func() {
		stopSignals()
		if !keep {
			f.Close()
			os.Remove(newP)
		}
	}()

	fmt.Fprintf(out, "update: downloading %s\n", binary.Name)
	body, err := c.openAsset(ctx, binary)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, h), io.LimitReader(body, maxBytes+1))
	body.Close()
	if copyErr != nil {
		return nil, fmt.Errorf("download %s: %w", binary.Name, copyErr)
	}
	if n > maxBytes {
		return nil, fmt.Errorf("%w: %q exceeded %d bytes", ErrAssetTooLarge, binary.Name, maxBytes)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if sum != expected {
		return nil, checksumMismatch(binary.Name, expected, sum)
	}
	if err := f.Chmod(0o755); err != nil {
		return nil, fmt.Errorf("chmod %s: %w", newP, err)
	}
	if err := f.Sync(); err != nil {
		return nil, fmt.Errorf("fsync %s: %w", newP, err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("close %s: %w", newP, err)
	}
	res.SHA256 = sum

	fmt.Fprintf(out, "update: self-checking %s\n", filepath.Base(newP))
	if err := selfCheck(ctx, newP, target); err != nil {
		return nil, err
	}

	// Holding the backup lock means no backup or restore can be running while we
	// swap, so no systemd restart is needed to avoid clobbering an active job.
	bl, err := acquireLockWait(ctx, filepath.Join(home, "state", "gokupper.lock"), opts.WaitLock)
	if err != nil {
		return nil, err
	}
	defer bl.Release()

	if err := swapBinary(exe, newP, prevP); err != nil {
		return nil, err
	}
	keep = true
	res.Updated = true
	res.InstalledPath = exe
	fmt.Fprintf(out, "update: installed %s at %s (rollback copy %s)\n", target.String(), exe, prevP)
	return res, nil
}

// resolveRelease picks the pinned tag or the channel's latest release.
func resolveRelease(ctx context.Context, c *Client, opts Options) (*Release, error) {
	if opts.TargetVersion != "" {
		return c.ByTag(ctx, opts.Repo, opts.TargetVersion)
	}
	return c.Latest(ctx, opts.Repo, opts.Channel, opts.AllowPrerelease)
}

// checksumMismatch builds the tampering error with both digests.
func checksumMismatch(name, want, got string) error {
	return fmt.Errorf("%w: %s expected sha256 %s, got %s", ErrChecksumMismatch, name, want, got)
}

// homeDir defaults to the user's home directory when Home is unset.
func (o Options) homeDir() (string, error) {
	if o.Home != "" {
		return o.Home, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return home, nil
}

// resolveExe returns the absolute, symlink-resolved path of the binary we replace.
func resolveExe(p string) (string, error) {
	if p == "" {
		real, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("locate executable: %w", err)
		}
		p = real
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("resolve executable path: %w", err)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real, nil
	}
	return abs, nil
}

// acquireLockWait takes path, polling every lockPollInterval up to wait.
func acquireLockWait(ctx context.Context, path string, wait time.Duration) (*sysutil.Lock, error) {
	if wait <= 0 {
		l, err := sysutil.AcquireLock(path)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrLockTimeout, err)
		}
		return l, nil
	}
	deadline := time.Now().Add(wait)
	for {
		l, err := sysutil.AcquireLock(path)
		if err == nil {
			return l, nil
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("%w: %s still held after %s (%v)", ErrLockTimeout, path, wait, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(lockPollInterval):
		}
	}
}

// selfCheck runs `<new> version` and requires the exact target version banner.
func selfCheck(parent context.Context, path string, want Version) error {
	ctx, cancel := context.WithTimeout(parent, selfCheckTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "version")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w: %s version: %v", ErrSelfCheckFailed, path, err)
	}
	got := strings.TrimSpace(stdout.String())
	wantLine := "gokupper " + want.String()
	if got != wantLine {
		return fmt.Errorf("%w: %s version printed %q, want %q", ErrSelfCheckFailed, path, got, wantLine)
	}
	return nil
}

// swapBinary keeps the old binary as prevP, then renames newP over exe.
//
// ETXTBSY cannot happen here: we never open exe for writing, we only rename over
// it, and the running process keeps using the unlinked inode. No restart is
// performed because the caller holds gokupper.lock, so no backup or restore is
// running while the binary changes.
func swapBinary(exe, newP, prevP string) error {
	if err := os.Remove(prevP); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale %s: %w", prevP, err)
	}
	if err := linkOrCopy(exe, prevP); err != nil {
		return fmt.Errorf("create rollback copy %s: %w", prevP, err)
	}
	if err := os.Rename(newP, exe); err != nil {
		if _, statErr := os.Stat(exe); statErr != nil {
			// Restore the original path if the rename left it dangling.
			_ = os.Rename(prevP, exe)
		}
		return fmt.Errorf("replace %s: %w", exe, err)
	}
	return fsyncDir(filepath.Dir(exe))
}

// linkOrCopy hardlinks src to dst, falling back to a copy when the filesystem
// does not support hardlinks (EPERM/EXDEV/ENOSYS/ENOTSUP).
func linkOrCopy(src, dst string) error {
	err := os.Link(src, dst)
	if err == nil {
		return fsyncDir(filepath.Dir(dst))
	}
	if !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EXDEV) &&
		!errors.Is(err, syscall.ENOSYS) && !errors.Is(err, syscall.ENOTSUP) {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	if copyErr == nil {
		copyErr = out.Chmod(0o755)
	}
	if copyErr == nil {
		copyErr = out.Sync()
	}
	closeErr := out.Close()
	if copyErr != nil {
		os.Remove(dst)
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	return fsyncDir(filepath.Dir(dst))
}

// fsyncDir flushes a directory entry after a rename.
func fsyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open %s: %w", dir, err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("fsync %s: %w", dir, err)
	}
	return nil
}

// cleanupOnInterrupt removes path if the process is interrupted mid-download and
// then re-raises the signal with default handling. The returned func stops the
// watcher (idempotent).
func cleanupOnInterrupt(path string) func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	done := make(chan struct{})
	var once sync.Once
	go func() {
		select {
		case sig := <-ch:
			os.Remove(path)
			signal.Stop(ch)
			if s, ok := sig.(syscall.Signal); ok {
				signal.Reset(os.Interrupt, syscall.SIGTERM)
				_ = syscall.Kill(os.Getpid(), s)
			}
		case <-done:
		}
	}()
	return func() {
		once.Do(func() {
			signal.Stop(ch)
			close(done)
		})
	}
}
