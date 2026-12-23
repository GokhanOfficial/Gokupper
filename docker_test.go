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
	restore := func(args ...string) (string, error) {
		return w.run(append([]string{"restore", "--yes", "--remote", ":local:", "--path", w.remote + "/gokupper"}, args...)...)
	}
	out, err := restore()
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
	// ---- the restored server is live now: it must not be overwritten by accident ----
	psql("appdb", "delete from items where id > 10")
	psql("postgres", "alter role reporter connection limit 7")
	untouched := func(when string) {
		t.Helper()
		if got := psql("appdb", "select count(*) from items"); got != "10" {
			t.Fatalf("%s changed live data: %s rows", when, got)
		}
		if got := psql("postgres", "select rolconnlimit from pg_roles where rolname='reporter'"); got != "7" {
			t.Fatalf("%s changed a live role: connection limit %s", when, got)
		}
	}
	if out, err := restore("--root", filepath.Join(w.root, "drill")); err == nil || !strings.Contains(out, "--files-only") {
		t.Fatalf("--root without --files-only: %v\n%s", err, out)
	}
	untouched("a refused rehearsal")
	if out, err := restore("--root", filepath.Join(w.root, "drill"), "--files-only"); err != nil {
		t.Fatalf("rehearsal: %v\n%s", err, out)
	}
	untouched("a rehearsal")
	if out, err := restore(); err == nil || !strings.Contains(out, cname+"/appdb is not empty") || !strings.Contains(out, "--overwrite") {
		t.Fatalf("restore into a populated server: %v\n%s", err, out)
	}
	untouched("a refused restore")
	if out, err := restore("--overwrite"); err != nil {
		t.Fatalf("restore --overwrite: %v\n%s", err, out)
	}
	if got := psql("appdb", "select count(*) from items"); got != "500" {
		t.Fatalf("--overwrite did not restore the data: %s rows", got)
	}
}

// The other engines share the rule that a populated target needs --overwrite. The check runs
// inside the real servers, because the queries behind it cannot be proven against a stub.
func TestDockerPopulatedDatabasesNeedOverwrite(t *testing.T) {
	if os.Getenv("GOKUPPER_DOCKER_TESTS") != "1" {
		t.Skip("set GOKUPPER_DOCKER_TESTS=1")
	}
	for _, tc := range []struct {
		name, image, env, data string
		client                 []string
		write, change, read    string
		original               string
		account                string // prints "app" when the application account exists
	}{
		{
			name: "mongo", image: "mongo:8", data: "/data/db",
			env:    "{MONGO_INITDB_ROOT_USERNAME: root, MONGO_INITDB_ROOT_PASSWORD: s3cretpw}",
			client: []string{"mongosh", "-u", "root", "-p", "s3cretpw", "--authenticationDatabase", "admin", "--quiet", "shop", "--eval"},
			write:  "db.items.insertOne({_id:1,v:'original'}); db.getSiblingDB('admin').createUser({user:'app',pwd:'x',roles:[]}).ok",
			change: "db.items.updateOne({_id:1},{$set:{v:'changed'}}).modifiedCount",
			read:   "db.items.findOne().v", original: "original",
			account: "db.getSiblingDB('admin').getUser('app').user",
		},
		{
			name: "mariadb", image: "mariadb:11", data: "/var/lib/mysql",
			env:    "{MARIADB_ROOT_PASSWORD: s3cretpw}",
			client: []string{"mariadb", "-uroot", "-ps3cretpw", "-NBe"},
			write:  "create database shop; create table shop.items(v text); insert into shop.items values ('original'); create user app identified by 'x'",
			change: "update shop.items set v='changed'",
			read:   "select v from shop.items", original: "original",
			account: "select user from mysql.user where user='app'",
		},
		{
			name: "redis", image: "redis:8-alpine", data: "/data", env: "{}",
			client: []string{"sh", "-c"},
			write:  "redis-cli set v original", change: "redis-cli set v changed && redis-cli save",
			read: "redis-cli get v", original: "original",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWorld(t)
			proj := fmt.Sprintf("gkt%s%d", tc.name, time.Now().UnixNano()%1000000)
			dir := filepath.Join(w.root, proj)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			compose := fmt.Sprintf("services:\n  db:\n    image: %s\n    environment: %s\n    volumes: [\"data:%s\"]\nvolumes:\n  data:\n", tc.image, tc.env, tc.data)
			if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte(compose), 0o644); err != nil {
				t.Fatal(err)
			}
			docker := func(args ...string) string {
				t.Helper()
				out, err := exec.Command("docker", args...).CombinedOutput()
				if err != nil {
					t.Fatalf("docker %v: %v\n%s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			dc := func(args ...string) string {
				t.Helper()
				return docker(append([]string{"compose", "-p", proj, "--project-directory", dir}, args...)...)
			}
			t.Cleanup(func() { dc("down", "-v") })
			cname := proj + "-db-1"
			client := func(script string) string {
				t.Helper()
				args := append(append([]string{"exec", cname}, tc.client...), script)
				var out []byte
				for range 60 {
					var err error
					// The temporary server of a first start refuses or drops connections.
					top, _ := exec.Command("docker", "top", cname).Output()
					if !strings.Contains(string(top), "docker-entrypoint.sh") {
						if out, err = exec.Command("docker", args...).CombinedOutput(); err == nil {
							return strings.TrimSpace(string(out))
						}
					}
					time.Sleep(time.Second)
				}
				t.Fatalf("%s: %s", script, out)
				return ""
			}
			restore := func(args ...string) (string, error) {
				return w.run(append([]string{"restore", "--yes"}, args...)...)
			}

			dc("up", "-d")
			client(tc.write)
			w.configure(func(cfg map[string]any) {
				cfg["discovery"] = map[string]any{"docker": true, "sqlite": false, "probe_databases": true, "save_custom_images": false}
				cfg["host_dirs"] = []any{map[string]any{"path": dir, "mode": "whole"}}
				cfg["containers"] = map[string]any{"include": []string{cname}}
				cfg["volumes"] = map[string]any{"include": []string{proj + "_data"}}
				cfg["restore"] = map[string]any{"health_timeout_seconds": 90}
			})
			if out, err := w.run("backup"); err != nil {
				t.Fatalf("backup: %s", out)
			}
			client(tc.change)

			if tc.name == "redis" {
				dc("stop") // a running server is refused even with --overwrite
			}
			if out, err := restore(); err == nil || !strings.Contains(out, "is not empty") {
				t.Fatalf("restore into a populated server: %v\n%s", err, out)
			}
			if tc.name == "redis" {
				dc("start")
			}
			if got := client(tc.read); got != "changed" {
				t.Fatalf("a refused restore changed live data: %q", got)
			}
			if tc.name == "redis" {
				dc("stop")
			}
			if out, err := restore("--overwrite"); err != nil {
				t.Fatalf("restore --overwrite: %v\n%s", err, out)
			}
			if got := client(tc.read); got != tc.original {
				t.Fatalf("after --overwrite: %q", got)
			}

			// A new server is empty although its image has already created accounts.
			dc("down", "-v")
			if out, err := restore(); err != nil {
				t.Fatalf("restore on a clean host: %v\n%s", err, out)
			}
			if got := client(tc.read); got != tc.original {
				t.Fatalf("after a clean restore: %q", got)
			}
			if tc.account != "" {
				if got := client(tc.account); got != "app" {
					t.Fatalf("account not restored: %q", got)
				}
			}
		})
	}
}
