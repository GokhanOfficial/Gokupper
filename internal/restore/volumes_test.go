package restore

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gokupper/internal/dockerx"
	"gokupper/internal/model"
)

// volumeDocker behaves like a daemon with one compose project: `compose create` creates the volume
// app_data and copies the image files into it when it is empty, like Docker does.
const volumeDocker = `#!/bin/sh
S="$FAKE_DOCKER_STATE"
printf '%s\n' "$*" >> "$S/log"
fill() {
	dir="$S/volumes/app_data/_data"
	if [ -f "$S/device" ]; then dir=$(cat "$S/device"); fi
	if [ -z "$(ls -A "$dir")" ]; then echo image > "$dir/conf"; echo image > "$dir/app.db"; fi
}
case "$1 $2" in
"volume ls") ls "$S/known" ;;
"volume inspect")
	for name; do :; done
	[ -f "$S/known/$name" ] || exit 1
	echo "$S/volumes/$name/_data"
	if [ -f "$S/device" ]; then printf '{"type":"none","o":"bind","device":"%s"}\n' "$(cat "$S/device")"; else echo null; fi ;;
"volume create")
	for name; do :; done
	mkdir -p "$S/volumes/$name/_data"; : > "$S/known/$name" ;;
"info -f") echo "$S" ;;
"ps -a") cat "$S/states" 2>/dev/null ;;
"compose "*)
	mkdir -p "$S/volumes/app_data/_data"; : > "$S/known/app_data"
	[ -f "$S/states" ] || echo created > "$S/states"
	fill
	if [ -f "$S/compose-fails" ]; then echo 'port is taken' >&2; exit 1; fi ;;
esac
exit 0
`

type volumeFixture struct {
	*fixture
	state  string
	volume model.SourceResult
}

func newVolumeFixture(t *testing.T) *volumeFixture {
	t.Helper()
	f := &volumeFixture{fixture: newFixture(t)}
	f.withTmp()
	f.state = filepath.Join(f.dir, "docker")
	if err := os.MkdirAll(filepath.Join(f.state, "known"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_DOCKER_STATE", f.state)
	f.writeScript("docker", volumeDocker)
	f.volume = model.SourceResult{
		Source:  model.Source{ID: "vol-1", Kind: model.KindVolume, Volume: "app_data"},
		Archive: f.archive("volumes/vol-1.tar.gz", tarGz(t, gzEntry{"conf", []byte("user")}, gzEntry{"extra", []byte("user")})),
	}
	f.newRun()
	return f
}

// newRun gives the engine the memory of a new process; only the journal and Docker persist.
func (f *volumeFixture) newRun() {
	f.e.man.Results = []model.SourceResult{f.volume}
	f.e.opts = Options{Root: "/"}
	f.e.inv = &invDoc{}
	f.e.conts = []dockerx.Container{{Name: "app-web-1", ComposeProject: "app", ComposeDir: f.dir}}
	f.e.vols = map[string]dockerx.Volume{"app_data": {Name: "app_data", Driver: "local", Labels: map[string]string{labelComposeProject: "app"}}}
	f.e.seeding, f.e.seedingAdopted = map[string]bool{}, false
	f.e.kept, f.e.done, f.e.extracting = map[string]keptFiles{}, map[string]bool{}, map[string]bool{}
}

func (f *volumeFixture) data() string { return filepath.Join(f.state, "volumes", "app_data", "_data") }

func (f *volumeFixture) put(path, content string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *volumeFixture) restore() {
	f.t.Helper()
	if err := f.e.createDocker(context.Background()); err != nil {
		f.t.Fatalf("createDocker: %v", err)
	}
	if err := f.e.restoreVolume(context.Background(), f.volume); err != nil {
		f.t.Fatalf("restoreVolume: %v", err)
	}
}

func (f *volumeFixture) expect(dir string, want map[string]string) {
	f.t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		f.t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			f.t.Fatal(err)
		}
		got[e.Name()] = strings.TrimSpace(string(b))
	}
	if !maps.Equal(got, want) {
		f.t.Errorf("volume = %v, want %v", got, want)
	}
}

var backedUp = map[string]string{"conf": "user", "extra": "user"}

