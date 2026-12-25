package backup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gokupper/internal/model"
)

// vanishingDocker lists objects from files and removes one while it is being inspected, like
// `docker rm` or `docker compose up` do on a busy host. $S/events/KIND runs on every inspection.
const vanishingDocker = `S=$(dirname "$0")/state
printf '%s\n' "$*" >> "$S/log"
inspect() { # KIND ID...
	k=$1; shift
	if [ -f "$S/events/$k" ]; then . "$S/events/$k"; fi
	missing=; sep=; printf '['
	for id; do
		if [ -f "$S/$k/$id" ]; then printf '%s' "$sep"; cat "$S/$k/$id"; sep=,; else missing=$id; fi
	done
	printf ']\n'
	if [ -n "$missing" ]; then echo "error: $missing: gone" >&2; exit 1; fi
}
list() { # KIND ARGS...
	k=$1; shift
	for i in $(ls "$S/$k"); do case "$*" in *--format*) echo "$i=$(sed 's/.*"Name":"\/*\([^"]*\)".*/\1/' "$S/$k/$i")" ;; *) echo "$i" ;; esac; done
}
case "$1 $2" in
"version "*) echo 29 ;;
"ps "*) list container "$@" ;;
"inspect "*) shift; inspect container "$@" ;;
"volume ls") ls "$S/volume" ;;
"volume inspect") shift 2; inspect volume "$@" ;;
"network ls") list network "$@" ;;
"network inspect") shift 2; inspect network "$@" ;;
"image inspect") echo '[{"Id":"sha256:i","RepoTags":["app:1"],"RepoDigests":["app@sha256:d"]}]' ;;
"diff "*) ;;
*) exit 1 ;;
esac`

func newVanishingRunner(t *testing.T) (r *Runner, state string) {
	t.Helper()
	r = newTestRunner(t, vanishingDocker)
	state = filepath.Join(filepath.Dir(r.D.Bin), "state")
	put := func(name, content string) {
		p := filepath.Join(state, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data := t.TempDir()
	for _, id := range []string{"c1", "c2"} {
		put("container/"+id, `{"Id":"`+id+`","Name":"/name-`+id+`","Image":"sha256:i","Config":{"Image":"app:1"}}`)
	}
	for _, v := range []string{"v1", "v2"} {
		put("volume/"+v, `{"Name":"`+v+`","Driver":"local","Mountpoint":"`+data+`"}`)
		put("network/"+v, `{"Name":"name-`+v+`"}`)
	}
	return r, state
}

func TestObjectsThatVanishDoNotEndTheBackup(t *testing.T) {
	for _, tc := range []struct {
		name, kind, event string
		note              string // "" when nothing is lost
		containers        string
	}{
		{"container removed", "container", `rm -f "$S/container/c1"`, "CONTAINER_VANISHED: name-c1", "name-c2"},
		{"all containers removed", "container", `rm -f "$S/container/c1" "$S/container/c2"`, "CONTAINER_VANISHED: name-c1", ""},
		{"container recreated", "container", `if [ -f "$S/container/c1" ]; then rm "$S/container/c1"; echo '{"Id":"c3","Name":"/name-c1","Image":"sha256:i","Config":{"Image":"app:1"}}' > "$S/container/c3"; fi`, "", "name-c1 name-c2"},
		{"removal still in progress", "container", `if [ -f "$S/container/c1" ]; then if [ -f "$S/dying" ]; then rm "$S/container/c1"; else : > "$S/dying"; echo dead >&2; exit 1; fi; fi`, "CONTAINER_VANISHED: name-c1", "name-c2"},
		{"volume removed", "volume", `rm -f "$S/volume/v1"`, "VOLUME_VANISHED: v1", "name-c1 name-c2"},
		{"network removed", "network", `rm -f "$S/network/v1"`, "NETWORK_VANISHED: name-v1", "name-c1 name-c2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, state := newVanishingRunner(t)
			setupLocalBackup(t, r)
			if err := os.MkdirAll(filepath.Join(state, "events"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(state, "events", tc.kind), []byte(tc.event+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			res, err := r.Run(context.Background(), Options{})
			if err != nil {
				t.Fatalf("the backup was aborted: %v", err)
			}
			if !res.Complete {
				t.Errorf("the set is incomplete: %+v", res.Manifest.Results)
			}
			notes := strings.Join(res.Manifest.Consistency, "\n")
			log, err := os.ReadFile(filepath.Join(r.Home, "logs", "gokupper.log"))
			if err != nil {
				t.Fatal(err)
			}
			if tc.note == "" {
				if strings.Contains(notes, "VANISHED") {
					t.Errorf("nothing is missing, but the manifest says %q", notes)
				}
			} else if !strings.Contains(notes, tc.note) || !strings.Contains(string(log), tc.note) {
				t.Errorf("%q is not in the manifest (%q) and the log:\n%s", tc.note, notes, log)
			}
			names := map[string]bool{}
			for _, c := range r.Inv.Containers {
				names[c.Name] = true
			}
			for _, want := range strings.Fields(tc.containers) {
				if !names[want] {
					t.Errorf("container %s is missing: %v", want, names)
				}
			}
			if len(names) != len(strings.Fields(tc.containers)) {
				t.Errorf("containers = %v, want %q", names, tc.containers)
			}
			volumes := 0
			for _, s := range r.Inv.Sources {
				if s.Kind == model.KindVolume && s.State == model.StateProtected {
					volumes++
				}
			}
			if want := 2 - strings.Count(tc.note, "VOLUME"); volumes != want {
				t.Errorf("%d volumes archived, want %d", volumes, want)
			}
		})
	}
}

// Everything is still there, so a failing inspection is a failure of Docker.
func TestDockerFailureStillStopsTheBackup(t *testing.T) {
	for _, kind := range []string{"container", "volume", "network"} {
		t.Run(kind, func(t *testing.T) {
			r, state := newVanishingRunner(t)
			setupLocalBackup(t, r)
			if err := os.MkdirAll(filepath.Join(state, "events"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(state, "events", kind), []byte("echo 'daemon is broken' >&2; exit 1\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Run(context.Background(), Options{}); err == nil || !strings.Contains(err.Error(), "daemon is broken") {
				t.Fatalf("err = %v, want the Docker error", err)
			}
		})
	}
}
