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

// containerNames lists the containers of this host, running or not.
func (e *Engine) containerNames(ctx context.Context) (map[string]bool, error) {
	out, err := e.D.Run(ctx, "ps", "-a", "--format", "{{.Names}}")
	names := map[string]bool{}
	for _, n := range strings.FieldsFunc(string(out), func(r rune) bool { return r == '\n' || r == ',' }) {
		names[n] = true
	}
	return names, err
}

// mount is what a container has at one path.
type mount struct{ kind, volume, subpath, source string }

func mountsOf(c *dockerx.Container) map[string]mount {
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
	out := map[string]mount{}
	for dest := range raw.HostConfig.Tmpfs {
		out[path.Clean(dest)] = mount{kind: "tmpfs"}
	}
	for _, m := range c.Mounts {
		mt := mount{kind: m.Type, volume: m.Name, source: m.Source}
		for _, o := range raw.HostConfig.Mounts {
			if path.Clean(o.Target) == path.Clean(m.Destination) {
				mt.subpath = strings.Trim(path.Clean("/"+o.VolumeOptions.Subpath), "/")
			}
		}
		out[path.Clean(m.Destination)] = mt
	}
	return out
}

// hostMounts returns the mounts of a container of this host.
func (e *Engine) hostMounts(ctx context.Context, name string) (map[string]mount, error) {
	out, err := e.D.Run(ctx, "inspect", name)
	if err != nil {
		return nil, fmt.Errorf("cannot determine the mounts of container %s: %w", name, err)
	}
	cs, err := dockerx.ParseContainers(ctx, out, nil)
	if err != nil || len(cs) != 1 {
		return nil, fmt.Errorf("cannot determine the mounts of container %s: unexpected docker inspect output", name)
	}
	return mountsOf(&cs[0]), nil
}

// archivedVolumes returns the volumes that this set has data for.
func (e *Engine) archivedVolumes() map[string]bool {
	names := map[string]bool{}
	for _, r := range e.man.Results {
		if r.Archive != nil && (r.Source.Kind == model.KindVolume || inVolume(r.Source)) {
			names[r.Source.Volume] = true
		}
	}
	return names
}

// anonymousNow finds the volume that took the place of a backed-up anonymous volume: Docker names
// it anew with every container, so it is looked up through the container and the path it was
// mounted at. It returns "" when nothing took its place, because Compose did not bring the container
// back or the image no longer declares the volume. A volume that already takes the place of another
// one is refused: the data of the two would be mixed.
func (e *Engine) anonymousNow(ctx context.Context, name string) (string, error) {
	present, err := e.containerNames(ctx)
	if err != nil {
		return "", err
	}
	archived := e.archivedVolumes()
	replaces := map[string][]string{} // volume of this host -> volumes of the backup, in order
	for _, c := range e.conts {
		var now map[string]mount
		for _, m := range c.Mounts {
			if m.Type != "volume" || !archived[m.Name] || !dockerx.IsAnonymousName(m.Name) {
				continue
			}
			if !present[c.Name] {
				if m.Name == name && e.opts.SourceID != "" && c.ComposeProject != "" && c.Running {
					return "", fmt.Errorf("container %s, which gets a new anonymous volume at %s, does not exist on this host; create it first", c.Name, m.Destination)
				}
				continue
			}
			if now == nil {
				if now, err = e.hostMounts(ctx, c.Name); err != nil {
					return "", err
				}
			}
			if is := now[path.Clean(m.Destination)]; is.kind == "volume" && !slices.Contains(replaces[is.volume], m.Name) {
				replaces[is.volume] = append(replaces[is.volume], m.Name)
			}
		}
	}
	for _, target := range slices.Sorted(maps.Keys(replaces)) {
		from := replaces[target]
		if !slices.Contains(from, name) {
			continue
		}
		if archived[target] && !slices.Contains(from, target) {
			from = append(from, target)
		}
		if len(from) > 1 {
			return "", fmt.Errorf("volumes %s of the backup would all be restored into volume %s, because containers share it on this host; give each its own volume in the compose file and repeat the restore", strings.Join(from, " and "), target)
		}
		return target, nil
	}
	return "", nil
}

// checkVolumeDirs refuses named volumes that are different names for one directory of this host.
func (e *Engine) checkVolumeDirs(ctx context.Context) error {
	existing, err := e.volumeNames(ctx)
	if err != nil {
		return err
	}
	users := map[string]string{}
	for _, name := range slices.Sorted(maps.Keys(e.archivedVolumes())) {
		dir := bindDevice(e.vols[name].Options)
		if existing[name] {
			v, err := e.inspectVolume(ctx, name)
			if err != nil {
				continue // reported when the volume is restored
			}
			dir = v.dir
		}
		if dir == "" {
			continue
		}
		dir = resolved(dir)
		other := users[dir]
		if other != "" && (bindDevice(e.vols[name].Options) == "" || bindDevice(e.vols[name].Options) != bindDevice(e.vols[other].Options)) {
			return fmt.Errorf("volumes %s and %s of the backup would both be restored into %s; give each its own directory and repeat the restore", other, name, dir)
		}
		users[dir] = name
	}
	return nil
}

