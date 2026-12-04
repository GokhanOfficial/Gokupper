package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"gokupper/internal/sysutil"
)

const testRepo = "acme/gokupper"

// fakeRelease serves the GitHub release endpoints and the asset downloads.
type fakeRelease struct {
	mu    sync.Mutex
	tag   string
	files map[string][]byte
	sums  []byte
	hits  map[string]int
	auth  []string
	srv   *httptest.Server
}

func newFakeRelease(t *testing.T, tag string, files map[string][]byte, sumsOverride []byte) *fakeRelease {
	t.Helper()
	f := &fakeRelease{tag: tag, files: files, sums: sumsOverride, hits: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	if f.sums == nil {
		var b strings.Builder
		names := make([]string, 0, len(files))
		for n := range files {
			if n != checksumsAssetName {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		for _, n := range names {
			sum := sha256.Sum256(files[n])
			fmt.Fprintf(&b, "%s  %s\n", hex.EncodeToString(sum[:]), n)
		}
		f.sums = []byte(b.String())
	}
	return f
}

func (f *fakeRelease) tagMatches(tag string) bool {
	base := strings.TrimPrefix(f.tag, "v")
	return tag == f.tag || tag == base || tag == "v"+base
}

func (f *fakeRelease) releaseJSON() []byte {
	rel := Release{
		TagName: f.tag,
		Name:    f.tag,
		HTMLURL: "https://github.com/" + testRepo + "/releases/tag/" + f.tag,
	}
	names := make([]string, 0, len(f.files))
	for n := range f.files {
		names = append(names, n)
	}
	if _, ok := f.files[checksumsAssetName]; !ok {
		names = append(names, checksumsAssetName)
	}
	sort.Strings(names)
	for _, n := range names {
		size := int64(len(f.files[n]))
		if n == checksumsAssetName {
			size = int64(len(f.sums))
		}
		rel.Assets = append(rel.Assets, Asset{
			Name:               n,
			Size:               size,
			BrowserDownloadURL: f.srv.URL + "/dl/" + n,
			URL:                f.srv.URL + "/assets/" + n,
		})
	}
	b, err := json.Marshal(rel)
	if err != nil {
		panic(err)
	}
	return b
}

func (f *fakeRelease) handle(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.hits[r.URL.Path]++
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	f.mu.Unlock()

	switch {
	case r.URL.Path == "/repos/"+testRepo+"/releases/latest":
		f.writeRelease(w)
	case r.URL.Path == "/repos/"+testRepo+"/releases":
		io.WriteString(w, "["+string(f.releaseJSON())+"]")
	case strings.HasPrefix(r.URL.Path, "/repos/"+testRepo+"/releases/tags/"):
		tag := strings.TrimPrefix(r.URL.Path, "/repos/"+testRepo+"/releases/tags/")
		if !f.tagMatches(tag) {
			http.NotFound(w, r)
			return
		}
		f.writeRelease(w)
	case strings.HasPrefix(r.URL.Path, "/dl/"):
		name := strings.TrimPrefix(r.URL.Path, "/dl/")
		if name == checksumsAssetName {
			w.Write(f.sums)
			return
		}
		data, ok := f.files[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(data)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeRelease) writeRelease(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Write(f.releaseJSON())
}

func (f *fakeRelease) pathHits(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[path]
}

func (f *fakeRelease) downloadHits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for p, c := range f.hits {
		if strings.HasPrefix(p, "/dl/") {
			n += c
		}
	}
	return n
}

func (f *fakeRelease) totalHits() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.hits {
		n += c
	}
	return n
}

// fakeBinary returns a shell script that prints the gokupper version banner.
func fakeBinary(version string) []byte {
	return []byte("#!/bin/sh\necho \"gokupper " + version + "\"\n")
}

// newInstallDir creates a temp dir holding the "installed" old binary.
func newInstallDir(t *testing.T) (dir, exe string) {
	t.Helper()
	dir = t.TempDir()
	exe = filepath.Join(dir, "gokupper")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\necho \"gokupper 0.0.1\"\n"), 0o755); err != nil {
		t.Fatalf("write old binary: %v", err)
	}
	return dir, exe
}

// releaseWith mirrors the real asset layout for one tag.
func releaseWith(t *testing.T, tag, version string) *fakeRelease {
	t.Helper()
	files := map[string][]byte{
		"gokupper-linux-amd64": fakeBinary(version),
		"gokupper-linux-arm64": fakeBinary(version),
	}
	return newFakeRelease(t, tag, files, nil)
}

func baseOptions(t *testing.T, f *fakeRelease, home, exe string) Options {
	t.Helper()
	return Options{
		Repo:           testRepo,
		CurrentVersion: "1.0.0",
		Home:           home,
		ExePath:        exe,
		GOOS:           "linux",
		GOARCH:         "amd64",
		Client:         testClient(t, f.srv.URL),
		Out:            io.Discard,
	}
}

func TestRunHappyPath(t *testing.T) {
	f := releaseWith(t, "v9.9.9", "9.9.9")
	home, exe := newInstallDir(t)
	opts := baseOptions(t, f, home, exe)

	res, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Updated || !res.UpdateAvailable {
		t.Fatalf("result = %+v, want Updated and UpdateAvailable", res)
	}
	if res.LatestVersion != "9.9.9" || res.TagName != "v9.9.9" || res.AssetName != "gokupper-linux-amd64" {
		t.Fatalf("result = %+v", res)
	}
	wantSum := sha256.Sum256(fakeBinary("9.9.9"))
	if res.SHA256 != hex.EncodeToString(wantSum[:]) {
		t.Errorf("SHA256 = %q, want %x", res.SHA256, wantSum)
	}
	if res.InstalledPath != exe {
		t.Errorf("InstalledPath = %q, want %q", res.InstalledPath, exe)
	}

	got, err := os.ReadFile(exe)
	if err != nil {
		t.Fatalf("read new binary: %v", err)
	}
	if string(got) != string(fakeBinary("9.9.9")) {
		t.Errorf("installed binary content = %q", got)
	}
	st, err := os.Stat(exe)
	if err != nil {
		t.Fatalf("stat exe: %v", err)
	}
	if st.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v, want 0755", st.Mode().Perm())
	}
	prev, err := os.ReadFile(exe + ".prev")
	if err != nil {
		t.Fatalf("read rollback copy: %v", err)
	}
	if !strings.Contains(string(prev), "gokupper 0.0.1") {
		t.Errorf("rollback copy = %q, want the old binary", prev)
	}
	if _, err := os.Stat(exe + ".new"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(".new should be gone, stat err = %v", err)
	}
	for _, name := range []string{"update.lock", "gokupper.lock"} {
		if _, err := os.Stat(filepath.Join(home, "state", name)); err != nil {
			t.Errorf("state/%s missing: %v", name, err)
		}
	}
}

