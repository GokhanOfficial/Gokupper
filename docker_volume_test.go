package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Docker copies the files an image has at a volume's path into the volume when the container is
// created, long before it starts. TestDockerVolumeDisasterRecovery proves that those defaults
// never stand in for the backed-up files, with every kind of volume a compose project can use.

const volumeTestDockerfile = `FROM busybox:1.37
COPY defaults/ /data/
RUN mkdir /anon /device /shared && echo 'image default' | tee /anon/note /device/note /shared/note
VOLUME /anon
CMD ["sleep", "3600"]
`

type dockerProject struct {
	*world
	name, dir, image, container string
}

func (p *dockerProject) docker(args ...string) string {
	p.t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		p.t.Fatalf("docker %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (p *dockerProject) compose(args ...string) string {
	p.t.Helper()
	return p.docker(append([]string{"compose", "-p", p.name, "--project-directory", p.dir}, args...)...)
}

func (p *dockerProject) write(path, content string) {
	p.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		p.t.Fatal(err)
	}
}

func (p *dockerProject) sqlite(path, sql string) string {
	p.t.Helper()
	out, err := exec.Command("sqlite3", path, sql).CombinedOutput()
	if err != nil {
		p.t.Fatalf("sqlite3 %s: %v\n%s", path, err, out)
	}
	return strings.TrimSpace(string(out))
}

// inContainer runs a shell script in the application container.
func (p *dockerProject) inContainer(script string) string {
	p.t.Helper()
	return p.docker("exec", p.container, "sh", "-c", script)
}

func (p *dockerProject) mountpoint(volume string) string {
	p.t.Helper()
	mp := p.docker("volume", "inspect", "-f", "{{.Mountpoint}}", volume)
	if _, err := os.ReadDir(mp); err != nil {
		p.t.Fatalf("this test compares the files of its volumes, run it as root or on a rootless daemon: %v", err)
	}
	return mp
}

// volumes describes every volume by what must survive a disaster: its labels and its files.
func (p *dockerProject) volumes(names ...string) map[string]string {
	p.t.Helper()
	got := map[string]string{}
	for _, v := range names {
		got[v+" labels"] = p.docker("volume", "inspect", "-f", "{{json .Labels}}", v)
		mp := p.mountpoint(v)
		err := filepath.WalkDir(mp, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(mp, path)
			fi, err := d.Info()
			if err != nil {
				return err
			}
			switch {
			case d.IsDir():
				got[v+"/"+rel] = fi.Mode().String()
			case strings.HasSuffix(rel, ".db"):
				got[v+"/"+rel] = p.sqlite(path, "select group_concat(a) from t")
			default:
				b, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				got[v+"/"+rel] = fi.Mode().String() + " " + string(b)
			}
			return nil
		})
		if err != nil {
			p.t.Fatal(err)
		}
	}
	return got
}

func (p *dockerProject) equal(what string, got, want map[string]string) {
	p.t.Helper()
	for k := range want {
		if got[k] != want[k] {
			p.t.Errorf("%s: %s = %q, want %q", what, k, got[k], want[k])
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			p.t.Errorf("%s: %s = %q was not in the backup", what, k, got[k])
		}
	}
}

