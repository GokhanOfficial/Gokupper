package restore

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"gokupper/internal/config"
	"gokupper/internal/dockerx"
	"gokupper/internal/model"
	"gokupper/internal/rclone"
	"gokupper/internal/repo"
	"gokupper/internal/sysutil"
)

const (
	oldAnonymous = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	newAnonymous = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// volumeDocker is a daemon with the compose project "app": one container with the volume app_data
// and an anonymous volume. Like Docker, `compose create` copies the files of the image (image/ and
// anon-image/) into volumes that are empty. Scripts in hooks/ run at the points tests care about.
const volumeDocker = `#!/bin/sh
S="$FAKE_DOCKER_STATE"
printf '%s\n' "$*" >> "$S/log"
for last; do :; done
hook() { if [ -f "$S/hooks/$1" ]; then . "$S/hooks/$1"; fi; }
new() { # NAME [DEVICE]
	mkdir -p "$S/volumes/$1/_data"
	n=$(cat "$S/clock" 2>/dev/null || echo 0); echo $((n + 1)) > "$S/clock"; echo "t$n" > "$S/known/$1"
	if [ -n "$2" ]; then echo "$2" > "$S/device/$1"; fi
}
dir() { if [ -f "$S/device/$1" ]; then cat "$S/device/$1"; else echo "$S/volumes/$1/_data"; fi; }
fill() { d=$(dir "$1"); if [ -z "$(ls -A "$d")" ]; then cp -a "$S/$2/." "$d/"; fi; }
case "$1" in ps) hook ps ;; esac
case "$1 $2" in
"volume ls") ls "$S/known" ;;
"volume inspect")
	[ -f "$S/known/$last" ] || { echo "no such volume" >&2; exit 1; }
	case "$*" in *Mountpoint*)
		echo "$S/volumes/$last/_data"
		if [ -f "$S/device/$last" ]; then printf '{"type":"none","o":"bind","device":"%s"}\n' "$(dir "$last")"; else echo null; fi ;;
	esac
	case "$*" in *CreatedAt*) cat "$S/known/$last" ;; esac ;;
"volume create")
	device=
	for a; do case "$a" in --opt=device=*) device=${a#--opt=device=} ;; esac; done
	new "$last" "$device" ;;
"info -f") cat "$S/daemon" 2>/dev/null || echo daemon-1 ;;
"ps -a") ls "$S/containers" ;;
"ps -aq") ls "$S/containers" ;; # every container has every volume here
"ps "*) grep -l running "$S"/containers/* 2>/dev/null | xargs -r -n 1 basename ;;
"inspect -f")
	case "$*" in
	*StartedAt*) shift 3; for c; do if grep -q created "$S/containers/$c"; then echo 0001-01-01T00:00:00Z; else echo 2026-01-01T00:00:00Z; fi; done ;;
	*) echo 'true|' ;;
	esac ;;
"inspect "*)
	hook inspect
	[ -f "$S/containers/$last" ] || { echo "no such object" >&2; exit 1; }
	f="$S/inspect.json"
	for n in "$S/now.json" "$S/now/$last.json"; do if [ -f "$n" ]; then f="$n"; fi; done
	sed "s/OLD/$(cat "$S/anonymous")/" "$f" ;;
"start "*) hook start; echo running > "$S/containers/$last" ;;
"compose "*)
	case "$*" in
	*config*) cat "$S/config.json" 2>/dev/null ;;
	*create*)
		[ -f "$S/known/app_data" ] || new app_data "$(cat "$S/host-device" 2>/dev/null)"
		if [ ! -f "$S/containers/app-web-1" ]; then
			n=$(cat "$S/clock"); a=$(echo "$FAKE_ANONYMOUS" | sed "s/^b/$((n % 10))/"); new "$a"; echo "$a" > "$S/anonymous"
			fill app_data image; fill "$a" anon-image
			echo created > "$S/containers/app-web-1"
		fi
		for n in "$S"/now/*.json; do
			c=$(basename "$n" .json); if [ -f "$n" ] && [ ! -f "$S/containers/$c" ]; then echo created > "$S/containers/$c"; fi
		done
		hook created ;;
	esac ;;
esac
exit 0
`

// daemon is a host with volumeDocker, and a repository with one set.
type daemon struct {
	t     *testing.T
	root  string
	state string
	out   strings.Builder
	set   []model.SourceResult
}

func newDaemon(t *testing.T) *daemon {
	t.Helper()
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone missing")
	}
	d := &daemon{t: t, root: t.TempDir()}
	d.state = filepath.Join(d.root, "docker")
	for _, dir := range []string{"known", "device", "containers", "hooks", "image", "anon-image", "volumes"} {
		if err := os.MkdirAll(filepath.Join(d.state, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	d.put("docker/image/conf", "image")
	d.put("docker/image/sample", "image")
	d.put("docker/anon-image/conf", "image")
	d.put("docker/anon-image/sample", "image")
	d.put("docker/inspect.json", `[{"Id":"c1","Name":"/app-web-1","State":{"Running":true},"Config":{"Image":"app","Labels":{"com.docker.compose.project":"app","com.docker.compose.project.working_dir":"/srv/app"}},"Mounts":[{"Type":"volume","Name":"app_data","Destination":"/data"},{"Type":"volume","Name":"OLD","Destination":"/anon"}]}]`)
	d.put("bin/docker", volumeDocker)
	if err := os.Chmod(filepath.Join(d.root, "bin", "docker"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_DOCKER_STATE", d.state)
	t.Setenv("FAKE_ANONYMOUS", newAnonymous)
	t.Setenv("PATH", filepath.Join(d.root, "bin")+":"+os.Getenv("PATH"))
	d.archive("vol-1", model.Source{Kind: model.KindVolume, Volume: "app_data"}, tarGz(t, gzEntry{"conf", []byte("user")}, gzEntry{"extra", []byte("user")}))
	d.archive("vol-2", model.Source{Kind: model.KindVolume, Volume: oldAnonymous}, tarGz(t, gzEntry{"conf", []byte("user")}, gzEntry{"extra", []byte("user")}))
	d.publish(nil)
	return d
}

func (d *daemon) put(name, content string) {
	d.t.Helper()
	p := name
	if !filepath.IsAbs(p) {
		p = filepath.Join(d.root, name)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		d.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		d.t.Fatal(err)
	}
}

func (d *daemon) remoteDir() string { return filepath.Join(d.root, "remote", repo.SetPath(testSetID)) }

// archive adds or replaces the archive of a source; data nil means that its backup failed.
func (d *daemon) archive(id string, s model.Source, data []byte) {
	d.t.Helper()
	s.ID, s.Name, s.State = id, id, model.StateProtected
	r := model.SourceResult{Source: s}
	if data == nil {
		r.Source.State = model.StateFailed
	} else {
		d.put(filepath.Join(d.remoteDir(), "a", id+".tar.gz"), string(data))
		r.Archive = &model.ArchiveRecord{SourceID: id, Path: "a/" + id + ".tar.gz", Size: int64(len(data)), RawSize: int64(len(data)), SHA256: repo.Sum(data)}
	}
	for i := range d.set {
		if d.set[i].Source.ID == id {
			d.set[i] = r
			return
		}
	}
	d.set = append(d.set, r)
}

// publish writes the inventory and the commit documents. options are those of volume app_data.
func (d *daemon) publish(options map[string]string) {
	d.t.Helper()
	inspect, err := os.ReadFile(filepath.Join(d.state, "inspect.json"))
	if err != nil {
		d.t.Fatal(err)
	}
	d.publishInventory(strings.Replace(string(inspect), "OLD", oldAnonymous, 1), options)
}

func (d *daemon) publishInventory(containers string, options map[string]string) {
	d.t.Helper()
	volumes := mustJSON(d.t, []map[string]any{
		{"Name": "app_data", "Driver": "local", "Labels": map[string]string{labelComposeProject: "app"}, "Options": options},
		{"Name": oldAnonymous, "Driver": "local", "Labels": map[string]string{labelAnonymousVolume: ""}},
	})
	d.archive("dinv-1", model.Source{Kind: model.KindDockerInventory}, tarGz(d.t, gzEntry{"inventory.json", []byte("{}")},
		gzEntry{"containers.json", []byte(containers)}, gzEntry{"volumes.json", volumes}))
	m := model.Manifest{SetID: testSetID, OS: "linux", Arch: runtime.GOARCH, Complete: true, Results: d.set}
	cs := repo.Checksums{Files: map[string]repo.FileSum{}}
	for _, r := range d.set {
		if r.Archive != nil {
			cs.Files[r.Archive.Path] = repo.FileSum{SHA256: r.Archive.SHA256, Size: r.Archive.Size}
		}
	}
	mb, kb := mustJSON(d.t, m), mustJSON(d.t, cs)
	for name, b := range map[string][]byte{
		repo.MarkerName: mustJSON(d.t, repo.Marker{SetID: testSetID, Tool: "gokupper test"}), repo.ManifestName: mb, repo.ChecksumName: kb,
		repo.CompleteName: mustJSON(d.t, model.Complete{SetID: testSetID, ManifestSHA256: repo.Sum(mb), ChecksumsSHA: repo.Sum(kb)}),
	} {
		d.put(filepath.Join(d.remoteDir(), name), string(b))
	}
}

func (d *daemon) engine(out io.Writer) *Engine {
	d.t.Helper()
	home := filepath.Join(d.root, "home")
	if err := os.MkdirAll(filepath.Join(home, "state"), 0o700); err != nil {
		d.t.Fatal(err)
	}
	tmp, err := sysutil.NewTmp(filepath.Join(home, "tmp"))
	if err != nil {
		d.t.Fatal(err)
	}
	cfg := config.Default()
	cfg.MinFreeDiskMB, cfg.Timeouts.Retries, cfg.Restore.HealthTimeoutSeconds = 0, 0, 2
	rc := rclone.New(":local:", filepath.Join(d.root, "remote"), filepath.Join(d.root, "rclone.conf"), nil)
	rc.Retries = 0
	return &Engine{Cfg: cfg, Home: home, RC: rc, Repo: &repo.Repo{RC: rc}, D: dockerx.New(), Tmp: tmp, Out: out}
}

// restore is one run of `gokupper restore --yes`.
func (d *daemon) restore(o Options) error {
	d.t.Helper()
	o.Yes, o.SetID = true, testSetID
	d.out.Reset()
	return d.engine(&d.out).Run(context.Background(), o)
}

// killedRestore runs a restore in a process of its own, which a hook ends with SIGKILL.
func (d *daemon) killedRestore() {
	d.t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperRestoreProcess$")
	cmd.Env = append(os.Environ(), "GOKUPPER_TEST_ROOT="+d.root)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Exited() {
		d.t.Fatalf("the restore was not killed: %v\n%s", err, out)
	}
}

func TestHelperRestoreProcess(t *testing.T) {
	root := os.Getenv("GOKUPPER_TEST_ROOT")
	if root == "" {
		return // only meaningful when killedRestore starts it
	}
	d := &daemon{t: t, root: root, state: filepath.Join(root, "docker")}
	t.Fatalf("not killed: %v\n%s", d.restore(Options{}), d.out.String())
}

func (d *daemon) must(err error) {
	d.t.Helper()
	if err != nil {
		d.t.Fatalf("restore: %v\n%s", err, d.out.String())
	}
}

// mustKeep is must for a restore that leaves different data in place.
func (d *daemon) mustKeep(err error) {
	d.t.Helper()
	var incomplete *IncompleteError
	if !errors.As(err, &incomplete) || d.report().Result != "incomplete" {
		d.t.Fatalf("err = %v, want an incomplete restore\n%s", err, d.out.String())
	}
}

func (d *daemon) volume(name string) string { return filepath.Join(d.state, "volumes", name, "_data") }

func (d *daemon) anonymous() string {
	d.t.Helper()
	b, err := os.ReadFile(filepath.Join(d.state, "anonymous"))
	if err != nil {
		d.t.Fatal(err)
	}
	return d.volume(strings.TrimSpace(string(b)))
}

func (d *daemon) expect(dir string, want map[string]string) {
	d.t.Helper()
	got := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p)
		rel, _ := filepath.Rel(dir, p)
		got[rel] = string(b)
		return err
	})
	if err != nil {
		d.t.Fatal(err)
	}
	if !maps.Equal(got, want) {
		d.t.Errorf("%s = %v, want %v\n%s", dir, got, want, d.out.String())
	}
}

func (d *daemon) report() restoreReport {
	d.t.Helper()
	b, err := os.ReadFile(filepath.Join(d.root, "home", "state", ReportName))
	if err != nil {
		d.t.Fatal(err)
	}
	var r restoreReport
	if err := json.Unmarshal(b, &r); err != nil {
		d.t.Fatal(err)
	}
	return r
}

func (d *daemon) says(want ...string) {
	d.t.Helper()
	for _, w := range want {
		if !strings.Contains(d.out.String(), w) {
			d.t.Errorf("the output does not mention %q:\n%s", w, d.out.String())
		}
	}
}

var backedUp = map[string]string{"conf": "user", "extra": "user"}

// with returns the backed-up files plus some others.
func with(more map[string]string) map[string]string {
	m := maps.Clone(backedUp)
	maps.Copy(m, more)
	return m
}

func TestImageDefaultsNeverReplaceTheBackup(t *testing.T) {
	d := newDaemon(t)
	d.must(d.restore(Options{}))
	d.expect(d.volume("app_data"), backedUp)
	// An anonymous volume exists only after Docker has filled it. The file that the backup does
	// not have stays, and is reported.
	d.expect(d.anonymous(), with(map[string]string{"sample": "image"}))
	r := d.report()
	if len(r.Kept) != 0 || len(r.ImageFiles) != 1 || r.ImageFiles["vol-2"].Count != 1 {
		t.Errorf("report = %+v", r)
	}
	d.says("NOT IN THE BACKUP: volume vol-2", "/sample")
}

func TestExistingVolumeFilesAreKeptAndReported(t *testing.T) {
	for _, known := range []bool{true, false} {
		t.Run(fmt.Sprintf("docker knows the volume=%v", known), func(t *testing.T) {
			d := newDaemon(t)
			d.put(d.volume("app_data")+"/conf", "live")
			d.put(d.volume("app_data")+"/mine", "live")
			if known {
				d.put("docker/known/app_data", "earlier")
			}
			d.mustKeep(d.restore(Options{}))
			d.expect(d.volume("app_data"), map[string]string{"conf": "live", "mine": "live", "extra": "user"})
			if k := d.report().Kept["vol-1"]; k.Count != 1 || k.Examples[0] != d.volume("app_data")+"/conf" {
				t.Errorf("kept = %+v", k)
			}
			d.must(d.restore(Options{Overwrite: true}))
			d.expect(d.volume("app_data"), with(map[string]string{"mine": "live"}))
		})
	}
}

func TestVolumeThatIsEmptyInTheBackup(t *testing.T) {
	d := newDaemon(t)
	d.archive("vol-1", model.Source{Kind: model.KindVolume, Volume: "app_data"}, tarGz(t))
	d.publish(nil)
	d.must(d.restore(Options{}))
	d.expect(d.volume("app_data"), map[string]string{"conf": "image", "sample": "image"})
	if f := d.report().ImageFiles["vol-1"]; f.Count != 2 {
		t.Errorf("image files = %+v", f)
	}
	d.says("NOT IN THE BACKUP: volume vol-1")
}

func TestBindVolumeIsFilledInItsDirectory(t *testing.T) {
	d := newDaemon(t)
	device := filepath.Join(d.root, "srv", "device")
	d.publish(map[string]string{"type": "none", "o": "bind", "device": device})
	d.must(d.restore(Options{}))
	d.expect(device, backedUp)
	d.expect(d.volume("app_data"), map[string]string{}) // hidden below the mount once a container runs
}

// Finding 1: the compose file of the host wants the volume in a directory with live data.
func TestLiveDirectoryOfADifferentComposeFileIsUntouched(t *testing.T) {
	d := newDaemon(t)
	live := filepath.Join(d.root, "srv", "live")
	d.put(live+"/precious", "live")
	d.put("docker/host-device", live)
	d.put("docker/config.json", `{"volumes":{"data":{"name":"app_data","driver_opts":{"type":"none","o":"bind","device":"`+live+`"}}}}`)
	d.must(d.restore(Options{}))
	d.expect(live, map[string]string{"precious": "live"})
	d.expect(d.volume("app_data"), backedUp)
	d.says("configures volume app_data", live)
}

// Finding 2: a link inside a volume must not lead a restore out of it.
func TestSymlinksInVolumesAreNotFollowed(t *testing.T) {
	database := func(d *daemon) {
		meta := gzEntry{"meta.json", []byte(`{}`)}
		d.archive("db-1", model.Source{Kind: model.KindSQLite, Volume: oldAnonymous, Path: "/x/db/app.db", Meta: map[string]string{"volume_relpath": "/db/app.db"}},
			tarGz(t, meta, gzEntry{"database.sqlite", sqliteDB(t)}))
	}
	files := tarGz(t, gzEntry{"db/app.db", []byte("user")}, gzEntry{"db/new", []byte("user")})
	for _, tc := range []struct {
		name  string
		setup func(d *daemon, outside string)
		opts  Options
	}{
		{"database, link from the image", func(d *daemon, outside string) {
			d.archive("vol-2", model.Source{Kind: model.KindVolume, Volume: oldAnonymous}, nil)
			database(d)
			os.Symlink(outside, d.state+"/anon-image/db")
		}, Options{}},
		{"database, --overwrite", func(d *daemon, outside string) {
			d.archive("vol-2", model.Source{Kind: model.KindVolume, Volume: oldAnonymous}, nil)
			database(d)
			os.Symlink(outside, d.state+"/anon-image/db")
		}, Options{Overwrite: true}},
		{"files, link from the image", func(d *daemon, outside string) {
			d.archive("vol-2", model.Source{Kind: model.KindVolume, Volume: oldAnonymous}, files)
			os.Symlink(outside, d.state+"/anon-image/db")
		}, Options{}},
		{"files, link in an existing volume", func(d *daemon, outside string) {
			d.archive("vol-1", model.Source{Kind: model.KindVolume, Volume: "app_data"}, files)
			d.put("docker/known/app_data", "earlier")
			d.put(d.volume("app_data")+"/mine", "live")
			os.Symlink(outside, d.volume("app_data")+"/db")
		}, Options{}},
		{"volume directory is a link", func(d *daemon, outside string) {
			d.put("docker/known/app_data", "earlier")
			os.MkdirAll(filepath.Dir(d.volume("app_data")), 0o755)
			os.Symlink(outside, d.volume("app_data"))
		}, Options{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDaemon(t)
			outside := filepath.Join(d.root, "outside")
			before := map[string]string{"app.db": "live", "app.db-wal": "live", "app.db-shm": "live"}
			for name, content := range before {
				d.put(filepath.Join(outside, name), content)
			}
			tc.setup(d, outside)
			d.publish(nil)
			err := d.restore(tc.opts)
			d.expect(outside, before)
			var incomplete *IncompleteError
			if err == nil || errors.As(err, &incomplete) {
				t.Errorf("err = %v, want a refusal\n%s", err, d.out.String())
			}
		})
	}
}

// Finding 3: after an interruption, the containers of this moment say nothing about who has written
// to a volume. The hook kills the restore right after Docker has created the volumes.
func TestKilledRestoreNeverTouchesNewerData(t *testing.T) {
	for _, resume := range []bool{true, false} {
		t.Run(fmt.Sprintf("resume=%v", resume), func(t *testing.T) {
			d := newDaemon(t)
			d.put("docker/hooks/created", "kill -9 $PPID; exit 0\n")
			d.killedRestore()
			os.Remove(filepath.Join(d.state, "hooks", "created"))
			// A container ran, wrote these files and was removed. Another one was only created.
			d.put(d.volume("app_data")+"/written", "live")
			d.put(d.anonymous()+"/written", "live")
			d.mustKeep(d.restore(Options{Resume: resume})) // the image files of the anonymous volume stay
			for _, dir := range []string{d.volume("app_data"), d.anonymous()} {
				if b, err := os.ReadFile(dir + "/written"); err != nil || string(b) != "live" {
					t.Errorf("data written to %s after the interruption is gone: %q, %v", dir, b, err)
				}
			}
			d.expect(d.volume("app_data"), with(map[string]string{"written": "live"}))
		})
	}
}

// The volume of a container that was created by the restore itself is not user data when the
// restore continues, but only as long as nobody has used it.
func TestInterruptedAnonymousVolume(t *testing.T) {
	for _, resume := range []bool{true, false} {
		for _, used := range []bool{false, true} {
			t.Run(fmt.Sprintf("resume=%v used=%v", resume, used), func(t *testing.T) {
				d := newDaemon(t)
				archive := filepath.Join(d.remoteDir(), "a", "vol-2.tar.gz")
				good, err := os.ReadFile(archive)
				if err != nil {
					t.Fatal(err)
				}
				d.put(archive, strings.Repeat("x", len(good)))
				if err := d.restore(Options{}); err == nil {
					t.Fatalf("a damaged archive was restored:\n%s", d.out.String())
				}
				d.put(archive, string(good))
				want := with(map[string]string{"sample": "image"})
				if used {
					d.put(d.anonymous()+"/conf", "IMAGE") // same size as the image file
					want["conf"] = "IMAGE"
				}
				if err := d.restore(Options{Resume: resume}); used {
					d.mustKeep(err)
				} else {
					d.must(err)
				}
				d.expect(d.anonymous(), want)
				if got := d.report().Kept["vol-2"].Count; (got == 1) != used {
					t.Errorf("%d kept files, used = %v", got, used)
				}
			})
		}
	}
}

// Finding 4: a source counts as restored only as long as its data is where it was restored to.
func TestResumeNoticesARecreatedVolume(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change string // run by the operator after the failure
	}{
		{"named", `rm -r "$S/volumes/app_data"; new app_data`},
		{"emptied", `rm -r "$S/volumes/app_data/_data"/*`},
		{"removed", `rm -r "$S/volumes/app_data" "$S/known/app_data"`},
		{"anonymous", `rm "$S/containers/app-web-1"; rm -r "$S/volumes/$(cat "$S/anonymous")" "$S/known/$(cat "$S/anonymous")"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDaemon(t)
			d.put("docker/hooks/start", "exit 1\n")
			if err := d.restore(Options{}); err == nil {
				t.Fatal("the application must not start here")
			}
			d.expect(d.volume("app_data"), backedUp)
			d.put("docker/hooks/start", "")
			script := volumeDocker[:strings.Index(volumeDocker, `case "$1 $2" in`)] + tc.change
			if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			d.must(d.restore(Options{Resume: true}))
			d.expect(d.volume("app_data"), backedUp)
			d.expect(d.anonymous(), with(map[string]string{"sample": "image"}))
			d.says("restoring it again", "skip (already restored)")
		})
	}
}

// Finding 5: the data must not end up in a volume that no container uses.
func TestUnknownAnonymousVolumeFailsTheRestore(t *testing.T) {
	for name, hook := range map[string]string{
		"inspect fails":       "echo 'daemon is busy' >&2; exit 1\n",
		"inspect is not JSON": "echo '[]'; exit 0\n",
	} {
		t.Run(name, func(t *testing.T) {
			d := newDaemon(t)
			d.put("docker/hooks/inspect", hook)
			err := d.restore(Options{})
			if err == nil || !strings.Contains(err.Error(), "container app-web-1") {
				t.Errorf("err = %v\n%s", err, d.out.String())
			}
			if _, err := os.Stat(d.volume(oldAnonymous)); !os.IsNotExist(err) {
				t.Errorf("the data went to a volume with the old name: %v", err)
			}
			os.Remove(filepath.Join(d.state, "hooks", "inspect"))
			// Nobody recorded what was in the new volume, so its files count as existing data.
			d.mustKeep(d.restore(Options{Resume: true}))
		})
	}
	t.Run("single source without its container", func(t *testing.T) {
		d := newDaemon(t)
		if err := d.restore(Options{SourceID: "vol-2"}); err == nil || !strings.Contains(err.Error(), "create it first") {
			t.Errorf("err = %v\n%s", err, d.out.String())
		}
	})
}

// Leftover sidecars would be applied to the restored database. Without --overwrite they stay.
func TestSQLiteSidecarsAreNotDeletedWithoutOverwrite(t *testing.T) {
	d := newDaemon(t)
	db := sqliteDB(t)
	d.archive("db-1", model.Source{Kind: model.KindSQLite, Volume: "app_data", Path: "/x/app.db", Meta: map[string]string{"volume_relpath": "/app.db"}},
		tarGz(t, gzEntry{"meta.json", []byte(`{}`)}, gzEntry{"database.sqlite", db}))
	d.publish(nil)
	d.put("docker/known/app_data", "earlier")
	d.put(d.volume("app_data")+"/app.db-journal", "live")
	if err := d.restore(Options{}); err == nil || !strings.Contains(err.Error(), "app.db-journal") {
		t.Fatalf("err = %v\n%s", err, d.out.String())
	}
	d.expect(d.volume("app_data"), with(map[string]string{"app.db-journal": "live"}))
	d.must(d.restore(Options{Overwrite: true}))
	d.expect(d.volume("app_data"), with(map[string]string{"app.db": string(db)}))
}

func TestComposeMustKeepTheVolume(t *testing.T) {
	d := newDaemon(t)
	d.put("docker/hooks/created", `rm -r "$S/volumes/app_data"; new app_data`+"\n")
	if err := d.restore(Options{}); err == nil || !strings.Contains(err.Error(), "replaced volume app_data") {
		t.Fatalf("err = %v\n%s", err, d.out.String())
	}
}

func TestVolumesKeepTheirLabelsAndOptions(t *testing.T) {
	d := newDaemon(t)
	e := d.engine(io.Discard)
	e.vols = map[string]dockerx.Volume{oldAnonymous: {Driver: "local", Labels: map[string]string{labelAnonymousVolume: "", "team": "a=b,c"}, Options: map[string]string{"o": "size=1"}}}
	if err := e.createVolume(context.Background(), oldAnonymous); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(d.state, "log"))
	if want := "volume create --driver=local --opt=o=size=1 --label=team=a=b,c " + oldAnonymous + "\n"; err != nil || string(b) != want {
		t.Errorf("docker %q, want %q (%v)", b, want, err)
	}
	for _, name := range []string{"--privileged", "../../etc", ""} {
		if _, err := e.volumeForRestore(context.Background(), model.Source{Kind: model.KindVolume, Volume: name}); err == nil {
			t.Errorf("volume name %q was accepted", name)
		}
	}
}

// A source of a kind that a newer version introduced has an archive but no phase.
func TestUnknownKindIsReported(t *testing.T) {
	d := newDaemon(t)
	d.archive("new-1", model.Source{Kind: "hologram"}, []byte("x"))
	d.publish(nil)
	var incomplete *IncompleteError
	if err := d.restore(Options{}); !errors.As(err, &incomplete) {
		t.Fatalf("err = %v\n%s", err, d.out.String())
	}
	d.says("NOT RESTORED: hologram new-1")
}

// Finding 6: the manifest claims to be complete before the set is committed.
func TestUncommittedSetIsNotAProof(t *testing.T) {
	d := newDaemon(t)
	if err := os.Remove(filepath.Join(d.remoteDir(), repo.CompleteName)); err != nil {
		t.Fatal(err)
	}
	d.must(d.restore(Options{AllowIncomplete: true}))
	if d.report().SetComplete {
		t.Error("a set without complete.json is recorded as complete")
	}
	d.says("INCOMPLETE")
}

// ---- second review ----

// Finding 1: whoever starts a container after `compose create` owns what is in its volume.
func TestStartedContainerOwnsItsAnonymousVolume(t *testing.T) {
	anon := `"$S/volumes/$(cat "$S/anonymous")/_data/conf"`
	for name, hooks := range map[string]map[string]string{
		"before the record":       {"created": "echo running > \"$S/containers/app-web-1\"; echo live > " + anon + "\n"},
		"after the record":        {"rclone": "live"},
		"after an earlier record": {"later": "live"},
	} {
		t.Run(name, func(t *testing.T) {
			d := newDaemon(t)
			if h := hooks["created"]; h != "" {
				d.put("docker/hooks/created", h)
			}
			if hooks["rclone"] != "" { // the container starts while the archive is downloaded
				real, err := exec.LookPath("rclone")
				if err != nil {
					t.Fatal(err)
				}
				d.put("bin/rclone", "#!/bin/sh\nS="+d.state+"\ncase \"$*\" in *cat*vol-2*) echo exited > \"$S/containers/app-web-1\" ;; esac\nexec "+real+" \"$@\"\n")
				os.Chmod(filepath.Join(d.root, "bin", "rclone"), 0o755)
			}
			if hooks["later"] != "" {
				archive := filepath.Join(d.remoteDir(), "a", "vol-2.tar.gz")
				good, _ := os.ReadFile(archive)
				d.put(archive, strings.Repeat("x", len(good)))
				if err := d.restore(Options{}); err == nil {
					t.Fatal("a damaged archive was restored")
				}
				d.put(archive, string(good))
				// Another daemon with a volume of the same name proves nothing about this one.
				d.put("docker/daemon", "daemon-2")
			}
			d.mustKeep(d.restore(Options{Resume: hooks["later"] != ""}))
			if b, _ := os.ReadFile(d.anonymous() + "/conf"); string(b) == "user" {
				t.Errorf("existing data was replaced\n%s", d.out.String())
			}
			if d.report().Kept["vol-2"].Count != 1 {
				t.Errorf("kept = %+v", d.report().Kept)
			}
		})
	}
}

// Finding 2: the containers must see the restored data where they saw it before.
func TestContainerMustUseTheRestoredVolume(t *testing.T) {
	const good = `{"Type":"volume","Name":"app_data","Destination":"/data"},{"Type":"volume","Name":"OLD","Destination":"/anon"}`
	for _, tc := range []struct{ name, mounts, hostConfig, want string }{
		{"other volume", strings.Replace(good, "app_data", "app_other", 1), "", "app_other"},
		{"no volume", `{"Type":"volume","Name":"OLD","Destination":"/anon"}`, "", "/data"},
		{"other subpath", good, `"Mounts":[{"Type":"volume","Source":"app_data","Target":"/data","VolumeOptions":{"Subpath":"new"}}]`, "new"},
		{"hidden by a bind mount", good + `,{"Type":"bind","Source":"/srv","Destination":"/data/extra"}`, "", "/data/extra"},
		{"hidden by a tmpfs", good, `"Tmpfs":{"/data/extra":""}`, "/data/extra"},
		{"unchanged", good, `"Tmpfs":{"/run":""}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDaemon(t)
			d.put("docker/now.json", `[{"Id":"c1","Name":"/app-web-1","State":{},"Config":{"Image":"app","Labels":{"com.docker.compose.project":"app"}},"HostConfig":{`+tc.hostConfig+`},"Mounts":[`+tc.mounts+`]}]`)
			err := d.restore(Options{})
			log, _ := os.ReadFile(filepath.Join(d.state, "log"))
			if tc.want == "" {
				d.must(err)
				return
			}
			if err == nil || !strings.Contains(err.Error(), "app-web-1") || !strings.Contains(err.Error(), "app_data") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want container, volume and %q", err, tc.want)
			}
			if strings.Contains(string(log), "\nstart ") {
				t.Errorf("a container was started:\n%s", log)
			}
		})
	}
}