func TestRunSelfCheckRejectsWrongVersion(t *testing.T) {
	// The release claims 9.9.9 but the binary reports an older version.
	files := map[string][]byte{"gokupper-linux-amd64": fakeBinary("1.0.0")}
	f := newFakeRelease(t, "v9.9.9", files, nil)
	home, exe := newInstallDir(t)

	before, _ := os.ReadFile(exe)
	_, err := Run(context.Background(), baseOptions(t, f, home, exe))
	if !errors.Is(err, ErrSelfCheckFailed) {
		t.Fatalf("error = %v, want ErrSelfCheckFailed", err)
	}
	after, _ := os.ReadFile(exe)
	if string(before) != string(after) {
		t.Error("exe was replaced despite a failed self-check")
	}
	if _, err := os.Stat(exe + ".new"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(".new not cleaned up, stat err = %v", err)
	}
}

func TestRunRejectsTamperedChecksum(t *testing.T) {
	files := map[string][]byte{"gokupper-linux-amd64": fakeBinary("9.9.9")}
	bad := []byte(strings.Repeat("0", 64) + "  gokupper-linux-amd64\n")
	f := newFakeRelease(t, "v9.9.9", files, bad)
	home, exe := newInstallDir(t)

	before, _ := os.ReadFile(exe)
	_, err := Run(context.Background(), baseOptions(t, f, home, exe))
	if !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("error = %v, want ErrChecksumMismatch", err)
	}
	after, _ := os.ReadFile(exe)
	if string(before) != string(after) {
		t.Error("exe was replaced despite a checksum mismatch")
	}
	if _, err := os.Stat(exe + ".new"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(".new not cleaned up, stat err = %v", err)
	}
	if _, err := os.Stat(exe + ".prev"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(".prev should not exist after a failed install, stat err = %v", err)
	}
}

