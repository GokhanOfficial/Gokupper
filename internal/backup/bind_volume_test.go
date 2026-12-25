package backup

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gokupper/internal/config"
	"gokupper/internal/model"
)

// bindVolumeRunner has the volume v1, whose files are in a directory of the host. Docker mounts
// that directory over the mountpoint only while a container runs, so the mountpoint is empty here.
func bindVolumeRunner(t *testing.T, device, containers string) (r *Runner, mountpoint string) {
	t.Helper()
	mountpoint = filepath.Join(t.TempDir(), "_data")
	if err := os.Mkdir(mountpoint, 0o755); err != nil {
		t.Fatal(err)
	}
	volume, err := json.Marshal([]any{map[string]any{"Name": "v1", "Driver": "local", "Mountpoint": mountpoint,
		"Options": map[string]string{"type": "none", "o": "rw,bind", "device": device}}})
	if err != nil {
		t.Fatal(err)
	}
	r = newTestRunner(t, `case "$1 $2" in
"version "*) echo 29 ;;
"ps "*) [ '`+containers+`' = '[]' ] || echo c1 ;;
"inspect "*) echo '`+containers+`' ;;
"volume ls") echo v1 ;;
"volume inspect") echo '`+string(volume)+`' ;;
"image inspect") echo '[{"Id":"sha256:i","RepoTags":["app:1"],"RepoDigests":["app@sha256:d"]}]' ;;
esac`)
	r.Cfg.Discovery.SQLite = true
	r.Cfg.SQLite.Roots = nil
	setupLocalBackup(t, r)
	return r, mountpoint
}

func bindDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/var/tmp", "gokupper-device-") // discovery ignores /tmp
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func fillDevice(t *testing.T, device string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(device, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(device, "sub", "file"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sqlite3", filepath.Join(device, "app.db"), "create table t(a); insert into t values(1)").CombinedOutput(); err != nil {
		t.Fatalf("sqlite3: %v %s", err, out)
	}
}

func source(r *Runner, kind string) *model.Source {
	for _, s := range r.Inv.Sources {
		if s.Kind == kind {
			return s
		}
	}
	return nil
}

// members lists the regular files in the archive of a source.
func members(t *testing.T, r *Runner, res *Result, id string) []string {
	t.Helper()
	for _, x := range res.Manifest.Results {
		if x.Source.ID == id && x.Archive != nil {
			out, err := exec.Command("tar", "-tzf", filepath.Join(r.RC.Base, "sets", res.SetID, x.Archive.Path)).Output()
			if err != nil {
				t.Fatal(err)
			}
			return slices.DeleteFunc(strings.Fields(string(out)), func(n string) bool { return strings.HasSuffix(n, "/") })
		}
	}
	t.Fatalf("source %s has no archive", id)
	return nil
}

func TestBindVolumeIsArchivedFromItsDirectory(t *testing.T) {
	const cold = `[{"Id":"c1","Name":"/app","Image":"sha256:i","State":{"Running":false},"Config":{"Image":"app:1"},"Mounts":[{"Type":"volume","Name":"v1","Destination":"/data"}]}]`
	for name, containers := range map[string]string{"no container": "[]", "stopped container": cold} {
		for _, link := range []bool{false, true} {
			t.Run(name+map[bool]string{true: " symlink"}[link], func(t *testing.T) {
				root := bindDir(t)
				device := filepath.Join(root, "device")
				fillDevice(t, device)
				configured := device
				if link {
					configured = filepath.Join(root, "link")
					if err := os.Symlink(device, configured); err != nil {
						t.Fatal(err)
					}
				}
				r, _ := bindVolumeRunner(t, configured, containers)
				res, err := r.Run(context.Background(), Options{})
				if err != nil || !res.Complete {
					t.Fatalf("backup: %v, %+v", err, res)
				}
				v, db := source(r, model.KindVolume), source(r, model.KindSQLite)
				if got := members(t, r, res, v.ID); !slices.Equal(got, []string{"./sub/file"}) {
					t.Errorf("volume archive = %v", got)
				}
				// The restore puts a database at volume_relpath below the directory of the volume.
				if db == nil || db.Volume != "v1" || db.Meta["volume_relpath"] != "/app.db" || db.State != model.StateProtected {
					t.Errorf("SQLite source = %+v", db)
				}
			})
		}
	}
}

func TestUnusableBindVolumeIsNotAGoodBackup(t *testing.T) {
	const cold = `[{"Id":"c1","Name":"/app","Image":"sha256:i","Config":{"Image":"app:1"},"Mounts":[{"Type":"volume","Name":"v1","Destination":"/data"}]}]`
	missing := filepath.Join(bindDir(t), "unmounted")
	for _, tc := range []struct {
		name, device, containers, state string
		complete                        bool
	}{
		{"directory missing, in use", missing, cold, model.StateRequiresConfig, false},
		{"directory missing, unused volume", missing, "[]", model.StateUnsupported, true},
		{"whole host", "/", cold, model.StateUnsupported, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := bindVolumeRunner(t, tc.device, tc.containers)
			res, err := r.Run(context.Background(), Options{})
			if err != nil {
				t.Fatal(err)
			}
			if v := source(r, model.KindVolume); v.State != tc.state || !strings.Contains(v.Reason, tc.device) || res.Complete != tc.complete {
				t.Errorf("state %s (%s), complete %v, want %s, %v", v.State, v.Reason, res.Complete, tc.state, tc.complete)
			}
		})
	}
}

// Files below the mountpoint are hidden while the volume is in use. An old restore may have put
// them there.
func TestFilesHiddenBelowABindVolumeAreNoted(t *testing.T) {
	device := bindDir(t)
	fillDevice(t, device)
	r, mountpoint := bindVolumeRunner(t, device, "[]")
	if err := os.WriteFile(filepath.Join(mountpoint, "stray"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := r.Run(context.Background(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if notes := strings.Join(res.Manifest.Consistency, "\n"); !strings.Contains(notes, "BIND_VOLUME_HIDDEN_FILES: v1") {
		t.Errorf("notes = %q", notes)
	}
}

// The directory of the volume can be part of a project, which has an archive too. A raw copy of the
// live database in there would be restored first and then kept instead of the consistent one.
func TestDatabaseOfABindVolumeIsNotCopiedRawIntoAProject(t *testing.T) {
	root := bindDir(t)
	device := filepath.Join(root, "data")
	fillDevice(t, device)
	if err := os.WriteFile(filepath.Join(root, "compose.yaml"), []byte("services: {}"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, _ := bindVolumeRunner(t, device, "[]")
	r.Cfg.HostDirs = []config.HostDir{{Path: root, Mode: "whole"}}
	res, err := r.Run(context.Background(), Options{})
	if err != nil || !res.Complete {
		t.Fatalf("backup: %v, %+v", err, res)
	}
	got := members(t, r, res, source(r, model.KindProject).ID)
	if joined := strings.Join(got, " "); strings.Contains(joined, "app.db") || !strings.Contains(joined, "data/sub/file") {
		t.Errorf("project archive = %v, want the files without the database", got)
	}
}