func TestContainersThatSharedAnAnonymousVolumeMustStillShareIt(t *testing.T) {
	d := newDaemon(t)
	web, err := os.ReadFile(filepath.Join(d.state, "inspect.json"))
	if err != nil {
		t.Fatal(err)
	}
	one := strings.TrimSuffix(strings.TrimPrefix(string(web), "["), "]")
	worker := strings.NewReplacer(`"c1"`, `"c2"`, "app-web-1", "app-worker-1").Replace(one)
	d.put("docker/inspect.json", "["+one+","+worker+"]")
	// publish writes this inventory; the host then answers for each container.
	raw := strings.ReplaceAll("["+one+","+worker+"]", "OLD", oldAnonymous)
	d.publishInventory(raw, nil)
	d.put("docker/hooks/inspect", `case "$last" in
app-worker-1) echo '`+strings.Replace("["+worker+"]", "OLD", strings.Repeat("c", 64), 1)+`'; exit 0 ;;
app-web-1) echo '[`+one+`]' | sed "s/OLD/$(cat "$S/anonymous")/"; exit 0 ;;
esac
`)
	d.put("docker/hooks/created", "echo created > \"$S/containers/app-worker-1\"\n")
	if err := d.restore(Options{}); err == nil || !strings.Contains(err.Error(), "app-worker-1") || !strings.Contains(err.Error(), "/anon") {
		t.Fatalf("err = %v\n%s", err, d.out.String())
	}
}