func TestRunMissingChecksumEntry(t *testing.T) {
	files := map[string][]byte{"gokupper-linux-amd64": fakeBinary("9.9.9")}
	sums := []byte(strings.Repeat("a", 64) + "  gokupper-linux-arm64\n")
	f := newFakeRelease(t, "v9.9.9", files, sums)
	home, exe := newInstallDir(t)
	if _, err := Run(context.Background(), baseOptions(t, f, home, exe)); !errors.Is(err, ErrChecksumEntry) {
		t.Fatalf("error = %v, want ErrChecksumEntry", err)
	}
}

func TestRunDevBuildRefusedAndForced(t *testing.T) {
	f := releaseWith(t, "v9.9.9", "9.9.9")
	home, exe := newInstallDir(t)

	opts := baseOptions(t, f, home, exe)
	opts.CurrentVersion = "dev-abc123"
	res, err := Run(context.Background(), opts)
	if !errors.Is(err, ErrDevBuild) {
		t.Fatalf("error = %v, want ErrDevBuild", err)
	}
	if res == nil || !res.UpdateAvailable || res.LatestVersion != "9.9.9" {
		t.Fatalf("result = %+v, want UpdateAvailable for 9.9.9", res)
	}
	if hits := f.downloadHits(); hits != 0 {
		t.Errorf("dev build refusal downloaded %d assets, want 0", hits)
	}

	opts.Force = true
	res, err = Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("forced Run: %v", err)
	}
	if !res.Updated {
		t.Fatalf("forced result = %+v, want Updated", res)
	}
	got, _ := os.ReadFile(exe)
	if string(got) != string(fakeBinary("9.9.9")) {
		t.Errorf("installed binary = %q", got)
	}
}

func TestRunDevBuildCheckOnly(t *testing.T) {
	f := releaseWith(t, "v9.9.9", "9.9.9")
	home, exe := newInstallDir(t)
	opts := baseOptions(t, f, home, exe)
	opts.CurrentVersion = "1.0.1-2-ge94453a"
	opts.CheckOnly = true

	res, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("check-only dev build: %v", err)
	}
	if !res.UpdateAvailable || res.Updated {
		t.Fatalf("result = %+v, want UpdateAvailable only", res)
	}
}

func TestRunDowngradeRules(t *testing.T) {
	f := releaseWith(t, "v1.0.0", "1.0.0")
	home, exe := newInstallDir(t)

	opts := baseOptions(t, f, home, exe)
	opts.CurrentVersion = "2.0.0"
	_, err := Run(context.Background(), opts)
	if !errors.Is(err, ErrDowngrade) {
		t.Fatalf("error = %v, want ErrDowngrade", err)
	}
	if !strings.Contains(err.Error(), "2.0.0") || !strings.Contains(err.Error(), "1.0.0") {
		t.Errorf("downgrade error %q should name both versions", err)
	}

	// An explicit pinned version is the user's choice.
	opts.TargetVersion = "1.0.0"
	res, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("pinned downgrade Run: %v", err)
	}
	if !res.Updated || res.LatestVersion != "1.0.0" {
		t.Fatalf("pinned result = %+v", res)
	}

	// --force overrides the implicit downgrade refusal too.
	home2, exe2 := newInstallDir(t)
	opts2 := baseOptions(t, f, home2, exe2)
	opts2.CurrentVersion = "2.0.0"
	opts2.Force = true
	if _, err := Run(context.Background(), opts2); err != nil {
		t.Fatalf("forced downgrade Run: %v", err)
	}
}

func TestRunEqualVersionIsNoop(t *testing.T) {
	f := releaseWith(t, "v9.9.9", "9.9.9")
	home, exe := newInstallDir(t)
	opts := baseOptions(t, f, home, exe)
	opts.CurrentVersion = "9.9.9"

	before, _ := os.ReadFile(exe)
	res, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.UpdateAvailable || res.Updated {
		t.Fatalf("result = %+v, want no update", res)
	}
	if hits := f.downloadHits(); hits != 0 {
		t.Errorf("equal version downloaded %d assets, want 0", hits)
	}
	if f.pathHits("/repos/"+testRepo+"/releases/latest") != 1 {
		t.Errorf("latest was not resolved exactly once")
	}
	after, _ := os.ReadFile(exe)
	if string(before) != string(after) {
		t.Error("exe changed on an equal-version run")
	}

	// --force reinstalls the same version.
	opts.Force = true
	res, err = Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("forced Run: %v", err)
	}
	if !res.Updated {
		t.Fatalf("forced result = %+v, want Updated", res)
	}
}

