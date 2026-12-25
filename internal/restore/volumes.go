package restore

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"gokupper/internal/dockerx"
	"gokupper/internal/model"
)

// While Docker creates a container, it copies the files an image has at the path of an EMPTY volume
// into that volume. A restore must neither mistake these image files for user data nor delete
// anything to get rid of them. So named volumes are created with their recorded labels and options
// and filled BEFORE `compose create`; Docker then has nothing to copy.
//
// An anonymous volume only comes into being with its container. The image files in it may be replaced
// only when this restore made the volume and nobody has used it since: no container that mounts it
// was ever started, and it still is exactly what was recorded right after `compose create`
// (restoreState.Seeded). Everything else counts as existing data. Nothing is removed from a volume.

var volumeNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

const (
	labelComposeProject  = "com.docker.compose.project"
	labelAnonymousVolume = "com.docker.volume.anonymous"
)

// hostVolume is a volume of this host.
type hostVolume struct {
	name    string
	dir     string // directory with its files
	options map[string]string
	id      string // differs after the volume was removed and created again
}

func inVolume(s model.Source) bool {
	return s.Kind == model.KindSQLite && s.Meta["volume_relpath"] != "" && s.Volume != ""
}

// inAnonymousVolume reports whether the data of s can only be restored after its container exists.
func (e *Engine) inAnonymousVolume(s model.Source) bool {
	return !e.opts.FilesOnly && (s.Kind == model.KindVolume || inVolume(s)) && dockerx.IsAnonymousName(s.Volume)
}