// Finding 3: --resume looks at the files, and never replaces what somebody changed meanwhile.
func TestResumeCompletesFinishedSources(t *testing.T) {
	for _, overwrite := range []bool{false, true} {
		t.Run(fmt.Sprintf("overwrite=%v", overwrite), func(t *testing.T) {
			d := newDaemon(t)
			project := filepath.Join(d.root, "srv", "project")
			member := func(name string) string { return strings.TrimPrefix(project, "/") + "/" + name }
			d.archive("proj-1", model.Source{Kind: model.KindProject, Path: project}, tarGz(t, gzEntry{member("a"), []byte("user")}, gzEntry{member("b"), []byte("user")}))
			d.publish(nil)
			d.put("docker/hooks/start", "exit 1\n")
			if err := d.restore(Options{Overwrite: overwrite}); err == nil {
				t.Fatal("the application must not start here")
			}
			d.put("docker/hooks/start", "")
			for _, lost := range []string{d.volume("app_data") + "/extra", project + "/a"} {
				if err := os.Remove(lost); err != nil {
					t.Fatal(err)
				}
			}
			d.put(d.volume("app_data")+"/conf", "changed since")
			d.mustKeep(d.restore(Options{Resume: true, Overwrite: overwrite}))
			d.expect(d.volume("app_data"), map[string]string{"conf": "changed since", "extra": "user"})
			d.expect(project, map[string]string{"a": "user", "b": "user"})
			if k := d.report().Kept; len(k) != 1 || k["vol-1"].Count != 1 {
				t.Errorf("kept = %+v", k)
			}
		})
	}
}