func TestRunLockContention(t *testing.T) {
	f := releaseWith(t, "v9.9.9", "9.9.9")
	home, exe := newInstallDir(t)
	opts := baseOptions(t, f, home, exe)

	held, err := sysutil.AcquireLock(filepath.Join(home, "state", "gokupper.lock"))
	if err != nil {
		t.Fatalf("acquire lock: %v", err)
	}
	before, _ := os.ReadFile(exe)
	if _, err := Run(context.Background(), opts); !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("error = %v, want ErrLockTimeout", err)
	}
	after, _ := os.ReadFile(exe)
	if string(before) != string(after) {
		t.Error("exe changed while the backup lock was held")
	}
	if _, err := os.Stat(exe + ".new"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf(".new not cleaned up, stat err = %v", err)
	}

	held.Release()
	res, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run after release: %v", err)
	}
	if !res.Updated {
		t.Fatalf("result = %+v, want Updated", res)
	}
}

func TestRunWaitLockPollsUntilReleased(t *testing.T) {
	f := releaseWith(t, "v9.9.9", "9.9.9")
	home, exe := newInstallDir(t)
	opts := baseOptions(t, f, home, exe)
	opts.WaitLock = 5 * time.Second

	held, err := sysutil.AcquireLock(filepath.Join(home, "state", "gokupper.lock"))
	if err != nil {
		t.Fatalf("acquire lock: %v", err)
	}
	released := make(chan struct{})
	go func() {
		time.Sleep(350 * time.Millisecond)
		held.Release()
		close(released)
	}()

	start := time.Now()
	res, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run with WaitLock: %v", err)
	}
	<-released
	if !res.Updated {
		t.Fatalf("result = %+v, want Updated", res)
	}
	if elapsed := time.Since(start); elapsed < 300*time.Millisecond {
		t.Errorf("Run returned after %s, expected it to wait for the lock", elapsed)
	}
}

func TestRunWaitLockTimesOut(t *testing.T) {
	f := releaseWith(t, "v9.9.9", "9.9.9")
	home, exe := newInstallDir(t)
	opts := baseOptions(t, f, home, exe)
	opts.WaitLock = 200 * time.Millisecond

	held, err := sysutil.AcquireLock(filepath.Join(home, "state", "gokupper.lock"))
	if err != nil {
		t.Fatalf("acquire lock: %v", err)
	}
	defer held.Release()
	if _, err := Run(context.Background(), opts); !errors.Is(err, ErrLockTimeout) {
		t.Fatalf("error = %v, want ErrLockTimeout", err)
	}
}

func TestRunCleansStaleNewFile(t *testing.T) {
	f := releaseWith(t, "v9.9.9", "9.9.9")
	home, exe := newInstallDir(t)
	if err := os.WriteFile(exe+".new", []byte("junk from a crashed run"), 0o600); err != nil {
		t.Fatalf("seed .new: %v", err)
	}
	res, err := Run(context.Background(), baseOptions(t, f, home, exe))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Updated {
		t.Fatalf("result = %+v, want Updated", res)
	}
	got, _ := os.ReadFile(exe)
	if string(got) != string(fakeBinary("9.9.9")) {
		t.Errorf("installed binary = %q", got)
	}
}

