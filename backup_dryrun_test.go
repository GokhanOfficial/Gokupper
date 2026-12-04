package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestBackupDryRunDoesNotModifyLocalState(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "fresh home"
		if existing {
			name = "existing state"
		}
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			configPath := filepath.Join(w.home, "config.json")
			if err := os.Chmod(configPath, 0o640); err != nil {
				t.Fatal(err)
			}
			wantHome := []string{"config.json"}
			var sentinel string
			if existing {
				for _, name := range []string{"logs", "state", "tmp"} {
					if err := os.Mkdir(filepath.Join(w.home, name), 0o755); err != nil {
						t.Fatal(err)
					}
					wantHome = append(wantHome, name)
				}
				if err := os.Chmod(filepath.Join(w.home, "tmp"), 0o755); err != nil {
					t.Fatal(err)
				}
				sentinel = filepath.Join(w.home, "logs", "gokupper.log")
				if err := os.WriteFile(sentinel, []byte("existing log\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if out, err := w.run("backup", "--dry-run"); err != nil || !strings.Contains(out, "DRY RUN") {
				t.Fatalf("dry run failed: %v\n%s", err, out)
			}
			entries, err := os.ReadDir(w.home)
			if err != nil {
				t.Fatal(err)
			}
			var gotHome []string
			for _, entry := range entries {
				gotHome = append(gotHome, entry.Name())
			}
			if !slices.Equal(gotHome, wantHome) {
				t.Fatalf("dry run changed home entries: got %v, want %v", gotHome, wantHome)
			}
			assertMode := func(path string, want os.FileMode) {
				t.Helper()
				st, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if got := st.Mode().Perm(); got != want {
					t.Fatalf("dry run changed %s permissions to %o, want %o", path, got, want)
				}
			}
			assertMode(configPath, 0o640)
			if existing {
				assertMode(filepath.Join(w.home, "tmp"), 0o755)
				if data, err := os.ReadFile(sentinel); err != nil || string(data) != "existing log\n" {
					t.Fatalf("dry run changed existing log: %q, %v", data, err)
				}
				if entries, err := os.ReadDir(filepath.Join(w.home, "state")); err != nil || len(entries) != 0 {
					t.Fatalf("dry run wrote local state: %v, %v", entries, err)
				}
			}
		})
	}
}

// TestReadOnlyCommandsDoNotModifyLocalState checks the GK-07 contract: every command that only
// inspects a repository must leave a fresh home byte-identical, so an operator can run `doctor`,
// `list` or a dry-run restore on a read-only or freshly mounted installation.
func TestReadOnlyCommandsDoNotModifyLocalState(t *testing.T) {
	w := newWorld(t)
	// Seed a complete set in a separate home, then point a pristine home at the same remote.
	if out, err := w.run("backup"); err != nil {
		t.Fatalf("seed backup failed: %v\n%s", err, out)
	}
	home := filepath.Join(w.root, "readonly-home")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	seedCfg, err := os.ReadFile(filepath.Join(w.home, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(home, "config.json")
	if err := os.WriteFile(configPath, seedCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(configPath, 0o640); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		cmd := exec.Command(bin, args...)
		cmd.Env = append(os.Environ(), "GOKUPPER_HOME="+home)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		err := cmd.Run()
		return out.String(), err
	}
	// latest set ID, needed by the dry-run restore assertions
	var latest struct {
		SetID string `json:"set_id"`
	}
	raw, err := os.ReadFile(w.remote + "/gokupper/latest.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &latest); err != nil || latest.SetID == "" {
		t.Fatalf("latest.json unusable: %v %q", err, raw)
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"restore", []string{"restore", "--dry-run", "--files-only"}},
		{"restore-set", []string{"restore", "--set", latest.SetID, "--dry-run", "--files-only"}},
		{"list", []string{"list"}},
		{"doctor", []string{"doctor"}},
		{"verify-quick", []string{"verify", "--quick"}},
		{"retention", []string{"retention", "--dry-run"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := run(tc.args...)
			if err != nil {
				t.Fatalf("%v failed: %v\n%s", tc.args, err, out)
			}
			entries, err := os.ReadDir(home)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, e := range entries {
				got = append(got, e.Name())
			}
			if !slices.Equal(got, []string{"config.json"}) {
				t.Fatalf("%v created local state: %v", tc.args, got)
			}
			st, err := os.Stat(configPath)
			if err != nil {
				t.Fatal(err)
			}
			if mode := st.Mode().Perm(); mode != 0o640 {
				t.Fatalf("%v changed config.json permissions to %o, want 0640", tc.args, mode)
			}
			for _, dir := range []string{"state", "logs", "tmp"} {
				if _, err := os.Stat(filepath.Join(home, dir)); !os.IsNotExist(err) {
					t.Fatalf("%v created %s/ (%v)", tc.args, dir, err)
				}
			}
		})
	}
}