func TestImageDefaultsNeverReplaceTheBackup(t *testing.T) {
	t.Run("new volume", func(t *testing.T) {
		f := newVolumeFixture(t)
		f.restore()
		f.expect(f.data(), backedUp)
		if len(f.e.kept) != 0 || len(f.journal().Seeding) != 0 {
			t.Errorf("kept %v, journal %+v", f.e.kept, f.journal())
		}
	})
	t.Run("compose fails after filling the volume", func(t *testing.T) {
		f := newVolumeFixture(t)
		f.put(filepath.Join(f.state, "compose-fails"), "")
		if err := f.e.createDocker(context.Background()); err == nil {
			t.Fatal("the compose failure was lost")
		}
		f.expect(f.data(), map[string]string{})
	})
	t.Run("user data", func(t *testing.T) {
		f := newVolumeFixture(t)
		f.put(f.data()+"/conf", "live")
		f.put(filepath.Join(f.state, "known", "app_data"), "")
		f.restore()
		f.expect(f.data(), map[string]string{"conf": "live", "extra": "user"})
		if k := f.e.kept["vol-1"]; k.Count != 1 || !slices.Equal(k.Examples, []string{f.data() + "/conf"}) {
			t.Errorf("kept = %+v", k)
		}
	})
	t.Run("files put in place before Docker knows the volume", func(t *testing.T) {
		f := newVolumeFixture(t)
		f.put(f.data()+"/conf", "copied by hand")
		f.restore()
		f.expect(f.data(), map[string]string{"conf": "copied by hand", "extra": "user"})
		if f.e.kept["vol-1"].Count != 1 {
			t.Errorf("kept = %+v", f.e.kept)
		}
	})
	t.Run("a running container writes to its empty volume", func(t *testing.T) {
		f := newVolumeFixture(t)
		f.put(filepath.Join(f.state, "known", "app_data"), "")
		f.put(filepath.Join(f.state, "states"), "running\n")
		if err := os.MkdirAll(f.data(), 0o755); err != nil {
			t.Fatal(err)
		}
		f.restore()
		f.expect(f.data(), map[string]string{"conf": "image", "app.db": "image", "extra": "user"})
		if f.e.kept["vol-1"].Count != 1 {
			t.Errorf("kept = %+v", f.e.kept)
		}
	})
	t.Run("bind volume", func(t *testing.T) {
		f := newVolumeFixture(t)
		device := filepath.Join(f.dir, "srv", "device")
		f.put(filepath.Join(f.state, "device"), device)
		v := f.e.vols["app_data"]
		v.Options = map[string]string{"type": "none", "o": "bind", "device": device}
		f.e.vols["app_data"] = v
		f.restore()
		f.expect(device, backedUp)
		f.expect(f.data(), map[string]string{}) // hidden below the mount once a container runs
	})
	t.Run("only a database of the volume is in the set", func(t *testing.T) {
		f := newVolumeFixture(t)
		db := sqliteDB(t)
		r := f.sqliteResult(db)
		r.Source.Volume, r.Source.Meta = "app_data", map[string]string{"volume_relpath": "/app.db"}
		f.e.man.Results = []model.SourceResult{r}
		if err := f.e.createDocker(context.Background()); err != nil {
			t.Fatal(err)
		}
		f.expect(f.data(), map[string]string{"conf": "image"})
		if err := f.e.restoreSQLite(context.Background(), r); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(f.data() + "/app.db"); err != nil || string(got) != string(db) || len(f.e.kept) != 0 {
			t.Errorf("the database of the image is still there: %v, kept %v", err, f.e.kept)
		}
	})
}

// A power loss between `compose create` and the cleanup leaves image files behind. Only the journal
// can tell them from user data, and only until a container has run.
func TestKilledRestoreRecognisesItsOwnVolumes(t *testing.T) {
	for _, tc := range []struct {
		name, states string
		want         map[string]string
		kept         int
	}{
		{"containers never ran", "created\n", backedUp, 0},
		{"a container has run since", "exited\n", map[string]string{"conf": "image", "app.db": "image", "extra": "user"}, 1},
		{"no container is left to tell", "", map[string]string{"conf": "image", "app.db": "image", "extra": "user"}, 1},
	} {
		for _, resume := range []bool{true, false} {
			for _, single := range []bool{true, false} {
				t.Run(tc.name, func(t *testing.T) {
					ctx := context.Background()
					f := newVolumeFixture(t)
					if err := f.e.prepareVolumes(ctx, map[string]bool{"app": true}); err != nil {
						t.Fatal(err)
					}
					if _, err := f.e.D.Run(ctx, "compose", "create"); err != nil {
						t.Fatal(err)
					}
					f.expect(f.data(), map[string]string{"conf": "image", "app.db": "image"})
					f.put(filepath.Join(f.state, "states"), tc.states)

					f.newRun() // ---- killed here ----
					var err error
					if resume {
						err = f.e.loadProgress()
					} else {
						err = f.e.checkFreshProgress()
					}
					if err != nil {
						t.Fatal(err)
					}
					if single { // --source skips `compose create`
						err = f.e.restoreVolume(ctx, f.volume)
					} else {
						f.restore()
					}
					if err != nil {
						t.Fatal(err)
					}
					f.expect(f.data(), tc.want)
					if got := f.e.kept["vol-1"].Count; got != tc.kept {
						t.Errorf("%d kept files, want %d", got, tc.kept)
					}
				})
			}
		}
	}
}

func TestVolumesKeepTheirLabelsAndOptions(t *testing.T) {
	f := newVolumeFixture(t)
	anonymous := strings.Repeat("ab", 32)
	f.e.vols[anonymous] = dockerx.Volume{Name: anonymous, Driver: "local", Labels: map[string]string{labelAnonymousVolume: "", "team": "a=b,c"}, Options: map[string]string{"o": "size=1"}}
	if err := f.e.createVolume(context.Background(), anonymous); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(f.state, "log"))
	if want := "volume create --driver=local --opt=o=size=1 --label=team=a=b,c " + anonymous + "\n"; err != nil || string(b) != want {
		t.Errorf("docker %q, want %q (%v)", b, want, err)
	}
	for _, name := range []string{"--privileged", "../../etc", ""} {
		r := model.Source{Kind: model.KindVolume, Volume: name}
		if _, err := f.e.volumeForRestore(context.Background(), r); err == nil {
			t.Errorf("volume name %q was accepted", name)
		}
	}
}

// A source of a kind that a newer version introduced has an archive but no phase.
func TestUnknownKindIsReported(t *testing.T) {
	f := newFixture(t)
	f.withTmp()
	r := model.SourceResult{Source: model.Source{ID: "new-1", Kind: "hologram", Name: "h"}, Archive: &model.ArchiveRecord{Path: "x"}}
	f.e.man.Results = []model.SourceResult{r}
	if srcs := f.e.selected(); len(srcs) != 1 { // it is not in RestoreOrder either
		t.Fatalf("selected = %v", srcs)
	}
	err := f.e.finish(f.e.man.CreatedAt, []model.SourceResult{r}, nil)
	if _, ok := err.(*IncompleteError); !ok || !strings.Contains(f.out.String(), "NOT RESTORED: hologram h") {
		t.Fatalf("err = %v\n%s", err, f.out)
	}
}