func TestRunReplacesStalePrev(t *testing.T) {
	f := releaseWith(t, "v9.9.9", "9.9.9")
	home, exe := newInstallDir(t)
	if err := os.WriteFile(exe+".prev", []byte("older rollback"), 0o755); err != nil {
		t.Fatalf("seed .prev: %v", err)
	}
	if _, err := Run(context.Background(), baseOptions(t, f, home, exe)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	prev, _ := os.ReadFile(exe + ".prev")
	if strings.Contains(string(prev), "older rollback") {
		t.Errorf("stale .prev was not replaced: %q", prev)
	}
	if !strings.Contains(string(prev), "gokupper 0.0.1") {
		t.Errorf("rollback copy = %q, want the replaced binary", prev)
	}
}

func TestRunCheckOnlyWritesNothing(t *testing.T) {
	f := releaseWith(t, "v9.9.9", "9.9.9")
	home, exe := newInstallDir(t)
	opts := baseOptions(t, f, home, exe)
	opts.CheckOnly = true

	res, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.UpdateAvailable || res.Updated || res.LatestVersion != "9.9.9" {
		t.Fatalf("result = %+v", res)
	}
	if _, err := os.Stat(filepath.Join(home, "state")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("check-only created state dir, stat err = %v", err)
	}
	if hits := f.downloadHits(); hits != 0 {
		t.Errorf("check-only downloaded %d assets, want 0", hits)
	}
	if _, err := os.Stat(exe + ".prev"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("check-only created a rollback copy")
	}
}

func TestRunDryRunVerifiesButWritesNothing(t *testing.T) {
	f := releaseWith(t, "v9.9.9", "9.9.9")
	home, exe := newInstallDir(t)
	opts := baseOptions(t, f, home, exe)
	opts.DryRun = true

	before, _ := os.ReadFile(exe)
	res, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.DryRun || res.Updated {
		t.Fatalf("result = %+v, want DryRun without Updated", res)
	}
	wantSum := sha256.Sum256(fakeBinary("9.9.9"))
	if res.SHA256 != hex.EncodeToString(wantSum[:]) {
		t.Errorf("SHA256 = %q, want %x", res.SHA256, wantSum)
	}
	if _, err := os.Stat(filepath.Join(home, "state")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dry-run created state dir, stat err = %v", err)
	}
	after, err := os.ReadFile(exe)
	if err != nil {
		t.Fatalf("read exe: %v", err)
	}
	if string(after) != string(before) {
		t.Error("exe changed during dry-run")
	}
	for _, suffix := range []string{".new", ".prev"} {
		if _, err := os.Stat(exe + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("dry-run created %s, stat err = %v", exe+suffix, err)
		}
	}
	if f.downloadHits() == 0 {
		t.Error("dry-run did not download the asset for verification")
	}
}

func TestRunRejectsUnsupportedTargets(t *testing.T) {
	f := releaseWith(t, "v9.9.9", "9.9.9")

	for _, tc := range []struct {
		name string
		mod  func(*Options)
		want error
	}{
		{"darwin", func(o *Options) { o.GOOS = "darwin" }, ErrUnsupportedPlatform},
		{"riscv64", func(o *Options) { o.GOARCH = "riscv64" }, ErrUnsupportedPlatform},
		{"bad channel", func(o *Options) { o.Channel = "beta" }, ErrInvalidChannel},
		{"bad repo", func(o *Options) { o.Repo = "acme" }, ErrInvalidRepo},
	} {
		home, exe := newInstallDir(t)
		opts := baseOptions(t, f, home, exe)
		tc.mod(&opts)
		if _, err := Run(context.Background(), opts); !errors.Is(err, tc.want) {
			t.Errorf("%s: error = %v, want %v", tc.name, err, tc.want)
		}
	}
}

func TestRunArm64AssetSelected(t *testing.T) {
	f := releaseWith(t, "v9.9.9", "9.9.9")
	home, exe := newInstallDir(t)
	opts := baseOptions(t, f, home, exe)
	opts.GOARCH = "arm64"

	res, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.AssetName != "gokupper-linux-arm64" {
		t.Fatalf("AssetName = %q, want gokupper-linux-arm64", res.AssetName)
	}
}

func TestRunPrereleaseChannel(t *testing.T) {
	f := releaseWith(t, "v9.9.9-rc.1", "9.9.9-rc.1")
	home, exe := newInstallDir(t)
	opts := baseOptions(t, f, home, exe)
	opts.Channel = "prerelease"

	res, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Updated || res.LatestVersion != "9.9.9-rc.1" {
		t.Fatalf("result = %+v", res)
	}
	if f.pathHits("/repos/"+testRepo+"/releases") != 1 {
		t.Errorf("prerelease channel did not use the release list")
	}
}

func TestRunInjectsTokenOnlyOnAPIRequests(t *testing.T) {
	f := releaseWith(t, "v9.9.9", "9.9.9")
	home, exe := newInstallDir(t)
	opts := baseOptions(t, f, home, exe)
	opts.Client.Token = "s3cret-token"

	res, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Updated {
		t.Fatalf("result = %+v, want Updated", res)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	apiAuth := f.auth[0]
	if apiAuth != "Bearer s3cret-token" {
		t.Errorf("API request Authorization = %q, want Bearer s3cret-token", apiAuth)
	}
	for i, a := range f.auth {
		if a != "Bearer s3cret-token" {
			t.Errorf("request %d lost the Authorization header", i)
		}
	}
}