// Finding 4: a write-ahead log next to an identical database holds transactions of its own.
func TestSQLiteWithActiveLogIsNotIdentical(t *testing.T) {
	database := func(t *testing.T) (*daemon, []byte) {
		d, db := newDaemon(t), sqliteDB(t)
		d.archive("db-1", model.Source{Kind: model.KindSQLite, Volume: "app_data", Path: "/x/app.db", Meta: map[string]string{"volume_relpath": "/app.db"}},
			tarGz(t, gzEntry{"meta.json", []byte(`{}`)}, gzEntry{"database.sqlite", db}))
		d.publish(nil)
		d.put("docker/known/app_data", "earlier")
		d.put(d.volume("app_data")+"/app.db", string(db))
		return d, db
	}
	for _, suffix := range []string{"-wal", "-journal"} {
		d, _ := database(t)
		d.put(d.volume("app_data")+"/app.db"+suffix, "transactions")
		d.mustKeep(d.restore(Options{}))
		if d.report().Kept["db-1"].Count != 1 {
			t.Errorf("%s: kept = %+v", suffix, d.report().Kept)
		}
	}
	d, _ := database(t)
	d.put(d.volume("app_data")+"/app.db-wal", "") // checkpointed: nothing in it
	d.must(d.restore(Options{}))

	t.Run("in use", func(t *testing.T) {
		d, db := database(t)
		d.put(d.volume("app_data")+"/app.db", "live")
		d.put(d.volume("app_data")+"/app.db-wal", "live")
		d.put("docker/containers/other", "running")
		err := d.restore(Options{Overwrite: true})
		if err == nil || !strings.Contains(err.Error(), "running") {
			t.Fatalf("err = %v\n%s", err, d.out.String())
		}
		d.expect(d.volume("app_data"), with(map[string]string{"app.db": "live", "app.db-wal": "live"}))
		d.put("docker/containers/other", "exited")
		d.must(d.restore(Options{Overwrite: true}))
		d.expect(d.volume("app_data"), with(map[string]string{"app.db": string(db)}))
	})
}

