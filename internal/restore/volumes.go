package restore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"gokupper/internal/dockerx"
	"gokupper/internal/model"
)

// Compose creates the volumes of a project, so they get exactly the labels and options that
// compose expects. While it creates the containers, Docker copies the files an image has at the
// path of an EMPTY volume into that volume. These image defaults would look like existing user
// data to the phases that restore the volumes. So the volumes that hold nothing are recorded
// before (prepareVolumes) and emptied again right after (clearImageDefaults), before any container
// starts. From then on "not empty" means "user data" again, also for a later --resume. Only a
// restore that is killed between the two steps needs its journal (restoreState.Seeding) for that.

var volumeNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

const (
	labelComposeProject  = "com.docker.compose.project"
	labelAnonymousVolume = "com.docker.volume.anonymous"
)

// archivedVolume is what this set can put into one volume.
type archivedVolume struct {
	name      string
	anonymous bool
	whole     bool     // the volume has an archive of its own
	sqlite    []string // relative paths of its databases with an archive
}

func inVolume(s model.Source) bool {
	return s.Kind == model.KindSQLite && s.Meta["volume_relpath"] != "" && s.Volume != ""
}

// archivedVolumes lists the volumes this set has data for, by the name they had in the backup.
func (e *Engine) archivedVolumes() []archivedVolume {
	found := map[string]*archivedVolume{}
	at := func(name string) *archivedVolume {
		if found[name] == nil {
			found[name] = &archivedVolume{name: name, anonymous: dockerx.IsAnonymousName(name)}
		}
		return found[name]
	}
	for _, r := range e.man.Results {
		switch {
		case r.Archive == nil:
		case r.Source.Kind == model.KindVolume:
			at(r.Source.Volume).whole = true
		case inVolume(r.Source):
			v := at(r.Source.Volume)
			v.sqlite = append(v.sqlite, r.Source.Meta["volume_relpath"])
		}
	}
	var out []archivedVolume
	for _, name := range slices.Sorted(maps.Keys(found)) {
		out = append(out, *found[name])
	}
	return out
}

func (e *Engine) volumeExists(ctx context.Context, name string) (bool, error) {
	out, err := e.D.Run(ctx, "volume", "ls", "-q")
	return slices.Contains(strings.Fields(string(out)), name), err
}

// currentVolume returns the volume on this host that takes the place of the backed-up volume. An
// anonymous volume gets a new name with every container, so it is found through the container
// and the path it was mounted at. attached is false when that container does not exist (yet).
func (e *Engine) currentVolume(ctx context.Context, name string) (current string, attached bool) {
	if !dockerx.IsAnonymousName(name) {
		return name, true
	}
	for _, c := range e.conts {
		for _, m := range c.Mounts {
			if m.Type != "volume" || m.Name != name {
				continue
			}
			out, err := e.D.Run(ctx, "inspect", c.Name)
			if err != nil {
				continue
			}
			cs, err := dockerx.ParseContainers(ctx, out, nil)
			if err != nil || len(cs) != 1 {
				continue
			}
			for _, now := range cs[0].Mounts {
				if now.Type == "volume" && now.Destination == m.Destination && now.Name != "" {
					return now.Name, true
				}
			}
		}
	}
	return name, false
}

// bindDevice returns the host directory behind a "local" volume with the options type=none,
// o=bind. Docker mounts it over the mountpoint only while a container runs, so files written to
// the mountpoint before that would disappear below the mount.
func bindDevice(options map[string]string) string {
	for _, o := range strings.Split(options["o"], ",") {
		if (o == "bind" || o == "rbind") && filepath.IsAbs(options["device"]) {
			return filepath.Clean(options["device"])
		}
	}
	return ""
}

// volumeDir returns the directory that holds the files of an existing volume.
func (e *Engine) volumeDir(ctx context.Context, name string) (string, error) {
	out, err := e.D.Run(ctx, "volume", "inspect", "-f", "{{.Mountpoint}}{{println}}{{json .Options}}", name)
	if err != nil {
		return "", err
	}
	dir, opts, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	var options map[string]string
	if opts = strings.TrimSpace(opts); opts != "" {
		if err := json.Unmarshal([]byte(opts), &options); err != nil {
			return "", fmt.Errorf("options of volume %s: %w", name, err)
		}
	}
	if device := bindDevice(options); device != "" {
		dir = device
	} else if t := options["type"]; t != "" {
		return "", fmt.Errorf("volume %s is a %s mount on this host and cannot be filled before a container uses it", name, t)
	}
	if dir = strings.TrimSpace(dir); !filepath.IsAbs(dir) || filepath.Clean(dir) == "/" {
		return "", fmt.Errorf("volume %s has no usable directory on this host (%q)", name, dir)
	}
	if st, err := os.Stat(dir); err != nil {
		return "", fmt.Errorf("the files of volume %s are not accessible on this host: %w", name, err)
	} else if !st.IsDir() {
		return "", fmt.Errorf("the files of volume %s are not accessible on this host: %s is not a directory", name, dir)
	}
	return dir, nil
}