func resolved(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// restoresPath reports whether the set has data for a directory or file that a container binds.
func (e *Engine) restoresPath(p string) bool {
	return e.holder(model.Source{Path: p}) != nil || slices.ContainsFunc(e.man.Results, func(r model.SourceResult) bool {
		s := r.Source
		switch {
		case r.Archive == nil || inVolume(s):
			return false
		case s.Kind == model.KindFiles:
			return slices.ContainsFunc(s.Files, func(f string) bool { return isBelow(p, f) })
		}
		return (s.Kind == model.KindProject || s.Kind == model.KindBind || s.Kind == model.KindSQLite) && isBelow(p, s.Path)
	})
}

// verifyMounts compares, before anything starts, where the containers look for restored data with
// where they had it in the backup. It also remembers the containers that Compose did not bring back.
func (e *Engine) verifyMounts(ctx context.Context) error {
	if e.inv == nil || e.opts.SourceID != "" {
		return nil
	}
	present, err := e.containerNames(ctx)
	if err != nil {
		return err
	}
	archived := e.archivedVolumes()
	var failures []error
	for i := range e.conts {
		c := &e.conts[i]
		if !present[c.Name] {
			if c.ComposeProject != "" {
				e.absent[c.Name] = true
			}
			continue
		}
		then := mountsOf(c)
		maps.DeleteFunc(then, func(_ string, m mount) bool {
			return !(m.kind == "volume" && archived[m.volume]) && !(m.kind == "bind" && e.restoresPath(m.source))
		})
		if len(then) == 0 {
			continue
		}
		now, err := e.hostMounts(ctx, c.Name)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		for _, dest := range slices.Sorted(maps.Keys(then)) {
			if err := e.verifyMount(ctx, c, dest, then[dest], now); err != nil {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}

func (e *Engine) verifyMount(ctx context.Context, c *dockerx.Container, dest string, was mount, now map[string]mount) error {
	is := now[dest]
	differs := func(data, what, now, then string) error {
		return fmt.Errorf("container %s would not see the restored data of %s at %s: the %s is %q, but was %q in the backup; correct its compose file, or remove the container, and repeat the restore", c.Name, data, dest, what, now, then)
	}
	var dir string // of this host, that the container sees at dest
	if was.kind == "bind" {
		if is.kind != "bind" || resolved(is.source) != resolved(was.source) {
			return differs(was.source, "source", is.source, was.source)
		}
		dir = is.source
	} else {
		want := was.volume
		if dockerx.IsAnonymousName(want) {
			var err error
			if want, err = e.anonymousNow(ctx, want); err != nil || want == "" {
				return err
			}
		}
		if is.kind != "volume" || is.volume != want {
			return differs("volume "+was.volume, "volume", is.volume, want)
		}
		if is.subpath != was.subpath {
			return differs("volume "+was.volume, "subpath", is.subpath, was.subpath)
		}
		v, err := e.inspectVolume(ctx, want)
		if err != nil {
			return err
		}
		dir = filepath.Join(v.dir, is.subpath)
	}
	// A mount below dest hides what the volume or directory has there.
	before := mountsOf(c)
	for _, other := range slices.Sorted(maps.Keys(now)) {
		if other == dest || !isBelow(dest, other) || before[other].kind == now[other].kind {
			continue
		}
		hidden := filepath.Join(dir, strings.TrimPrefix(other, dest))
		st, err := os.Lstat(hidden)
		if err == nil && st.IsDir() {
			if empty, derr := isEmptyDir(hidden); derr == nil && empty {
				err = fs.ErrNotExist
			}
		}
		if errors.Is(err, fs.ErrNotExist) {
			e.warn("container %s has a %s at %s that it did not have in the backup; it hides no restored file", c.Name, now[other].kind, other)
			continue
		}
		return differs(cmp.Or(was.volume, was.source), "mount below it", now[other].kind+" at "+other, before[other].kind)
	}
	return nil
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
			e.manualOnce(fmt.Sprintf("the data of anonymous volume %s is restored, but no container of Docker Compose uses it now; attach the volume by name where it is needed (%s)", s.Volume, users))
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

// checkVolumes runs after `compose create`. It proves that compose has kept the restored volumes, and
// reports image files in volumes that are empty in the backup.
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
	return errors.Join(failures...)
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