// Finding 6: tar would link the new name to the file that was kept.
func TestHardLinkToAKeptFileIsNotCreated(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "a"), []byte("backup"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"b", "b*[c]"} {
		if err := os.Link(filepath.Join(src, "a"), filepath.Join(src, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(src, "bx[c]"), []byte("other"), 0o644); err != nil {
		t.Fatal(err)
	}
	archive, err := exec.Command("tar", "-C", src, "-cz", "./a", "./b", "./b*[c]", "./bx[c]").Output()
	if err != nil {
		t.Fatal(err)
	}
	d := newDaemon(t)
	d.archive("vol-1", model.Source{Kind: model.KindVolume, Volume: "app_data"}, archive)
	d.publish(nil)
	d.put("docker/known/app_data", "earlier")
	d.put(d.volume("app_data")+"/a", "live")
	d.mustKeep(d.restore(Options{}))
	d.expect(d.volume("app_data"), map[string]string{"a": "live", "bx[c]": "other"})
	d.says("NOT RESTORED: volume vol-1", "hard link", d.volume("app_data")+"/b")
	d.mustKeep(d.restore(Options{})) // the same again, now that nothing else is missing
	d.expect(d.volume("app_data"), map[string]string{"a": "live", "bx[c]": "other"})
	d.must(d.restore(Options{Overwrite: true}))
	d.expect(d.volume("app_data"), map[string]string{"a": "backup", "b": "backup", "b*[c]": "backup", "bx[c]": "other"})
}

// Two databases in an anonymous volume whose image has files in their place, next to its archive.
func TestSQLiteInAnonymousVolumeReplacesImageFiles(t *testing.T) {
	d, db := newDaemon(t), sqliteDB(t)
	want := with(map[string]string{"sample": "image"})
	for _, name := range []string{"one.db", "sub/two.db"} {
		d.put("docker/anon-image/"+name, "image")
		d.archive(name[:3], model.Source{Kind: model.KindSQLite, Volume: oldAnonymous, Path: "/x/" + name, Meta: map[string]string{"volume_relpath": "/" + name}},
			tarGz(t, gzEntry{"meta.json", []byte(`{}`)}, gzEntry{"database.sqlite", db}))
		want[name] = string(db)
	}
	d.publish(nil)
	d.must(d.restore(Options{}))
	d.expect(d.anonymous(), want)
}

// `docker compose run` and removed services leave stopped containers behind. Compose does not create
// them again, which must not stop the restore of everything else.
func TestStoppedLeftoverContainerDoesNotBlockTheRestore(t *testing.T) {
	d := newDaemon(t)
	inspect, err := os.ReadFile(filepath.Join(d.state, "inspect.json"))
	if err != nil {
		t.Fatal(err)
	}
	leftover := strings.Repeat("c", 64)
	d.archive("vol-3", model.Source{Kind: model.KindVolume, Volume: leftover}, tarGz(t, gzEntry{"old", []byte("user")}))
	web := strings.Replace(strings.TrimSpace(string(inspect)), "OLD", oldAnonymous, 1)
	d.publishInventory(strings.TrimSuffix(web, "]")+`,{"Id":"c9","Name":"/app-run-1","State":{"Running":false},"Config":{"Image":"app","Labels":{"com.docker.compose.project":"app"}},"Mounts":[{"Type":"volume","Name":"`+leftover+`","Destination":"/anon"}]}]`, nil)
	d.must(d.restore(Options{}))
	d.expect(d.volume(leftover), map[string]string{"old": "user"})
	d.says("MANUAL ACTION: the data of anonymous volume "+leftover, "app-run-1 at /anon", "MANUAL ACTION: container app-run-1")
}

// The backup of a database never is byte for byte the database itself. That is no difference.
func TestUnchangedDatabaseIsNotReportedAsKept(t *testing.T) {
	d := newDaemon(t)
	live := filepath.Join(d.volume("app_data"), "app.db")
	d.put("docker/known/app_data", "earlier")
	d.put(live, "")
	sql := func(db, script string) {
		t.Helper()
		if out, err := exec.Command("sqlite3", db, script).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	sql(live, "pragma journal_mode=wal; create table t(a); insert into t values(1); update t set a=2")
	copied := filepath.Join(d.root, "copy.db")
	sql(live, ".backup main "+copied)
	a, _ := os.ReadFile(live)
	b, err := os.ReadFile(copied)
	if err != nil || string(a) == string(b) {
		t.Fatalf("the fixture shows no difference: %v", err)
	}
	d.archive("db-1", model.Source{Kind: model.KindSQLite, Volume: "app_data", Path: "/x/app.db", Meta: map[string]string{"volume_relpath": "/app.db"}},
		tarGz(t, gzEntry{"meta.json", []byte(`{}`)}, gzEntry{"database.sqlite", b}))
	d.publish(nil)
	d.must(d.restore(Options{}))
	sql(live, "update t set a=3")
	d.mustKeep(d.restore(Options{}))
}

// ---- third review ----

// container is an entry of `docker inspect`. OLD in a mount stands for the new anonymous volume.
func container(name string, running bool, mounts ...string) string {
	return fmt.Sprintf(`{"Id":"%s-id","Name":"/%s","State":{"Running":%v},"Config":{"Image":"app","Labels":{"com.docker.compose.project":"app"}},"Mounts":[%s]}`, name, name, running, strings.Join(mounts, ","))
}

func volumeAt(name, dest string) string {
	return fmt.Sprintf(`{"Type":"volume","Name":"%s","Destination":"%s"}`, name, dest)
}

func bindAt(source, dest string) string {
	return fmt.Sprintf(`{"Type":"bind","Source":"%s","Destination":"%s"}`, source, dest)
}

// now makes `compose create` bring up a container with other mounts than in the backup.
func (d *daemon) now(name string, mounts ...string) {
	d.put("docker/now/"+name+".json", "["+container(name, false, mounts...)+"]")
}

func (d *daemon) refused(err error, want ...string) {
	d.t.Helper()
	var incomplete *IncompleteError
	if err == nil || errors.As(err, &incomplete) {
		d.t.Fatalf("err = %v, want a refusal\n%s", err, d.out.String())
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			d.t.Errorf("err = %v, want %q", err, w)
		}
	}
}

const secondAnonymous = "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"

// 1: two volumes of the backup must not be merged into one.
func TestTwoVolumesNeverShareATarget(t *testing.T) {
	two := func(t *testing.T) *daemon {
		d := newDaemon(t)
		d.archive("vol-3", model.Source{Kind: model.KindVolume, Volume: secondAnonymous}, tarGz(t, gzEntry{"conf", []byte("worker")}))
		d.publishInventory("["+container("app-web-1", true, volumeAt("app_data", "/data"), volumeAt(oldAnonymous, "/anon"))+","+
			container("app-worker-1", true, volumeAt(secondAnonymous, "/anon"))+"]", nil)
		return d
	}
	t.Run("anonymous", func(t *testing.T) {
		d := two(t)
		d.now("app-worker-1", volumeAt("OLD", "/anon"))
		d.refused(d.restore(Options{}), oldAnonymous, secondAnonymous)
		d.expect(d.anonymous(), map[string]string{"conf": "image", "sample": "image"})
	})
	t.Run("anonymous and named", func(t *testing.T) {
		d := two(t)
		d.now("app-worker-1", volumeAt("app_data", "/anon"))
		d.refused(d.restore(Options{Overwrite: true}), "app_data", secondAnonymous)
		d.expect(d.volume("app_data"), backedUp)
	})
	t.Run("named volumes in one directory", func(t *testing.T) {
		d := newDaemon(t)
		dir := filepath.Join(d.root, "srv", "shared")
		d.archive("vol-3", model.Source{Kind: model.KindVolume, Volume: "app_two"}, tarGz(t, gzEntry{"conf", []byte("two")}))
		d.publish(nil)
		d.put(dir+"/mine", "live")
		for _, v := range []string{"app_data", "app_two"} {
			d.put("docker/known/"+v, "earlier")
			d.put("docker/device/"+v, dir)
		}
		d.refused(d.restore(Options{Overwrite: true}), "app_data", "app_two", dir)
		d.expect(dir, map[string]string{"mine": "live"})
	})
}

// 3: the temporary copy takes a while. The hook acts as soon as it exists.
func TestSQLiteTargetIsCheckedRightBeforeWriting(t *testing.T) {
	whileCopying := func(action string) string {
		return `for t in "$S"/volumes/*/_data/.gokupper-restore-*; do if [ -f "$t" ]; then ` + action + `; fi; done` + "\n"
	}
	for _, tc := range []struct {
		name, volume, action string
		opts                 Options
		live                 string // file that has to survive
	}{
		{"image file changed", oldAnonymous, `echo live > "$(dirname "$t")/app.db"`, Options{}, "app.db"},
		{"changed, --overwrite", "app_data", `echo live > "$(dirname "$t")/app.db"`, Options{Overwrite: true}, "app.db"},
		{"log appeared, --overwrite", "app_data", `echo live > "$(dirname "$t")/app.db-wal"`, Options{Overwrite: true}, "app.db-wal"},
		{"log appeared, no database", "app_data", `echo live > "$(dirname "$t")/app.db-wal"`, Options{}, "app.db-wal"},
		{"container started, --overwrite", "app_data", `echo live > "$(dirname "$t")/app.db-shm"; echo running > "$S/containers/other"`, Options{Overwrite: true}, "app.db-shm"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDaemon(t)
			d.put("docker/anon-image/app.db", "image")
			d.archive("db-1", model.Source{Kind: model.KindSQLite, Volume: tc.volume, Path: "/x/app.db", Meta: map[string]string{"volume_relpath": "/app.db"}},
				tarGz(t, gzEntry{"meta.json", []byte(`{}`)}, gzEntry{"database.sqlite", sqliteDB(t)}))
			d.publish(nil)
			if tc.opts.Overwrite {
				d.put("docker/known/app_data", "earlier")
				d.put(d.volume("app_data")+"/app.db", "before")
			}
			d.put("docker/hooks/ps", whileCopying(tc.action))
			d.refused(d.restore(tc.opts), "db-1")
			dir := d.volume("app_data")
			if tc.volume == oldAnonymous {
				dir = d.anonymous()
			}
			if b, _ := os.ReadFile(filepath.Join(dir, tc.live)); string(b) != "live\n" {
				t.Errorf("%s = %q\n%s", tc.live, b, d.out.String())
			}
		})
	}
}