// createVolume creates a volume with the labels and options it had when it was backed up.
func (e *Engine) createVolume(ctx context.Context, name string) error {
	if !volumeNameRe.MatchString(name) {
		return fmt.Errorf("invalid volume name %q", name)
	}
	args := []string{"volume", "create"}
	if v, ok := e.vols[name]; ok {
		if v.Driver != "" {
			args = append(args, "--driver="+v.Driver)
		}
		for _, k := range slices.Sorted(maps.Keys(v.Options)) {
			args = append(args, "--opt="+k+"="+v.Options[k])
		}
		for _, k := range slices.Sorted(maps.Keys(v.Labels)) {
			// `docker volume prune` deletes unused volumes with this label.
			if k != labelAnonymousVolume {
				args = append(args, "--label="+k+"="+v.Labels[k])
			}
		}
		if err := e.createDevice(name); err != nil {
			return err
		}
	}
	_, err := e.D.Run(ctx, append(args, name)...)
	return err
}

// createDevice creates the host directory behind a bind volume. Docker refuses to create a
// container without it, and its files are in the archive of the volume.
func (e *Engine) createDevice(name string) error {
	if device := bindDevice(e.vols[name].Options); device != "" {
		return os.MkdirAll(device, 0o755)
	}
	return nil
}

func isEmptyDir(dir string) (bool, error) {
	ents, err := os.ReadDir(dir)
	return len(ents) == 0, err
}

// absentVolumeIsEmpty looks at the place Docker will use for a volume it does not know yet. Files
// can already be there: restored by --files-only, or copied by hand.
func (e *Engine) absentVolumeIsEmpty(ctx context.Context, name string) (bool, error) {
	dir := bindDevice(e.vols[name].Options)
	if dir == "" {
		out, err := e.D.Run(ctx, "info", "-f", "{{.DockerRootDir}}")
		if err != nil {
			return false, err
		}
		root := strings.TrimSpace(string(out))
		if !filepath.IsAbs(root) {
			return false, fmt.Errorf("docker reports no root directory (%q)", root)
		}
		dir = filepath.Join(root, "volumes", name, "_data")
	}
	empty, err := isEmptyDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	return empty, err
}

// containerStates returns the state of every container that uses the volume. "created" means that
// it has never run.
func (e *Engine) containerStates(ctx context.Context, volume string) ([]string, error) {
	out, err := e.D.Run(ctx, "ps", "-a", "--filter", "volume="+volume, "--format", "{{.State}}")
	return strings.Fields(string(out)), err
}

// holdsOnlyImageDefaults decides whether the files in a volume that was empty before its
// containers were created can only have come from an image. That ends as soon as a container has
// run. When the restore was interrupted in between, at least one container must exist to tell.
func (e *Engine) holdsOnlyImageDefaults(ctx context.Context, volume string, interrupted bool) (bool, error) {
	states, err := e.containerStates(ctx, volume)
	if err != nil {
		return false, err
	}
	for _, s := range states {
		if s != "created" {
			return false, nil
		}
	}
	return len(states) > 0 || !interrupted, nil
}

// prepareVolumes runs before compose creates the containers of projects. It records the archived
// volumes that hold no data and creates those that compose expects to exist already.
func (e *Engine) prepareVolumes(ctx context.Context, projects map[string]bool) error {
	volumes := e.archivedVolumes()
	if len(volumes) > 0 {
		out, err := e.D.Run(ctx, "volume", "ls", "-q")
		if err != nil {
			return err
		}
		existing := map[string]bool{}
		for _, name := range strings.Fields(string(out)) {
			existing[name] = true
		}
		seeding := map[string]bool{}
		for _, v := range volumes {
			if !volumeNameRe.MatchString(v.name) {
				return fmt.Errorf("invalid volume name %q", v.name)
			}
			current, attached := e.currentVolume(ctx, v.name)
			empty := false
			switch {
			case !attached && e.composeRecreates(v.name, projects):
				empty = true // compose creates a new anonymous volume with the container
			case !existing[current]:
				if empty, err = e.absentVolumeIsEmpty(ctx, current); err != nil {
					return fmt.Errorf("volume %s: %w", current, err)
				}
				// Compose creates its own volumes, but expects external ones to exist.
				if recorded, known := e.vols[current]; known && !projects[recorded.Labels[labelComposeProject]] {
					err = e.createVolume(ctx, current)
				} else {
					err = e.createDevice(current)
				}
				if err != nil {
					return fmt.Errorf("volume %s: %w", current, err)
				}
			default:
				dir, err := e.volumeDir(ctx, current)
				if err == nil {
					empty, err = isEmptyDir(dir)
				}
				if err == nil && !empty && e.seeding[v.name] {
					empty, err = e.holdsOnlyImageDefaults(ctx, current, true)
				}
				if err != nil {
					return err
				}
			}
			if empty {
				seeding[v.name] = true
			}
		}
		e.seeding, e.seedingAdopted = seeding, false
	}
	// A native dump covers the data of these volumes, but compose does not create external ones.
	for _, r := range e.man.Results {
		s := r.Source
		if s.Kind != model.KindVolume || s.Meta["covered"] != "dump" || dockerx.IsAnonymousName(s.Volume) {
			continue
		}
		if v, known := e.vols[s.Volume]; !known || projects[v.Labels[labelComposeProject]] {
			continue
		}
		exists, err := e.volumeExists(ctx, s.Volume)
		if err == nil && !exists {
			err = e.createVolume(ctx, s.Volume)
		}
		if err != nil {
			return fmt.Errorf("volume %s: %w", s.Volume, err)
		}
	}
	return e.saveProgress()
}

