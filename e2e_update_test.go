package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// buildVersion compiles this package with main.version pinned, so the binaries under test report
// a real semver and the updater can compare them.
func buildVersion(t *testing.T, dir, v string) string {
	t.Helper()
	out := filepath.Join(dir, "gokupper-"+v)
	cmd := exec.Command("go", "build", "-ldflags", "-X main.version="+v, "-o", out, ".")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", v, err, b)
	}
	return out
}

// runExe runs exe with extra environment and returns its combined output and exit code.
func runExe(t *testing.T, exe string, env []string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(exe, args...)
	cmd.Env = append(os.Environ(), env...)
	// A pipe, not a terminal: prompts must stay off in every test invocation.
	cmd.Stdin = bytes.NewReader(nil)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if err == nil {
		return out.String(), 0
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("%s %v: %v\n%s", exe, args, err, out.String())
	}
	return out.String(), ee.ExitCode()
}

func TestSelfUpdateEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go missing")
	}
	dir := t.TempDir()
	oldExe := buildVersion(t, dir, "1.0.0")
	newExe := buildVersion(t, dir, "1.1.0")
	newBin, err := os.ReadFile(newExe)
	if err != nil {
		t.Fatal(err)
	}
	assetName := "gokupper-linux-" + runtime.GOARCH
	sum := sha256.Sum256(newBin)
	sums := hex.EncodeToString(sum[:]) + "  " + assetName + "\n"

	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/r/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		// The download URLs are built from the incoming Host so the handler never touches the
		// server handle (which the test goroutine assigns after the server starts).
		base := "http://" + r.Host + "/assets/"
		rel := map[string]any{
			"tag_name": "v1.1.0", "name": "v1.1.0", "draft": false, "prerelease": false,
			"assets": []map[string]any{
				{"name": assetName, "size": len(newBin), "browser_download_url": base + assetName},
				{"name": "SHA256SUMS", "size": len(sums), "browser_download_url": base + "SHA256SUMS"},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(rel); err != nil {
			t.Errorf("encode release: %v", err)
		}
	})
	mux.HandleFunc("/assets/", func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case assetName:
			w.Write(newBin)
		case "SHA256SUMS":
			fmt.Fprint(w, sums)
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	home := filepath.Join(dir, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	env := []string{"GOKUPPER_UPDATE_API_BASE=" + srv.URL, "GOKUPPER_HOME=" + home, "GITHUB_TOKEN="}

	// 1. --check reports the newer release and exits 3, writing nothing.
	out, code := runExe(t, oldExe, env, "update", "--check", "--repo", "o/r")
	if code != 3 {
		t.Fatalf("update --check exit = %d, want 3\n%s", code, out)
	}
	if !strings.Contains(out, "1.1.0") || !strings.Contains(out, "update available") {
		t.Fatalf("update --check output missing the new version:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(home, "state")); !os.IsNotExist(err) {
		t.Fatalf("update --check created state/: %v", err)
	}

	// 2. --dry-run verifies the checksum, leaves the binary and the home untouched.
	out, code = runExe(t, oldExe, env, "update", "--dry-run", "--repo", "o/r")
	if code != 0 {
		t.Fatalf("update --dry-run exit = %d, want 0\n%s", code, out)
	}
	if !strings.Contains(out, hex.EncodeToString(sum[:])) {
		t.Fatalf("update --dry-run did not report the verified sha256:\n%s", out)
	}
	if v, _ := runExe(t, oldExe, env, "version"); !strings.Contains(v, "gokupper 1.0.0") {
		t.Fatalf("update --dry-run replaced the binary: %q", v)
	}
	if _, err := os.Stat(filepath.Join(home, "state")); !os.IsNotExist(err) {
		t.Fatalf("update --dry-run created state/: %v", err)
	}

	// 3. --yes installs 1.1.0 and keeps 1.0.0 as the rollback copy.
	out, code = runExe(t, oldExe, env, "update", "--yes", "--repo", "o/r")
	if code != 0 {
		t.Fatalf("update --yes exit = %d, want 0\n%s", code, out)
	}
	if !strings.Contains(out, "updated gokupper 1.0.0 -> 1.1.0") {
		t.Fatalf("update --yes did not report the install:\n%s", out)
	}
	if v, _ := runExe(t, oldExe, env, "version"); !strings.Contains(v, "gokupper 1.1.0") {
		t.Fatalf("installed binary reports %q, want gokupper 1.1.0", v)
	}
	if v, _ := runExe(t, oldExe+".prev", env, "version"); !strings.Contains(v, "gokupper 1.0.0") {
		t.Fatalf("rollback copy reports %q, want gokupper 1.0.0", v)
	}

	// 4. The updated binary considers itself current and exits 0.
	out, code = runExe(t, oldExe, env, "update", "--check", "--repo", "o/r")
	if code != 0 {
		t.Fatalf("update --check after install exit = %d, want 0\n%s", code, out)
	}
	if !strings.Contains(out, "up to date") {
		t.Fatalf("update --check after install did not report up to date:\n%s", out)
	}
}

// TestUpdateRefusesUnattendedInstallWithoutYes covers the non-interactive safety gate: a cron or
// systemd unit must not silently replace the binary, and nothing may be written before --yes.
func TestUpdateRefusesUnattendedInstallWithoutYes(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go missing")
	}
	dir := t.TempDir()
	exe := buildVersion(t, dir, "1.0.0")
	home := filepath.Join(dir, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	// No server is served: the refusal must happen before any request is made.
	out, code := runExe(t, exe, []string{"GOKUPPER_HOME=" + home, "GOKUPPER_UPDATE_API_BASE="}, "update", "--repo", "o/r")
	if code != 1 {
		t.Fatalf("unattended update exit = %d, want 1\n%s", code, out)
	}
	if !strings.Contains(out, "refusing unattended update without --yes") {
		t.Fatalf("unattended update did not refuse:\n%s", out)
	}
	if v, _ := runExe(t, exe, nil, "version"); !strings.Contains(v, "gokupper 1.0.0") {
		t.Fatalf("binary changed: %q", v)
	}
	if ents, err := os.ReadDir(home); err != nil || len(ents) != 0 {
		t.Fatalf("refused update wrote to home: %v %v", ents, err)
	}
}

// TestUpdateRejectsBadRepoAndChannel keeps the CLI validation ahead of any network call.
func TestUpdateRejectsBadRepoAndChannel(t *testing.T) {
	dir := t.TempDir()
	exe := buildVersion(t, dir, "1.0.0")
	home := filepath.Join(dir, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	env := []string{"GOKUPPER_HOME=" + home}
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"repo", []string{"update", "--check", "--repo", "../evil"}, "invalid repository"},
		{"repo-shape", []string{"update", "--check", "--repo", "noslash"}, "invalid repository"},
		{"channel", []string{"update", "--check", "--repo", "o/r", "--channel", "nightly"}, "invalid --channel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, code := runExe(t, exe, env, tc.args...)
			if code != 1 || !strings.Contains(out, tc.want) {
				t.Fatalf("%v: exit %d, want 1 with %q\n%s", tc.args, code, tc.want, out)
			}
		})
	}
}