// newDockerProject starts a compose project whose image has files at the path of every volume,
// and limits discovery to it.
func newDockerProject(t *testing.T) *dockerProject {
	t.Helper()
	if os.Getenv("GOKUPPER_DOCKER_TESTS") != "1" {
		t.Skip("set GOKUPPER_DOCKER_TESTS=1")
	}
	w := newWorld(t)
	name := fmt.Sprintf("gktvol%d", time.Now().UnixNano()%1000000000)
	p := &dockerProject{world: w, name: name, dir: filepath.Join(w.root, name), image: name + ":1", container: name + "-app-1"}

	// The containerd image store gives a locally built image a repository digest too, which
	// makes it look pullable. Without one it is a custom image on every daemon.
	real, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	w.stubTool("docker", `#!/bin/sh
if [ "$1 $2" = "image inspect" ]; then
	'`+real+`' "$@" > '`+w.root+`/inspect' || exit
	exec sed -z 's/"RepoDigests": \[[^]]*\]/"RepoDigests": []/g' '`+w.root+`/inspect'
fi
exec '`+real+`' "$@"
`)

	build := filepath.Join(w.root, "build")
	p.write(filepath.Join(build, "Dockerfile"), volumeTestDockerfile)
	p.write(filepath.Join(build, "defaults", "settings.ini"), "image default")
	p.write(filepath.Join(build, "defaults", "sample.txt"), "image default")
	p.sqlite(filepath.Join(build, "defaults", "app.db"), "create table t(a); insert into t values(0)")
	t.Cleanup(func() {
		exec.Command("docker", "compose", "-p", p.name, "down", "-v").Run()
		// Without a container, compose no longer knows the volumes of the project.
		exec.Command("docker", "volume", "rm", "-f", p.dataVolume(), p.sharedVolume()).Run()
		exec.Command("docker", "image", "rm", "-f", p.image).Run()
	})
	p.docker("build", "-q", "-t", p.image, build)
	p.docker("volume", "create", "--label", "team=blue,green", p.name+"_shared")
	p.write(filepath.Join(p.dir, "compose.yaml"), fmt.Sprintf(`services:
  app:
    image: %s
    pull_policy: never
    stop_signal: SIGKILL
    volumes: ["data:/data", "shared:/shared"]
volumes:
  data:
    labels: {purpose: "uploads, settings"}
  shared:
    external: true
    name: %s_shared
`, p.image, p.name))
	p.compose("up", "-d")

	w.configure(func(cfg map[string]any) {
		cfg["discovery"] = map[string]any{"docker": true, "sqlite": true, "probe_databases": false, "save_custom_images": true}
		cfg["host_dirs"] = []any{map[string]any{"path": p.dir, "mode": "whole"}}
		cfg["containers"] = map[string]any{"include": []string{p.container}}
		cfg["volumes"] = map[string]any{"include": []string{p.dataVolume(), p.sharedVolume(), p.anonymous()}}
		cfg["restore"] = map[string]any{"health_timeout_seconds": 60}
	})
	p.checkConfined()
	return p
}

func (p *dockerProject) dataVolume() string   { return p.name + "_data" }
func (p *dockerProject) sharedVolume() string { return p.name + "_shared" }

// anonymous returns the volume that VOLUME /anon got; its name changes with every container.
func (p *dockerProject) anonymous() string {
	p.t.Helper()
	return p.docker("inspect", "-f", `{{range .Mounts}}{{if eq .Destination "/anon"}}{{.Name}}{{end}}{{end}}`, p.container)
}

// volumeSource returns the ID of the source that backs up a volume.
func (p *dockerProject) volumeSource(volume string) string {
	p.t.Helper()
	out, err := p.run("discover", "--json")
	if err != nil {
		p.t.Fatal(out)
	}
	var doc struct {
		Sources []struct{ ID, Kind, Volume string }
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		p.t.Fatal(err)
	}
	for _, s := range doc.Sources {
		if s.Kind == "volume" && s.Volume == volume {
			return s.ID
		}
	}
	p.t.Fatalf("no source for volume %s", volume)
	return ""
}

// checkConfined stops the test before a backup could read anything that is not its own.
func (p *dockerProject) checkConfined() {
	p.t.Helper()
	out, err := p.run("discover", "--json")
	if err != nil {
		p.t.Fatal(out)
	}
	var doc struct {
		Sources []struct{ Kind, Name, State, Path, Volume string }
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		p.t.Fatal(err)
	}
	for _, s := range doc.Sources {
		own := strings.Contains(s.Name+s.Path, p.name) || s.Volume == p.anonymous() || s.Kind == "config" || s.Kind == "docker-inventory"
		if s.State == "detected" && !own {
			p.t.Fatalf("discovery escaped the test filter: %+v", s)
		}
	}
}

// change makes the content of the volumes differ from what the image provides.
func (p *dockerProject) change() {
	p.t.Helper()
	p.inContainer(`echo 'user setting' > /data/settings.ini
rm /data/sample.txt
mkdir /data/uploads && chmod 750 /data/uploads && echo photo > /data/uploads/photo
chmod 711 /data
echo 'user note' > /anon/note
echo 'user note' > /shared/note`)
	p.sqlite(filepath.Join(p.mountpoint(p.dataVolume()), "app.db"), "delete from t; insert into t values(1),(2),(3)")
}

func (p *dockerProject) destroy() {
	p.t.Helper()
	p.compose("down", "-v")
	p.docker("volume", "rm", p.sharedVolume())
	p.docker("image", "rm", "-f", p.image)
	if err := os.RemoveAll(p.dir); err != nil {
		p.t.Fatal(err)
	}
}