// 4: restored files are of no use to a container that looks somewhere else.
func TestBindMountsMustUseTheRestoredSource(t *testing.T) {
	for _, tc := range []struct {
		name, dest string
		now        func(project string) []string
		want       bool // refusal
	}{
		{"other source", "/app", func(p string) []string { return []string{bindAt(p+"-new", "/app")} }, true},
		{"other source below a volume", "/data/up", func(p string) []string { return []string{bindAt(p+"-new", "/data/up")} }, true},
		{"mount removed", "/app", func(p string) []string { return nil }, true},
		{"same directory through a link", "/app", func(p string) []string { return []string{bindAt(p+"-link", "/app")} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDaemon(t)
			project := filepath.Join(d.root, "srv", "project")
			d.archive("proj-1", model.Source{Kind: model.KindProject, Path: project}, tarGz(t, gzEntry{strings.TrimPrefix(project, "/") + "/a", []byte("user")}))
			d.put(project+"-new/x", "")
			os.Symlink(project, project+"-link")
			others := []string{volumeAt("app_data", "/data"), volumeAt(oldAnonymous, "/anon")}
			d.publishInventory("["+container("app-web-1", true, append(others, bindAt(project, tc.dest), bindAt("/var/run/docker.sock", "/sock"))...)+"]", nil)
			d.now("app-web-1", append([]string{volumeAt("app_data", "/data"), volumeAt("OLD", "/anon")}, tc.now(project)...)...)
			err := d.restore(Options{})
			if !tc.want {
				d.must(err)
				return
			}
			d.refused(err, "container app-web-1", project, tc.dest)
			if log, _ := os.ReadFile(filepath.Join(d.state, "log")); strings.Contains(string(log), "\nstart ") {
				t.Errorf("a container was started:\n%s", log)
			}
		})
	}
}