// TestUpdateRejectsNonLoopbackAPIBASE locks the test hook down: GOKUPPER_UPDATE_API_BASE exists
// only for a local httptest server, so a rogue value in production must be refused before any
// request is made (and before GITHUB_TOKEN could be sent anywhere).
func TestUpdateRejectsNonLoopbackAPIBASE(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go missing")
	}
	dir := t.TempDir()
	exe := buildVersion(t, dir, "1.0.0")
	home := filepath.Join(dir, "home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		base string
		host string
	}{
		{name: "public host", base: "https://evil.example.com", host: "evil.example.com"},
		{name: "private address", base: "http://10.0.0.1:8080", host: "10.0.0.1"},
		{name: "lookalike name", base: "https://localhost.evil.example.com", host: "localhost.evil.example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := []string{"GOKUPPER_HOME=" + home, "GOKUPPER_UPDATE_API_BASE=" + tc.base, "GITHUB_TOKEN=secret-token"}
			out, code := runExe(t, exe, env, "update", "--check", "--repo", "o/r")
			if code != 1 {
				t.Fatalf("exit = %d, want 1\n%s", code, out)
			}
			if !strings.Contains(out, "refusing non-loopback host") || !strings.Contains(out, tc.host) {
				t.Fatalf("non-loopback api base was not rejected with the host name:\n%s", out)
			}
			if strings.Contains(out, "secret-token") {
				t.Fatalf("the token leaked into the error output:\n%s", out)
			}
			if ents, err := os.ReadDir(home); err != nil || len(ents) != 0 {
				t.Fatalf("rejected update wrote to home: %v %v", ents, err)
			}
			if v, _ := runExe(t, exe, nil, "version"); !strings.Contains(v, "gokupper 1.0.0") {
				t.Fatalf("binary changed: %q", v)
			}
		})
	}
}