// composeRecreates reports whether one of the projects has a container with this volume.
func (e *Engine) composeRecreates(volume string, projects map[string]bool) bool {
	for _, c := range e.conts {
		for _, m := range c.Mounts {
			if m.Name == volume && projects[c.ComposeProject] {
				return true
			}
		}
	}
	return false
}

// clearImageDefaults empties the volumes recorded by prepareVolumes again.
func (e *Engine) clearImageDefaults(ctx context.Context) error {
	if len(e.seeding) == 0 {
		return nil
	}
	var failures []error
	for _, v := range e.archivedVolumes() {
		if err := e.clearSeeded(ctx, v.name); err != nil {
			failures = append(failures, fmt.Errorf("volume %s: remove image defaults: %w", v.name, err))
		}
	}
	return errors.Join(append(failures, e.saveProgress())...)
}

// clearSeeded removes image defaults from one recorded volume, so that its archives can be
// restored in full. A volume without an archive of its own keeps them, except for databases that
// the set does have.
func (e *Engine) clearSeeded(ctx context.Context, name string) error {
	if !e.seeding[name] {
		return nil
	}
	var v archivedVolume
	for _, a := range e.archivedVolumes() {
		if a.name == name {
			v = a
		}
	}
	current, attached := e.currentVolume(ctx, name)
	exists, err := e.volumeExists(ctx, current)
	if err != nil {
		return err
	}
	if v.anonymous && (!attached || !dockerx.IsAnonymousName(current)) {
		exists = false // nothing was created in its place, or something that is not ours to clear
	}
	if exists {
		dir, err := e.volumeDir(ctx, current)
		if err != nil {
			return err
		}
		empty, err := isEmptyDir(dir)
		if err != nil {
			return err
		}
		if !empty {
			ours, err := e.holdsOnlyImageDefaults(ctx, current, e.seedingAdopted)
			if err != nil {
				return err
			}
			if ours {
				if err := v.clear(dir); err != nil {
					return err
				}
			}
		}
	}
	delete(e.seeding, name)
	return nil
}

func (v archivedVolume) clear(dir string) error {
	if !v.whole {
		for _, rel := range v.sqlite {
			db, err := sqliteInVolume(dir, rel)
			if err != nil {
				return err
			}
			for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
				if err := os.RemoveAll(db + suffix); err != nil {
					return err
				}
			}
		}
		return nil
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, ent := range ents {
		if err := os.RemoveAll(filepath.Join(dir, ent.Name())); err != nil {
			return err
		}
	}
	return nil
}

// volumeForRestore returns the directory of the volume that s belongs to and creates the volume
// when this host does not have it.
func (e *Engine) volumeForRestore(ctx context.Context, s model.Source) (string, error) {
	if !volumeNameRe.MatchString(s.Volume) {
		return "", fmt.Errorf("invalid volume name %q", s.Volume)
	}
	exists, err := e.volumeExists(ctx, s.Volume)
	if err != nil {
		return "", err
	}
	if e.inv == nil && (!exists || dockerx.IsAnonymousName(s.Volume)) {
		// A single source is restored without the inventory, which knows the labels of its volume
		// and the container of an anonymous one.
		if err := e.loadSetInventory(ctx); err != nil {
			e.warn("volume %s: the Docker inventory of this set is not available (%v); check the labels of the volume and which container uses it", s.Volume, err)
		}
	}
	if err := e.clearSeeded(ctx, s.Volume); err != nil {
		return "", err
	}
	current, attached := e.currentVolume(ctx, s.Volume)
	if current != s.Volume {
		e.pf("  anonymous volume %s is now %s\n", s.Volume, current)
	} else if !exists {
		if err := e.createVolume(ctx, s.Volume); err != nil {
			return "", err
		}
	}
	if !attached {
		e.manualOnce(fmt.Sprintf("the data of anonymous volume %s is restored, but no container uses the volume; attach it by name where it is needed (used by: %s)", s.Volume, e.volumeUsers(s.Volume)))
	}
	return e.volumeDir(ctx, current)
}

func (e *Engine) volumeUsers(name string) string {
	var users []string
	for _, c := range e.conts {
		for _, m := range c.Mounts {
			if m.Name == name {
				users = append(users, c.Name+" at "+m.Destination)
			}
		}
	}
	if len(users) == 0 {
		return "unknown"
	}
	return strings.Join(users, ", ")
}