func TestDockerVolumeDisasterRecovery(t *testing.T) {
	p := newDockerProject(t)
	p.change()
	// Exercise bundled SQLite installation, including the live-volume guard below.
	p.sqlite(filepath.Join(p.mountpoint(p.dataVolume()), "second.db"), "create table t(a); insert into t values(9)")
	want := p.volumes(p.dataVolume(), p.sharedVolume())
	if want[p.dataVolume()+"/app.db"] != "1,2,3" || !strings.Contains(want[p.dataVolume()+"/settings.ini"], "user setting") {
		t.Fatalf("the fixture has no user data: %v", want)
	}
	if out, err := p.run("backup"); err != nil {
		t.Fatalf("backup: %s", out)
	}
	p.destroy()

	out, err := p.run("restore", "--yes")
	if err != nil {
		t.Fatalf("restore: %v\n%s", err, out)
	}
	p.equal("after the restore", p.volumes(p.dataVolume(), p.sharedVolume()), want)
	if got := p.inContainer("cat /anon/note"); got != "user note" {
		t.Errorf("the container sees %q in its anonymous volume\n%s", got, out)
	}
	// Compose must still recognise the volumes as its own.
	if out := p.compose("up", "-d"); strings.Contains(out, "already exists") || strings.Contains(out, "doesn't match") {
		t.Errorf("compose rejects a restored volume: %s", out)
	}
	if t.Failed() {
		t.Fatalf("restore output:\n%s", out)
	}

	// ---- the volumes hold live data now ----
	p.inContainer("echo 'newer setting' > /data/settings.ini; rm /data/uploads/photo")
	p.sqlite(filepath.Join(p.mountpoint(p.dataVolume()), "app.db"), "insert into t values(4)")
	live := maps.Clone(want)
	for k, v := range live {
		live[k] = strings.Replace(v, "user setting", "newer setting", 1)
	}
	live[p.dataVolume()+"/app.db"] = "1,2,3,4"
	out, err = p.run("restore", "--yes")
	if exitCode(err) != 3 {
		t.Fatalf("restore into live volumes: exit %d, want 3\n%s", exitCode(err), out)
	}
	p.equal("after a restore into live volumes", p.volumes(p.dataVolume(), p.sharedVolume()), live)
	for _, kept := range []string{"settings.ini", "app.db"} {
		if !strings.Contains(out, "KEPT") || !strings.Contains(out, kept) {
			t.Errorf("the restore does not say that it kept %s:\n%s", kept, out)
		}
	}
	if out, err := p.run("restore", "--yes", "--overwrite"); err == nil || !strings.Contains(out, "in use by a running container") {
		t.Fatalf("the database of a running container was replaced: %v\n%s", err, out)
	}
	if got := p.volumes(p.dataVolume())[p.dataVolume()+"/app.db"]; got != "1,2,3,4" {
		t.Fatalf("a refused restore changed the database: %s", got)
	}
	p.compose("stop")
	if out, err := p.run("restore", "--yes", "--overwrite"); err != nil {
		t.Fatalf("restore --overwrite: %v\n%s", err, out)
	}
	p.equal("after --overwrite", p.volumes(p.dataVolume(), p.sharedVolume()), want)
}

