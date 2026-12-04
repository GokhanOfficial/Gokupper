package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// sourceIDs returns the discovered sources of a world as kind -> ids.
func sourceIDs(t *testing.T, w *world) map[string][]string {
	t.Helper()
	out, err := w.run("discover", "--json", "--no-probe")
	if err != nil {
		t.Fatalf("discover failed: %v\n%s", err, out)
	}
	var inv struct {
		Sources []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"sources"`
	}
	if err := json.Unmarshal([]byte(out), &inv); err != nil {
		t.Fatalf("discover --json: %v\n%s", err, out)
	}
	ids := map[string][]string{}
	for _, s := range inv.Sources {
		ids[s.Kind] = append(ids[s.Kind], s.ID+"|"+s.Name)
	}
	return ids
}

// TestPartialSetRoundTrip covers GK-01 end to end: a `backup --source` partial set must show up in
// `list`, verify with `verify --set` and restore with `restore --set`. Before the fix it was
// invisible to every consumer, so a single-source backup was effectively unrestorable.
func TestPartialSetRoundTrip(t *testing.T) {
	w := newWorld(t)
	var want string
	for _, entry := range sourceIDs(t, w)["project"] {
		id, name, _ := strings.Cut(entry, "|")
		if strings.Contains(name, "beta") {
			want = id
		}
	}
	if want == "" {
		t.Fatal("no project source named beta found")
	}
	out, err := w.run("backup", "--source", want)
	if err != nil {
		t.Fatalf("backup --source failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "partial=true") {
		t.Fatalf("backup --source did not report a partial set:\n%s", out)
	}
	partials, err := filepath.Glob(filepath.Join(w.remote, "gokupper", "partial", "*"))
	if err != nil || len(partials) != 1 {
		t.Fatalf("expected exactly one partial set on the remote, got %v (%v)", partials, err)
	}
	partialID := filepath.Base(partials[0])
	if _, err := os.Stat(filepath.Join(w.remote, "gokupper", "latest.json")); !os.IsNotExist(err) {
		t.Fatalf("a partial set must not publish latest.json: %v", err)
	}

	out, err = w.run("list")
	if err != nil {
		t.Fatalf("list failed: %v\n%s", err, out)
	}
	var listed bool
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, partialID) && strings.Contains(line, "[partial]") {
			listed = true
		}
	}
	if !listed {
		t.Fatalf("list does not show the partial set %s:\n%s", partialID, out)
	}

	if out, err := w.run("verify", "--set", partialID); err != nil {
		t.Fatalf("verify --set %s failed: %v\n%s", partialID, err, out)
	}

	root := filepath.Join(w.root, "partial-restore")
	if out, err := w.run("restore", "--set", partialID, "--files-only", "--yes", "--root", root); err != nil {
		t.Fatalf("restore --set %s failed: %v\n%s", partialID, err, out)
	}
	got, err := os.ReadFile(filepath.Join(root, w.data, "projects", "beta", "b.txt"))
	if err != nil || string(got) != "beta" {
		t.Fatalf("partial restore did not restore the file: %q %v", got, err)
	}
}

// TestRestoreExplicitPathOverridesConfig covers GK-13: an explicit --path must win over
// rclone.path in config.json, otherwise an operator restoring from an alternative repository
// silently reads the configured one instead.
func TestRestoreExplicitPathOverridesConfig(t *testing.T) {
	w := newWorld(t)
	if out, err := w.run("backup"); err != nil {
		t.Fatalf("backup failed: %v\n%s", err, out)
	}
	// Point config.json at an empty repository so the configured path cannot satisfy the restore.
	decoy := filepath.Join(w.root, "decoy", "gokupper")
	if err := os.MkdirAll(filepath.Join(decoy, "sets"), 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(w.home, "config.json")
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["rclone"].(map[string]any)["path"] = decoy
	raw, err = json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := w.run("restore", "--path", filepath.Join(w.remote, "gokupper"), "--files-only", "--dry-run")
	if err != nil {
		t.Fatalf("restore --path failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "RESTORE PLAN") {
		t.Fatalf("restore --path did not plan from the explicit repository:\n%s", out)
	}
	if out, err := w.run("restore", "--files-only", "--dry-run"); err == nil {
		t.Fatalf("without --path the empty decoy repository must not resolve a set:\n%s", out)
	}
}

// TestApplyConfigManagesUpdateTimerDropIn covers the systemd drop-ins written by `apply-config`:
// schedule.conf for the backup timer always, and the updater drop-in only when update.enabled.
func TestApplyConfigManagesUpdateTimerDropIn(t *testing.T) {
	writeConfig := func(t *testing.T, w *world, update map[string]any) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(w.home, "config.json"))
		if err != nil {
			t.Fatal(err)
		}
		var cfg map[string]any
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatal(err)
		}
		cfg["schedule"] = map[string]any{"on_calendar": "*-*-* 03:30:00"}
		cfg["update"] = update
		raw, err = json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(w.home, "config.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("enabled writes both drop-ins", func(t *testing.T) {
		w := newWorld(t)
		dir := t.TempDir()
		t.Setenv("GOKUPPER_SYSTEMD_DIR", dir)
		writeConfig(t, w, map[string]any{"enabled": true, "repo": "o/r", "on_calendar": "*-*-* 05:15:00"})
		out, err := w.run("apply-config")
		if err != nil {
			t.Fatalf("apply-config failed: %v\n%s", err, out)
		}
		for _, tc := range []struct{ path, want string }{
			{filepath.Join(dir, "gokupper.timer.d", "schedule.conf"), "[Timer]\nOnCalendar=\nOnCalendar=*-*-* 03:30:00\n"},
			{filepath.Join(dir, "gokupper-update.timer.d", "schedule.conf"), "[Timer]\nOnCalendar=\nOnCalendar=*-*-* 05:15:00\n"},
		} {
			got, err := os.ReadFile(tc.path)
			if err != nil {
				t.Fatalf("%s: %v\n%s", tc.path, err, out)
			}
			if string(got) != tc.want {
				t.Fatalf("%s = %q, want %q", tc.path, got, tc.want)
			}
		}
	})
	t.Run("default update calendar", func(t *testing.T) {
		w := newWorld(t)
		dir := t.TempDir()
		t.Setenv("GOKUPPER_SYSTEMD_DIR", dir)
		writeConfig(t, w, map[string]any{"enabled": true, "repo": "o/r"})
		if out, err := w.run("apply-config"); err != nil {
			t.Fatalf("apply-config failed: %v\n%s", err, out)
		}
		got, err := os.ReadFile(filepath.Join(dir, "gokupper-update.timer.d", "schedule.conf"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(got), "OnCalendar=*-*-* 04:30:00") {
			t.Fatalf("default update calendar missing: %q", got)
		}
	})
	t.Run("disabled skips the update drop-in", func(t *testing.T) {
		w := newWorld(t)
		dir := t.TempDir()
		t.Setenv("GOKUPPER_SYSTEMD_DIR", dir)
		writeConfig(t, w, map[string]any{"enabled": false, "repo": "o/r"})
		if out, err := w.run("apply-config"); err != nil {
			t.Fatalf("apply-config failed: %v\n%s", err, out)
		}
		if _, err := os.Stat(filepath.Join(dir, "gokupper.timer.d", "schedule.conf")); err != nil {
			t.Fatalf("backup timer drop-in missing: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "gokupper-update.timer.d")); !os.IsNotExist(err) {
			t.Fatalf("update timer drop-in written while update.enabled=false: %v", err)
		}
	})
}
