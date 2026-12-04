package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Real Docker + PostgreSQL disaster-recovery test. Opt-in: GOKUPPER_DOCKER_TESTS=1.
// It only touches resources it creates itself (unique compose project) and filters discovery to them.
func TestDockerPostgresDisasterRecovery(t *testing.T) {
	if os.Getenv("GOKUPPER_DOCKER_TESTS") != "1" {
		t.Skip("set GOKUPPER_DOCKER_TESTS=1")
	}
	w := newWorld(t)
	proj := fmt.Sprintf("gkt%d", time.Now().UnixNano()%1000000)
	dir := filepath.Join(w.root, proj)
	os.MkdirAll(dir, 0o755)
	compose := `services:
  db:
    image: postgres:18
    environment:
      POSTGRES_USER: appuser
      POSTGRES_PASSWORD: s3cretpw
      POSTGRES_DB: appdb
    volumes:
      - pgdata:/var/lib/postgresql
volumes:
  pgdata:
`
	os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(compose), 0o644)
	dc := func(args ...string) ([]byte, error) {
		return exec.Command("docker", append([]string{"compose", "-p", proj, "--project-directory", dir}, args...)...).CombinedOutput()
	}
	t.Cleanup(func() { dc("down", "-v"); exec.Command("docker", "volume", "rm", "-f", proj+"_pgdata").Run() })
	if out, err := dc("up", "-d"); err != nil {
		t.Fatalf("compose up: %s", out)
	}
	cname := proj + "-db-1"
	psql := func(db, sql string) string {
		var out []byte
		for i := 0; i < 60; i++ {
			c := exec.Command("docker", "exec", "-e", "PGPASSWORD=s3cretpw", cname, "psql", "-U", "appuser", "-d", db, "-Atc", sql)
			var err error
			out, err = c.CombinedOutput()
			if err == nil {
				return strings.TrimSpace(string(out))
			}
			time.Sleep(time.Second)
		}
		t.Fatalf("psql failed: %s", out)
		return ""
	}
	psql("appdb", "create table items(id int); insert into items select generate_series(1,500);")
	psql("postgres", "create database seconddb")
	psql("seconddb", "create table z(a text); insert into z values ('extra db found automatically')")
	psql("postgres", "create role reporter login password 'x'")

	cfgPatch := func(extra string) {
		b := fmt.Sprintf(`{"rclone":{"remote":":local:","path":"%s/gokupper","allow_unencrypted_remote":true},
"discovery":{"docker":true,"sqlite":false,"probe_databases":true,"save_custom_images":false},
"host_dirs":[{"path":"%s","mode":"whole"}],"system_paths":[],
"exclude":{"dirnames":[],"paths":[]},"containers":{"include":["%s"]},"volumes":{"include":["%s_pgdata"]},
"timeouts":{"archive_seconds":600,"retries":0,"backoff_seconds":1},"restore":{"health_timeout_seconds":90}%s}`, w.remote, dir, cname, proj, extra)
		os.WriteFile(w.home+"/config.json", []byte(b), 0o600)
	}
	cfgPatch("")
	// SAFETY: discovery must be confined to this test's resources before anything is backed up/restored.
	{
		out, _ := w.run("discover", "--no-probe")
		active := 0
		for _, l := range strings.Split(out, "\n") {
			f := strings.Fields(l)
			if len(f) > 1 && (f[0] == "detected" || f[0] == "protected") {
				active++
				if f[1] == "bind" || f[1] == "image" {
					t.Fatalf("discovery escaped the test filter, aborting before touching the host:\n%s", out)
				}
			}
		}
		if active > 8 {
			t.Fatalf("too many active sources (%d), aborting:\n%s", active, out)
		}
	}
	if out, err := w.run("discover"); err != nil || !strings.Contains(out, "seconddb") || !strings.Contains(out, "appdb") {
		t.Fatalf("auto-discovery of all databases failed: %v\n%s", err, out)
	}
	if out, err := w.run("backup"); err != nil {
		t.Fatalf("backup: %s", out)
	}
	if out, err := w.run("verify"); err != nil {
		t.Fatal(out)
	}
	// raw PGDATA volume must NOT be archived (covered by native dump)
	if m, _ := filepath.Glob(w.remote + "/gokupper/sets/*/volumes/*.tar.gz"); len(m) != 0 {
		t.Fatalf("raw database volume archived: %v", m)
	}
	// ---- disaster ----
	if out, err := dc("down", "-v"); err != nil {
		t.Fatal(string(out))
	}
	os.RemoveAll(dir)
	// ---- restore on the "empty server" without any local config.json ----
	os.Remove(w.home + "/config.json")
	out, err := w.run("restore", "--yes", "--remote", ":local:", "--path", w.remote+"/gokupper")
	if err != nil {
		t.Fatalf("restore failed: %v\n%s", err, out)
	}
	if got := psql("appdb", "select count(*) from items"); got != "500" {
		t.Fatalf("appdb data after restore: %q\n%s", got, out)
	}
	if got := psql("seconddb", "select a from z"); got != "extra db found automatically" {
		t.Fatalf("seconddb after restore: %q", got)
	}
	if got := psql("postgres", "select count(*) from pg_roles where rolname='reporter'"); got != "1" {
		t.Fatalf("role not restored: %q", got)
	}
	if out, _ := exec.Command("docker", "volume", "inspect", proj+"_pgdata", "-f", "{{.Name}}").CombinedOutput(); !strings.Contains(string(out), proj+"_pgdata") {
		t.Fatal("named volume not recreated with the original name")
	}
}