// A restore stops because archives are damaged, before or after the containers were created. What it
// has created until then must not count as user data when it continues.
func TestDockerVolumeRestoreResumes(t *testing.T) {
	for _, tc := range []struct {
		name    string // becomes part of the project path, where compose allows no comma
		all     bool   // damage all volumes, or only the anonymous one, which is restored last
		flags   []string
		created bool // the container exists after the first attempt
	}{
		{"all --resume", true, []string{"--resume"}, false},
		{"all new attempt", true, nil, false},
		{"anonymous --resume", false, []string{"--resume"}, true},
		{"anonymous new attempt", false, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newDockerProject(t)
			p.change()
			want := p.volumes(p.dataVolume(), p.sharedVolume())
			anonymous := p.volumeSource(p.anonymous())
			if out, err := p.run("backup"); err != nil {
				t.Fatalf("backup: %s", out)
			}
			p.destroy()
			archives, err := filepath.Glob(p.remote + "/gokupper/sets/*/volumes/*.tar.gz")
			if err != nil || len(archives) != 3 {
				t.Fatalf("volume archives: %v, %v", archives, err)
			}
			original := map[string][]byte{}
			for _, a := range archives {
				if !tc.all && filepath.Base(a) != anonymous+".tar.gz" {
					continue
				}
				b, err := os.ReadFile(a)
				if err != nil {
					t.Fatal(err)
				}
				original[a] = b
				damaged := append([]byte{}, b...)
				damaged[len(b)/2] ^= 0xff
				if err := os.WriteFile(a, damaged, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if len(original) == 0 {
				t.Fatalf("no archive of %s in %v", anonymous, archives)
			}
			if out, err := p.run("restore", "--yes"); err == nil || !strings.Contains(out, "sha256 mismatch") {
				t.Fatalf("restore from damaged archives: %v\n%s", err, out)
			}
			state, _ := exec.Command("docker", "inspect", "-f", "{{.State.Status}}", p.container).Output()
			if got := strings.TrimSpace(string(state)); (got == "created") != tc.created || (got != "" && !tc.created) {
				t.Fatalf("container state after the failure: %q, want created=%v", got, tc.created)
			}
			for a, b := range original {
				if err := os.WriteFile(a, b, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			out, err := p.run(append([]string{"restore", "--yes"}, tc.flags...)...)
			if err != nil {
				t.Fatalf("second restore: %v\n%s", err, out)
			}
			p.equal("after the second restore", p.volumes(p.dataVolume(), p.sharedVolume()), want)
			if got := p.inContainer("cat /anon/note"); got != "user note" || strings.Contains(out, "KEPT: volume") || t.Failed() {
				t.Fatalf("the container sees %q in its anonymous volume\n%s", got, out)
			}
		})
	}
}

// The host can still have a compose file that binds a volume of the backup to a directory full of
// live data. The restore has no business there, whatever the backup knows about the volume.
func TestDockerRestoreLeavesPopulatedBindDirectoryAlone(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("volume exists=%v", existing), func(t *testing.T) {
			p := newDockerProject(t)
			p.change()
			want := p.volumes(p.dataVolume())
			if out, err := p.run("backup"); err != nil {
				t.Fatalf("backup: %s", out)
			}
			p.compose("down", "-v")

			live := filepath.Join(p.root, "live")
			precious := map[string]string{"precious.txt": "live", "settings.ini": "live", "db/orders": "live"}
			for name, content := range precious {
				p.write(filepath.Join(live, name), content)
			}
			// Kept, because --overwrite is not given.
			p.edit(filepath.Join(p.dir, "compose.yaml"), func(s string) string {
				return strings.Replace(s, "  data:\n", "  data:\n    driver: local\n    driver_opts: {type: none, o: bind, device: "+live+"}\n", 1)
			})
			if existing {
				p.compose("create")
			}
			out, err := p.run("restore", "--yes")
			if want := map[bool]int{true: 3}[existing]; exitCode(err) != want { // 3: live files were kept
				t.Fatalf("restore: exit %d, want %d\n%s", exitCode(err), want, out)
			}
			for name, content := range precious {
				if b, err := os.ReadFile(filepath.Join(live, name)); err != nil || string(b) != content {
					t.Errorf("%s = %q, %v, want %q", name, b, err, content)
				}
			}
			if existing {
				// Compose has bound the volume to the directory: missing files are added there.
				if got := p.inContainer("cat /data/uploads/photo /data/settings.ini"); got != "photo\nlive" {
					t.Errorf("the container sees %q", got)
				}
				if !strings.Contains(out, "KEPT") || !strings.Contains(out, filepath.Join(live, "settings.ini")) {
					t.Errorf("the kept file is not reported")
				}
			} else {
				p.equal("the volume", p.volumes(p.dataVolume()), want)
				if got := p.inContainer("cat /data/settings.ini; ls /data"); !strings.HasPrefix(got, "user setting") || strings.Contains(got, "precious") {
					t.Errorf("the container sees %q", got)
				}
				if !strings.Contains(out, "configures volume "+p.dataVolume()) || !strings.Contains(out, live) {
					t.Errorf("the different compose file is not reported")
				}
			}
			if t.Failed() {
				t.Fatalf("restore output:\n%s", out)
			}
		})
	}
}

// The containers of this host must get the restored volume, not one that looks like it.
func TestDockerContainersMustSeeTheRestoredData(t *testing.T) {
	for _, tc := range []struct{ name, old, new, want string }{
		{"other volume name", "  data:\n", "  data:\n    name: %s_other\n", "_other"},
		{"tmpfs hides the files", "    pull_policy: never\n", "    pull_policy: never\n    tmpfs: [/data/uploads]\n", "tmpfs at /data/uploads"},
		{"other subpath", `volumes: ["data:/data",`, `volumes: [{type: volume, source: data, target: /data, volume: {subpath: uploads}},`, "subpath"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newDockerProject(t)
			p.change()
			want := p.volumes(p.dataVolume())
			if out, err := p.run("backup"); err != nil {
				t.Fatalf("backup: %s", out)
			}
			p.compose("down", "-v")
			t.Cleanup(func() { exec.Command("docker", "volume", "rm", "-f", p.name+"_other").Run() })
			p.edit(filepath.Join(p.dir, "compose.yaml"), func(s string) string {
				if !strings.Contains(s, tc.old) {
					t.Fatalf("%q is not in the compose file", tc.old)
				}
				return strings.Replace(s, tc.old, strings.ReplaceAll(tc.new, "%s", p.name), 1)
			})
			out, err := p.run("restore", "--yes")
			if exitCode(err) != 1 || !strings.Contains(out, "container "+p.container) || !strings.Contains(out, tc.want) {
				t.Fatalf("exit %d, want 1 and %q\n%s", exitCode(err), tc.want, out)
			}
			if state := p.docker("inspect", "-f", "{{.State.Status}}", p.container); state != "created" {
				t.Errorf("the container is %s", state)
			}
			p.equal("the restored volume", p.volumes(p.dataVolume()), want)
		})
	}
}