// 4, 10: an inactive profile or a finished `compose run`. The rest is restored and started.
func TestContainerThatDoesNotComeBackIsNamed(t *testing.T) {
	d := newDaemon(t)
	d.archive("vol-3", model.Source{Kind: model.KindVolume, Volume: secondAnonymous}, tarGz(t, gzEntry{"old", []byte("user")}))
	d.publishInventory("["+container("app-web-1", true, volumeAt("app_data", "/data"), volumeAt(oldAnonymous, "/anon"))+","+
		container("app-job-1", true, volumeAt(secondAnonymous, "/anon"), volumeAt("app_data", "/data"))+"]", nil)
	d.mustKeep(d.restore(Options{}))
	d.expect(d.volume(secondAnonymous), map[string]string{"old": "user"})
	d.says("NOT RESTORED: container app-job-1", "MANUAL ACTION: the data of anonymous volume "+secondAnonymous, "[start] app-web-1 healthy")
	if m := d.report().Missing; len(m) != 1 || m[0].Name != "app-job-1" {
		t.Errorf("missing = %+v", m)
	}
}

// 10: a newer image no longer declares the VOLUME.
func TestRemovedImageVolumeKeepsItsDataAside(t *testing.T) {
	d := newDaemon(t)
	d.now("app-web-1", volumeAt("app_data", "/data"))
	d.must(d.restore(Options{}))
	d.expect(d.volume(oldAnonymous), backedUp)
	d.says("MANUAL ACTION: the data of anonymous volume "+oldAnonymous, "app-web-1 at /anon")
}

