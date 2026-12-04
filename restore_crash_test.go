package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRestoreKillDuringExtractionRequiresExplicitRetry(t *testing.T) {
	w := newWorld(t)
	if out, err := w.run("backup"); err != nil {
		t.Fatalf("backup failed: %v\n%s", err, out)
	}
	realTar, err := exec.LookPath("tar")
	if err != nil {
		t.Fatal(err)
	}
	tools := t.TempDir()
	root := filepath.Join(w.root, "restore-destination")
	partial := root + w.data + "/projects/alpha-secretname/file.txt"
	started := filepath.Join(w.root, "extracting")
	t.Setenv("TEST_GOKUPPER_CRASH_TAR", realTar)
	t.Setenv("TEST_GOKUPPER_PARTIAL_DIR", filepath.Dir(partial))
	t.Setenv("TEST_GOKUPPER_PARTIAL_FILE", partial)
	t.Setenv("TEST_GOKUPPER_EXTRACTING", started)
	t.Setenv("TEST_GOKUPPER_PAUSE_TAR", "yes")
	t.Setenv("PATH", tools+":"+os.Getenv("PATH"))
	stub := "#!/bin/sh\n" + `if [ "$1" = -x ] && [ "$TEST_GOKUPPER_PAUSE_TAR" = yes ]; then
    mkdir -p "$TEST_GOKUPPER_PARTIAL_DIR" || exit 1
    printf '%s' 'partial file' > "$TEST_GOKUPPER_PARTIAL_FILE" || exit 1
    : > "$TEST_GOKUPPER_EXTRACTING"
    exec sleep 60
fi
exec "$TEST_GOKUPPER_CRASH_TAR" "$@"
`
	if err := os.WriteFile(filepath.Join(tools, "tar"), []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}

	args := []string{"restore", "--files-only", "--yes", "--root", root}
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(), "GOKUPPER_HOME="+w.home)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
		}
	}()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(started); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
			waited = true
			t.Fatalf("restore did not reach extraction:\n%s", output.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitErr := cmd.Wait()
	waited = true
	exit, ok := waitErr.(*exec.ExitError)
	if !ok || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("restore was not killed during extraction: %v\n%s", waitErr, output.String())
	}
	t.Setenv("TEST_GOKUPPER_PAUSE_TAR", "no")
	for _, flags := range [][]string{{"--resume"}, {}} {
		attempt := append(append([]string{}, args...), flags...)
		out, err := w.run(attempt...)
		if err == nil || !strings.Contains(out, "interrupted during extraction") {
			t.Fatalf("unsafe retry with flags %v accepted: %v\n%s", flags, err, out)
		}
		if b, err := os.ReadFile(partial); err != nil || string(b) != "partial file" {
			t.Fatalf("unsafe retry changed the affected file: %q, %v", b, err)
		}
	}
	if out, err := w.run(append(args, "--overwrite")...); err != nil {
		t.Fatalf("explicit overwrite could not repair the interruption: %v\n%s", err, out)
	}
	if b, err := os.ReadFile(partial); err != nil || string(b) != "alpha" {
		t.Fatalf("restored file after explicit retry: %q, %v", b, err)
	}
	if paths, err := filepath.Glob(filepath.Join(w.home, "state", "restore-*.json")); err != nil || len(paths) != 0 {
		t.Fatalf("completed retry left a progress record: %v, %v", paths, err)
	}
}