// Files that disappear between two runs come back, those that somebody changed stay.
func TestDockerResumeCompletesVolumes(t *testing.T) {
	p := newDockerProject(t)
	p.change()
	if out, err := p.run("backup"); err != nil {
		t.Fatalf("backup: %s", out)
	}
	p.destroy()
	archives, err := filepath.Glob(p.remote + "/gokupper/sets/*/recovery/cfg-*.tar.gz")
	if err != nil || len(archives) != 1 {
		t.Fatalf("%v, %v", archives, err)
	}
	good, err := os.ReadFile(archives[0])
	if err != nil {
		t.Fatal(err)
	}
	p.edit(archives[0], func(s string) string { return s[:len(s)/2] + "\x00\x01" + s[len(s)/2+2:] }) // fails last
	if out, err := p.run("restore", "--yes"); exitCode(err) != 1 {
		t.Fatalf("restore: exit %d\n%s", exitCode(err), out)
	}
	if err := os.WriteFile(archives[0], good, 0o600); err != nil {
		t.Fatal(err)
	}
	p.inContainer("rm -r /data/uploads; echo later > /data/settings.ini; echo later > /anon/note")
	out, err := p.run("restore", "--yes", "--resume")
	if exitCode(err) != 3 {
		t.Fatalf("resume: exit %d, want 3\n%s", exitCode(err), out)
	}
	if got := p.inContainer("cat /data/uploads/photo /data/settings.ini /anon/note"); got != "photo\nlater\nlater" {
		t.Errorf("the container sees %q\n%s", got, out)
	}
}

// Compose names the container of a renamed service differently, and Docker gives it a new anonymous
// volume. The restore cannot know that they belong together, but it loses nothing and says so.
func TestDockerRestoreNamesWhatDoesNotComeBack(t *testing.T) {
	p := newDockerProject(t)
	p.change()
	want := p.volumes(p.dataVolume(), p.sharedVolume())
	anonymous := p.anonymous()
	if out, err := p.run("backup"); err != nil {
		t.Fatalf("backup: %s", out)
	}
	p.compose("down", "-v")
	t.Cleanup(func() { exec.Command("docker", "volume", "rm", "-f", anonymous).Run() })
	p.edit(filepath.Join(p.dir, "compose.yaml"), func(s string) string { return strings.Replace(s, "  app:\n", "  web:\n", 1) })
	out, err := p.run("restore", "--yes")
	if exitCode(err) != 3 || !strings.Contains(out, "NOT RESTORED: container "+p.container) || !strings.Contains(out, "MANUAL ACTION: the data of anonymous volume "+anonymous) {
		t.Fatalf("exit %d, want 3\n%s", exitCode(err), out)
	}
	p.equal("the named volumes", p.volumes(p.dataVolume(), p.sharedVolume()), want)
	if b, err := os.ReadFile(filepath.Join(p.mountpoint(anonymous), "note")); string(b) != "user note\n" {
		t.Errorf("the anonymous volume has %q, %v", b, err)
	}
	p.compose("down", "-v")

	// A new mount at a path that the backup does not have hides nothing.
	p.edit(filepath.Join(p.dir, "compose.yaml"), func(s string) string {
		return strings.Replace(s, "  web:\n", "  app:\n    tmpfs: [/data/cache]\n", 1)
	})
	out, err = p.run("restore", "--yes")
	if err != nil || !strings.Contains(out, "tmpfs at /data/cache") {
		t.Fatalf("restore: %v\n%s", err, out)
	}
	if got := p.inContainer("cat /data/uploads/photo /anon/note"); got != "photo\nuser note" {
		t.Errorf("the container sees %q", got)
	}
}