// 9: a new mount in a place where the backup has nothing.
func TestMountThatHidesNothingIsOnlyNoted(t *testing.T) {
	d := newDaemon(t)
	d.now("app-web-1", volumeAt("app_data", "/data"), volumeAt("OLD", "/anon"), `{"Type":"tmpfs","Destination":"/data/cache"}`)
	d.must(d.restore(Options{}))
	d.says("WARNING: container app-web-1", "/data/cache")
}

// 5: with counters that disagree, SQLite takes the size of the file for the number of pages.
func TestSameDatabaseComparesTheValidityOfTheHeader(t *testing.T) {
	dir := t.TempDir()
	db := sqliteDB(t)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	compare := func(change func(b []byte)) bool {
		b := []byte(string(db))
		change(b)
		os.WriteFile(filepath.Join(dir, "a"), b, 0o600)
		os.WriteFile(filepath.Join(dir, "b"), db, 0o600)
		return sameDatabase(root, "a", filepath.Join(dir, "b"))
	}
	if !compare(func(b []byte) { b[27]++; b[95]++ }) {
		t.Error("another number of writes is no difference")
	}
	if compare(func(b []byte) { b[27]++ }) {
		t.Error("only one database has a valid page count")
	}
	if compare(func(b []byte) { b[31]++ }) {
		t.Error("different page counts")
	}
}

type hookReader struct {
	io.Reader
	hook func()
}

func (r *hookReader) Read(p []byte) (int, error) { r.hook(); return r.Reader.Read(p) }

// 6: a file that changes while it is compared is not the backed-up version.
func TestComparisonNoticesAChangingFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f")
	data := bytes.Repeat([]byte("x"), 200<<10)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // file times advance with the clock tick of the kernel
	reads := 0
	content := &hookReader{bytes.NewReader(data), func() {
		if reads++; reads == 3 { // the first blocks have been compared already
			f, _ := os.OpenFile(p, os.O_WRONLY, 0)
			f.WriteAt([]byte("LIVE"), 0)
			f.Close()
		}
	}}
	if _, same := compareMember(dir, "f", &tar.Header{Typeflag: tar.TypeReg, Size: int64(len(data))}, content); same {
		t.Error("the changed file is reported as identical")
	}
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	os.Symlink(p, filepath.Join(dir, "link"))
	for _, name := range []string{"fifo", "link"} {
		done := make(chan bool, 1)
		go func() {
			done <- sameAsOpened(func() (*os.File, error) { return openNoFollow(filepath.Join(dir, name)) }, bytes.NewReader(data))
		}()
		select {
		case same := <-done:
			if same {
				t.Errorf("%s was compared like a file", name)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("opening the %s blocks", name)
		}
	}
}

// 7: tar replaces a link that leads nowhere by the directory from the archive.
func TestOverwriteReplacesABrokenLink(t *testing.T) {
	d := newDaemon(t)
	project := filepath.Join(d.root, "srv", "project")
	src := t.TempDir()
	for _, p := range []string{filepath.Join(src, project, "disk"), filepath.Join(src, "volume", "disk")} {
		d.put(p+"/f", "user")
		d.put(p+"/sub/g", "user")
	}
	pack := func(dir, name string) []byte {
		out, err := exec.Command("tar", "-C", dir, "-cz", name).Output()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	d.archive("proj-1", model.Source{Kind: model.KindProject, Path: project}, pack(src, strings.TrimPrefix(project, "/")))
	d.archive("vol-1", model.Source{Kind: model.KindVolume, Volume: "app_data"}, pack(filepath.Join(src, "volume"), "."))
	d.publish(nil)
	d.put("docker/known/app_data", "earlier")
	d.put(d.volume("app_data")+"/mine", "live")
	os.MkdirAll(project, 0o755)
	for _, dir := range []string{project, d.volume("app_data")} {
		if err := os.Symlink("/nonexistent/disk", filepath.Join(dir, "disk")); err != nil {
			t.Fatal(err)
		}
	}
	d.refused(d.restore(Options{}), "disk") // without --overwrite the link stays
	d.must(d.restore(Options{Overwrite: true}))
	d.expect(project, map[string]string{"disk/f": "user", "disk/sub/g": "user"})
	d.expect(d.volume("app_data"), map[string]string{"disk/f": "user", "disk/sub/g": "user", "mine": "live"})
}

// 8: journal_mode=PERSIST leaves a journal with a zeroed header behind.
func TestInactiveJournalIsNoDifference(t *testing.T) {
	d := newDaemon(t)
	live := filepath.Join(d.volume("app_data"), "app.db")
	d.put("docker/known/app_data", "earlier")
	d.put(live, "")
	copied := filepath.Join(d.root, "copy.db")
	for _, args := range [][]string{{live, "pragma journal_mode=persist; create table t(a); insert into t values(1)"}, {live, ".backup main " + copied}} {
		if out, err := exec.Command("sqlite3", args...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	if st, err := os.Stat(live + "-journal"); err != nil || st.Size() == 0 {
		t.Fatalf("the fixture has no journal: %v", err)
	}
	b, err := os.ReadFile(copied)
	if err != nil {
		t.Fatal(err)
	}
	d.archive("db-1", model.Source{Kind: model.KindSQLite, Volume: "app_data", Path: "/x/app.db", Meta: map[string]string{"volume_relpath": "/app.db"}},
		tarGz(t, gzEntry{"meta.json", []byte(`{}`)}, gzEntry{"database.sqlite", b}))
	d.publish(nil)
	d.must(d.restore(Options{}))
	if k := d.report().Kept; len(k) != 0 {
		t.Errorf("kept = %+v", k)
	}
}
