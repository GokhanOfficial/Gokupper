package main

import (
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDockerBackupOfLocalImagesAndBindVolumes backs up what only a real daemon can show: an image
// that was built here, and a volume whose files Docker mounts only while a container runs.
func TestDockerBackupOfLocalImagesAndBindVolumes(t *testing.T) {
	if os.Getenv("GOKUPPER_DOCKER_TESTS") != "1" {
		t.Skip("set GOKUPPER_DOCKER_TESTS=1")
	}
	for _, mode := range []string{"stopped", "stopped by the backup"} {
		t.Run(mode, func(t *testing.T) {
			w := newWorld(t)
			name := fmt.Sprintf("gktbak%d", time.Now().UnixNano()%1000000000)
			image := name + ":1"
			docker := func(args ...string) string {
				t.Helper()
				out, err := exec.Command("docker", args...).CombinedOutput()
				if err != nil {
					t.Fatalf("docker %v: %v\n%s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			build, device := filepath.Join(w.root, "build"), filepath.Join(w.root, "device")
			for _, dir := range []string{build, device} {
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for p, content := range map[string]string{
				filepath.Join(build, "Dockerfile"): "FROM busybox:1.37\nRUN echo local > /made-here\nCMD [\"sleep\", \"3600\"]\n",
				filepath.Join(device, "file"):      "data",
			} {
				if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if out, err := exec.Command("sqlite3", filepath.Join(device, "app.db"), "create table t(a); insert into t values(42)").CombinedOutput(); err != nil {
				t.Fatalf("sqlite3: %s", out)
			}
			t.Cleanup(func() {
				exec.Command("docker", "rm", "-f", name).Run()
				exec.Command("docker", "volume", "rm", name).Run()
				exec.Command("docker", "image", "rm", "-f", image).Run()
			})
			docker("build", "-q", "-t", image, build)
			docker("volume", "create", "--opt", "type=none", "--opt", "o=bind", "--opt", "device="+device, name)
			docker("run", "-d", "--name", name, "--stop-signal", "KILL", "-v", name+":/data", image)
			if mode == "stopped" {
				docker("stop", name)
			}
			w.configure(func(cfg map[string]any) {
				cfg["discovery"] = map[string]any{"docker": true, "sqlite": true, "probe_databases": false, "save_custom_images": true}
				cfg["host_dirs"] = []any{}
				cfg["containers"] = map[string]any{"include": []string{name}}
				cfg["volumes"] = map[string]any{"include": []string{name}}
				cfg["strategies"] = []any{map[string]any{"container": name, "action": "stop", "allow_stop": true}}
			})
			if out, err := w.run("backup"); err != nil {
				t.Fatalf("backup: %v\n%s", err, out)
			}
			if running := docker("inspect", "-f", "{{.State.Running}}", name); running != fmt.Sprint(mode != "stopped") {
				t.Errorf("running = %s after the backup", running)
			}
			archive := func(dir string) string {
				t.Helper()
				m, err := filepath.Glob(filepath.Join(w.remote, "gokupper", "sets", w.latest(), dir, "*.tar.gz"))
				if err != nil || len(m) != 1 {
					t.Fatalf("%s archives: %v, %v", dir, m, err)
				}
				return m[0]
			}
			if out, err := exec.Command("tar", "-xzOf", archive("volumes"), "./file").CombinedOutput(); err != nil || string(out) != "data" {
				t.Errorf("file in the volume archive: %q, %v", out, err)
			}
			restored := filepath.Join(w.root, "database.sqlite")
			if out, err := exec.Command("tar", "-xzf", archive("sqlite"), "-C", w.root, "database.sqlite").CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if out, err := exec.Command("sqlite3", restored, "select a from t").CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "42" {
				t.Errorf("database: %q, %v", out, err)
			}

			// ---- the image is gone, only the backup has it ----
			docker("rm", "-f", name)
			docker("image", "rm", "-f", image)
			f, err := os.Open(archive("images"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			gz, err := gzip.NewReader(f)
			if err != nil {
				t.Fatal(err)
			}
			load := exec.Command("docker", "load")
			load.Stdin = io.Reader(gz)
			if out, err := load.CombinedOutput(); err != nil {
				t.Fatalf("docker load: %v\n%s", err, out)
			}
			if got := docker("run", "--rm", "--pull", "never", image, "cat", "/made-here"); got != "local" {
				t.Errorf("the restored image contains %q", got)
			}
		})
	}
}