func (e *Engine) volumeNames(ctx context.Context) (map[string]bool, error) {
	out, err := e.D.Run(ctx, "volume", "ls", "-q")
	names := map[string]bool{}
	for _, n := range strings.Fields(string(out)) {
		names[n] = true
	}
	return names, err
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

func (e *Engine) inspectVolume(ctx context.Context, name string) (*hostVolume, error) {
	out, err := e.D.Run(ctx, "volume", "inspect", "-f", "{{.Mountpoint}}{{println}}{{json .Options}}{{println}}{{.CreatedAt}}", name)
	if err != nil {
		return nil, err
	}
	lines := append(strings.Split(strings.TrimSpace(string(out)), "\n"), "", "")
	v := &hostVolume{name: name, dir: strings.TrimSpace(lines[0])}
	if opts := strings.TrimSpace(lines[1]); opts != "" {
		if err := json.Unmarshal([]byte(opts), &v.options); err != nil {
			return nil, fmt.Errorf("options of volume %s: %w", name, err)
		}
	}
	unusable := func(err error) (*hostVolume, error) {
		return nil, fmt.Errorf("the files of volume %s are not accessible on this host: %w", name, err)
	}
	if device := bindDevice(v.options); device != "" {
		if v.dir, err = filepath.EvalSymlinks(device); err != nil {
			return unusable(err)
		}
	} else if t := v.options["type"]; t != "" {
		return nil, fmt.Errorf("volume %s is a %s mount on this host and cannot be filled before a container uses it", name, t)
	}
	if !filepath.IsAbs(v.dir) || filepath.Clean(v.dir) == "/" {
		return unusable(fmt.Errorf("unexpected path %q", v.dir))
	}
	st, err := os.Lstat(v.dir)
	if err != nil {
		return unusable(err)
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	if !st.IsDir() || !ok {
		return unusable(fmt.Errorf("%s is not a directory", v.dir))
	}
	// A new volume often gets the inode of the removed one, only its creation time is new.
	v.id = fmt.Sprintf("%s %s %d:%d", name, strings.TrimSpace(lines[2]), sys.Dev, sys.Ino)
	return v, nil
}

// createVolume creates a volume with the labels and options it had when it was backed up. For a
// Compose project these include the hash of its configuration, so compose accepts it as its own.
func (e *Engine) createVolume(ctx context.Context, name string) error {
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
		// Docker cannot use a bind volume without its directory, whose files are in the archive.
		if device := bindDevice(v.Options); device != "" {
			if err := os.MkdirAll(device, 0o755); err != nil {
				return err
			}
		}
	}
	_, err := e.D.Run(ctx, append(args, name)...)
	return err
}

// createExternalVolumes creates the external volumes whose data a native dump covers. They have no
// archive, but compose refuses to create a container without them.
func (e *Engine) createExternalVolumes(ctx context.Context, projects map[string]bool) error {
	var existing map[string]bool
	for _, r := range e.man.Results {
		s := r.Source
		if s.Kind != model.KindVolume || s.Meta["covered"] != "dump" || dockerx.IsAnonymousName(s.Volume) || !volumeNameRe.MatchString(s.Volume) {
			continue
		}
		if v, known := e.vols[s.Volume]; !known || projects[v.Labels[labelComposeProject]] {
			continue
		}
		if existing == nil {
			var err error
			if existing, err = e.volumeNames(ctx); err != nil {
				return err
			}
		}
		if !existing[s.Volume] {
			if err := e.createVolume(ctx, s.Volume); err != nil {
				return fmt.Errorf("volume %s: %w", s.Volume, err)
			}
		}
	}
	return nil
}

// hostContainer inspects a container by name, or returns nil when this host does not have it.
func (e *Engine) hostContainer(ctx context.Context, name string) (*dockerx.Container, error) {
	out, err := e.D.Run(ctx, "ps", "-a", "--format", "{{.Names}}")
	if err != nil {
		return nil, err
	}
	present := strings.FieldsFunc(string(out), func(r rune) bool { return r == '\n' || r == ',' })
	if !slices.Contains(present, name) {
		return nil, nil
	}
	if out, err = e.D.Run(ctx, "inspect", name); err != nil {
		return nil, fmt.Errorf("cannot determine the volumes of container %s: %w", name, err)
	}
	cs, err := dockerx.ParseContainers(ctx, out, nil)
	if err != nil || len(cs) != 1 {
		return nil, fmt.Errorf("cannot determine the volumes of container %s: unexpected docker inspect output", name)
	}
	return &cs[0], nil
}

// anonymousNow finds the volume that took the place of a backed-up anonymous volume: Docker names
// it anew with every container, so it is looked up through the container and the path it was
// mounted at. It returns "" when Compose does not bring back a container with the volume: none had it,
// or only one that was already stopped (`docker compose run`, a removed service). Otherwise a volume
// that cannot be determined is an error: under its old name nobody would see the data.
func (e *Engine) anonymousNow(ctx context.Context, name string) (string, error) {
	var failures []error
	for _, c := range e.conts {
		for _, m := range c.Mounts {
			if m.Type != "volume" || m.Name != name {
				continue
			}
			now, err := e.hostContainer(ctx, c.Name)
			if err != nil {
				return "", err
			}
			if now != nil {
				if is, ok := volumeMounts(now)[path.Clean(m.Destination)]; ok {
					return is.volume, nil
				}
			}
			if c.ComposeProject != "" && (now != nil || c.Running) {
				failures = append(failures, fmt.Errorf("container %s has no volume at %s on this host, where anonymous volume %s belongs; create it first", c.Name, m.Destination, name))
			}
		}
	}
	return "", errors.Join(failures...)
}

// volumeMount is what a container sees at the destination of a volume.
type volumeMount struct {
	volume, subpath string
	hiding          []string // mounts below the destination, which cover files of the volume
}

// volumeMounts returns the volumes of a container by destination.
func volumeMounts(c *dockerx.Container) map[string]volumeMount {
	var raw struct {
		HostConfig struct {
			Mounts []struct {
				Target        string
				VolumeOptions struct{ Subpath string }
			}
			Tmpfs map[string]string
		}
	}
	_ = json.Unmarshal(c.Raw, &raw) // ParseContainers has decoded the same document
	kinds := map[string]string{}
	for dest := range raw.HostConfig.Tmpfs {
		kinds[path.Clean(dest)] = "tmpfs"
	}
	for _, m := range c.Mounts {
		kinds[path.Clean(m.Destination)] = m.Type
	}
	out := map[string]volumeMount{}
	for _, m := range c.Mounts {
		if m.Type != "volume" || m.Name == "" {
			continue
		}
		dest := path.Clean(m.Destination)
		vm := volumeMount{volume: m.Name}
		for _, o := range raw.HostConfig.Mounts {
			if path.Clean(o.Target) == dest {
				vm.subpath = strings.Trim(path.Clean("/"+o.VolumeOptions.Subpath), "/")
			}
		}
		for _, other := range slices.Sorted(maps.Keys(kinds)) {
			if other != dest && isBelow(dest, other) {
				vm.hiding = append(vm.hiding, kinds[other]+" at "+other)
			}
		}
		out[dest] = vm
	}
	return out
}

// verifyMounts compares, before anything starts, what the containers see with what they saw when
// the backup was made. A container that this host does not have cannot see anything wrong.
func (e *Engine) verifyMounts(ctx context.Context) error {
	restored := map[string]bool{}
	for _, r := range e.man.Results {
		if r.Archive != nil && (r.Source.Kind == model.KindVolume || inVolume(r.Source)) {
			restored[r.Source.Volume] = true
		}
	}
	expected := map[string]string{} // anonymous volume in the backup -> the one that replaces it
	var failures []error
	for i := range e.conts {
		c := &e.conts[i]
		var now map[string]volumeMount
		then := volumeMounts(c)
		for _, dest := range slices.Sorted(maps.Keys(then)) {
			was := then[dest]
			if !restored[was.volume] {
				continue
			}
			if now == nil {
				h, err := e.hostContainer(ctx, c.Name)
				if err != nil {
					failures = append(failures, err)
				}
				if h == nil {
					break
				}
				now = volumeMounts(h)
			}
			is := now[dest]
			want := was.volume
			if dockerx.IsAnonymousName(want) {
				if expected[want] == "" {
					expected[want] = is.volume
				}
				want = expected[want]
			}
			differs := func(what, now, then string) {
				failures = append(failures, fmt.Errorf("container %s would not see the restored data of volume %s at %s: %s is %q, but was %q in the backup; correct its compose file, or remove the container, and repeat the restore", c.Name, was.volume, dest, what, now, then))
			}
			switch {
			case is.volume == "" || is.volume != want:
				differs("the volume", is.volume, cmp.Or(want, was.volume))
			case is.subpath != was.subpath:
				differs("the subpath", is.subpath, was.subpath)
			case !slices.Equal(is.hiding, was.hiding):
				differs("the list of mounts below it", strings.Join(is.hiding, ", "), strings.Join(was.hiding, ", "))
			}
		}
	}
	return errors.Join(failures...)
}

// locateVolume returns the existing volume that s belongs to, or nil.
func (e *Engine) locateVolume(ctx context.Context, s model.Source) (*hostVolume, error) {
	if !volumeNameRe.MatchString(s.Volume) {
		return nil, fmt.Errorf("invalid volume name %q", s.Volume)
	}
	existing, err := e.volumeNames(ctx)
	if err != nil {
		return nil, err
	}
	name := s.Volume
	if e.inv == nil && (!existing[name] || dockerx.IsAnonymousName(name)) && !e.inventoryTried {
		// A single source is restored without the inventory, which knows the labels of its volume
		// and the container of an anonymous one.
		e.inventoryTried = true
		if err := e.loadSetInventory(ctx); err != nil {
			e.warn("volume %s: the Docker inventory of this set is not available (%v); check the labels of the volume and which container uses it", name, err)
		}
	}
	if dockerx.IsAnonymousName(name) {
		now, err := e.anonymousNow(ctx, name)
		if err != nil {
			return nil, err
		}
		if now != "" {
			name = now
		}
	}
	if !existing[name] {
		return nil, nil
	}
	return e.inspectVolume(ctx, name)
}

// volumeForRestore is locateVolume that creates the volume when this host does not have it.
func (e *Engine) volumeForRestore(ctx context.Context, s model.Source) (*hostVolume, error) {
	v, err := e.locateVolume(ctx, s)
	if err != nil {
		return nil, err
	}
	if v == nil {
		if err := e.createVolume(ctx, s.Volume); err != nil {
			return nil, err
		}
		if v, err = e.inspectVolume(ctx, s.Volume); err != nil {
			return nil, err
		}
	}
	if dockerx.IsAnonymousName(s.Volume) {
		if v.name != s.Volume {
			e.pf("  anonymous volume %s is now %s\n", s.Volume, v.name)
		} else if users := e.volumeUsers(s.Volume); users != "" {
			e.manualOnce(fmt.Sprintf("the data of anonymous volume %s is restored, but Docker Compose does not recreate its container; attach the volume by name when you recreate it (%s)", s.Volume, users))
		}
	}
	return v, nil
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
	return strings.Join(users, ", ")
}

// ---- what `compose create` does to volumes ----

// volumesBefore is the state of the volumes right before `compose create`.
type volumesBefore struct {
	existing map[string]bool
	archived map[string]*hostVolume // named volumes with restored data, by source ID
	empty    map[string]bool        // those that are empty in the backup, by source ID
}

func (e *Engine) observeVolumes(ctx context.Context) (*volumesBefore, error) {
	b := &volumesBefore{archived: map[string]*hostVolume{}, empty: map[string]bool{}}
	var err error
	for _, r := range e.man.Results {
		if r.Archive == nil || (r.Source.Kind != model.KindVolume && !inVolume(r.Source)) {
			continue
		}
		if b.existing == nil {
			if b.existing, err = e.volumeNames(ctx); err != nil {
				return nil, err
			}
		}
		if dockerx.IsAnonymousName(r.Source.Volume) {
			continue
		}
		v, err := e.inspectVolume(ctx, r.Source.Volume)
		if err != nil {
			return nil, err
		}
		b.archived[r.Source.ID] = v
		if r.Source.Kind == model.KindVolume {
			if b.empty[r.Source.ID], err = isEmptyDir(v.dir); err != nil {
				return nil, err
			}
		}
	}
	return b, nil
}

// recordNewVolumes runs right after `compose create` of each project. It records what Docker has put
// into the anonymous volumes that did not exist before.
func (e *Engine) recordNewVolumes(ctx context.Context, before *volumesBefore) error {
	for _, r := range e.man.Results {
		s := r.Source
		if r.Archive == nil || !e.inAnonymousVolume(s) {
			continue
		}
		name, err := e.anonymousNow(ctx, s.Volume)
		if err != nil || name == "" || before.existing[name] || !dockerx.IsAnonymousName(name) || e.seeded[name] != "" {
			continue // the phase that restores the volume reports the error
		}
		v, err := e.inspectVolume(ctx, name)
		if err == nil {
			err = e.seal(ctx, v)
		}
		if err != nil {
			return err
		}
	}
	return e.saveProgress()
}

// checkVolumes runs after `compose create`, before any container starts. It proves that compose has
// kept the restored volumes and that the containers use them, and reports image files in volumes
// that are empty in the backup.
func (e *Engine) checkVolumes(ctx context.Context, before *volumesBefore) error {
	var failures []error
	for _, r := range e.man.Results {
		s := r.Source
		was := before.archived[s.ID]
		if was == nil {
			continue
		}
		now, err := e.inspectVolume(ctx, s.Volume)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if now.id != was.id {
			failures = append(failures, fmt.Errorf("docker compose replaced volume %s; its compose file configures the volume differently than the backup", s.Volume))
			continue
		}
		if before.empty[s.ID] {
			files, err := filesBelow(now.dir)
			if err != nil {
				failures = append(failures, err)
			}
			e.noteImageFiles(s.ID, now.dir, files)
		}
	}
	return errors.Join(append(failures, e.verifyMounts(ctx))...)
}

// reportComposeDifferences warns when the compose file on this host wants a restored volume
// elsewhere. Compose keeps the existing volume then, so the containers do see the restored data.
func (e *Engine) reportComposeDifferences(ctx context.Context, project string, composeArgs []string, before *volumesBefore) {
	if len(before.archived) == 0 {
		return
	}
	out, err := e.D.Run(ctx, append(slices.Clone(composeArgs), "config", "--format", "json")...)
	if err != nil {
		return // informational only; `compose create` reports an unusable file
	}
	var cfg struct {
		Volumes map[string]struct {
			Name     string         `json:"name"`
			Options  map[string]any `json:"driver_opts"`
			External bool           `json:"external"`
		} `json:"volumes"`
	}
	if json.Unmarshal(out, &cfg) != nil {
		return
	}
	for _, key := range slices.Sorted(maps.Keys(cfg.Volumes)) {
		want := cfg.Volumes[key]
		for _, v := range before.archived {
			if want.External || v.name != want.Name {
				continue
			}
			options := map[string]string{}
			for k, o := range want.Options {
				options[k] = fmt.Sprint(o)
			}
			if !maps.Equal(options, v.options) {
				e.warn("compose project %s configures volume %s with the options %v, but the volume has %v; its containers use the data in %s. Correct the compose file: a later `docker compose up` offers to delete and recreate the volume", project, v.name, options, v.options, v.dir)
			}
		}
	}
}

// ---- anonymous volumes that belong to this restore ----

// neverStarted reports whether no container that mounts the volume was ever started. A container
// that is running can change files unnoticed (mmap), so a fingerprint alone proves nothing.
func (e *Engine) neverStarted(ctx context.Context, volume string) bool {
	out, err := e.D.Run(ctx, "ps", "-aq", "--no-trunc", "--filter", "volume="+volume)
	ids := strings.Fields(string(out))
	if err != nil || len(ids) == 0 {
		return false
	}
	out, err = e.D.Run(ctx, append([]string{"inspect", "-f", "{{.State.StartedAt}}"}, ids...)...)
	started := strings.Fields(string(out))
	return err == nil && len(started) == len(ids) && !slices.ContainsFunc(started, func(t string) bool { return !strings.HasPrefix(t, "0001-01-01T00:00:00") })
}

// fingerprint identifies a volume of this Docker daemon together with everything in it. It covers
// what the containers of the moment cannot tell: one that has run, written and been removed.
func (e *Engine) fingerprint(ctx context.Context, v *hostVolume) (string, error) {
	daemon, err := e.D.Run(ctx, "info", "-f", "{{.ID}}")
	if err != nil {
		return "", err
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\n%s\n", strings.TrimSpace(string(daemon)), v.id)
	err = filepath.WalkDir(v.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok {
			return errors.New("no inode information")
		}
		fmt.Fprintf(h, "%q %d %d %d %d.%d %d.%d\n", p, st.Mode, st.Ino, st.Size, st.Mtim.Sec, st.Mtim.Nsec, st.Ctim.Sec, st.Ctim.Nsec)
		return nil
	})
	return hex.EncodeToString(h.Sum(nil)), err
}

// seal records that everything in v comes from its image or from this restore.
func (e *Engine) seal(ctx context.Context, v *hostVolume) error {
	delete(e.seeded, v.name)
	if !e.neverStarted(ctx, v.name) {
		return nil
	}
	sum, err := e.fingerprint(ctx, v)
	if err != nil {
		return fmt.Errorf("volume %s: %w", v.name, err)
	}
	e.seeded[v.name] = sum
	return nil
}

// untouched reports whether nobody but Docker and this restore can have written to v.
func (e *Engine) untouched(ctx context.Context, v *hostVolume) (bool, error) {
	want := e.seeded[v.name]
	if want == "" {
		return false, nil
	}
	sum, err := e.fingerprint(ctx, v)
	return err == nil && sum == want && e.neverStarted(ctx, v.name), err
}

// ---- files ----

func isEmptyDir(dir string) (bool, error) {
	ents, err := os.ReadDir(dir)
	return len(ents) == 0, err
}

// filesBelow lists everything below dir except directories, relative to dir.
func filesBelow(dir string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		out = append(out, rel)
		return err
	})
	return out, err
}

func (e *Engine) noteImageFiles(id, dir string, files []string) {
	delete(e.imageFiles, id)
	var list fileList
	for _, f := range files {
		list.add(filepath.Join(dir, f))
	}
	if list.Count > 0 {
		e.imageFiles[id] = list
	}
}

// symlinkAbove returns the first parent of rel that is a symlink. A container controls what is in
// its volume, and a link in there means a path of the container, not of this host.
func symlinkAbove(dir, rel string) string {
	parts := strings.Split(filepath.Clean(rel), "/")
	p := dir
	for _, part := range parts[:len(parts)-1] {
		p = filepath.Join(p, part)
		st, err := os.Lstat(p)
		if err != nil {
			return ""
		}
		if st.Mode()&fs.ModeSymlink != 0 {
			return p
		}
	}
	return ""
}
