package restore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"syscall"

	"gokupper/internal/dockerx"
	"gokupper/internal/model"
)

// While Docker creates a container, it copies the files an image has at the path of an EMPTY volume
// into that volume. A restore must neither mistake these image files for user data nor delete
// anything to get rid of them. So named volumes are created with their recorded labels and options
// and filled BEFORE `compose create`; Docker then has nothing to copy.
//
// An anonymous volume only comes into being with its container. Right after `compose create`, the
// restore records a fingerprint of the image files in it (restoreState.Seeded). As long as the
// fingerprint matches, nobody has touched the volume and the backup may be extracted over these
// files. Otherwise they count as existing data. Nothing is ever removed from a volume.

var volumeNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

const (
	labelComposeProject  = "com.docker.compose.project"
	labelAnonymousVolume = "com.docker.volume.anonymous"
)

// hostVolume is a volume of this host.
type hostVolume struct {
	name    string
	dir     string // directory with its files
	bind    bool   // dir is a host directory that the volume only refers to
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
		v.bind = true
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

// anonymousNow finds the volume that took the place of a backed-up anonymous volume: Docker names
// it anew with every container, so it is looked up through the container and the path it was
// mounted at. It returns "" when no Compose container used the volume. If one did, but the new
// volume cannot be determined, that is an error: under its old name nobody would see the data.
func (e *Engine) anonymousNow(ctx context.Context, name string) (string, error) {
	out, err := e.D.Run(ctx, "ps", "-a", "--format", "{{.Names}}")
	if err != nil {
		return "", err
	}
	present := strings.FieldsFunc(string(out), func(r rune) bool { return r == '\n' || r == ',' })
	var failures []error
	for _, c := range e.conts {
		for _, m := range c.Mounts {
			if m.Type != "volume" || m.Name != name {
				continue
			}
			if !slices.Contains(present, c.Name) {
				if c.ComposeProject != "" {
					failures = append(failures, fmt.Errorf("container %s, which gets a new anonymous volume at %s, does not exist on this host; create it first", c.Name, m.Destination))
				}
				continue
			}
			out, err := e.D.Run(ctx, "inspect", c.Name)
			if err != nil {
				return "", fmt.Errorf("cannot determine the anonymous volume of container %s: %w", c.Name, err)
			}
			cs, err := dockerx.ParseContainers(ctx, out, nil)
			if err != nil || len(cs) != 1 {
				return "", fmt.Errorf("cannot determine the anonymous volume of container %s: unexpected docker inspect output", c.Name)
			}
			for _, now := range cs[0].Mounts {
				if now.Type == "volume" && now.Destination == m.Destination && now.Name != "" {
					return now.Name, nil
				}
			}
			if c.ComposeProject != "" {
				failures = append(failures, fmt.Errorf("container %s has no volume at %s on this host, where the backup has anonymous volume %s", c.Name, m.Destination, name))
			}
		}
	}
	return "", errors.Join(failures...)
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
			e.manualOnce(fmt.Sprintf("the data of anonymous volume %s is restored, but its container was not created by Docker Compose; attach the volume by name when you recreate it (%s)", s.Volume, users))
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

// checkVolumes runs right after `compose create`, before any container starts. It proves that
// compose has kept the restored volumes, reports image files in volumes that are empty in the
// backup, and records the fingerprints of new anonymous volumes.
func (e *Engine) checkVolumes(ctx context.Context, before *volumesBefore) error {
	var failures []error
	for _, r := range e.man.Results {
		s := r.Source
		if r.Archive == nil || (s.Kind != model.KindVolume && !inVolume(s)) {
			continue
		}
		if was := before.archived[s.ID]; was != nil {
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
			continue
		}
		name, err := e.anonymousNow(ctx, s.Volume)
		if err != nil || name == "" || before.existing[name] || !dockerx.IsAnonymousName(name) {
			continue // the phase that restores the volume reports the error
		}
		v, err := e.inspectVolume(ctx, name)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if err := e.seal(v); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(append(failures, e.saveProgress())...)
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

// ---- fingerprints of anonymous volumes ----

// fingerprint changes whenever anything below dir is created, changed, replaced or removed: the
// kernel updates ctime on every change and no program can set it.
func fingerprint(dir string) (string, error) {
	h := sha256.New()
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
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
func (e *Engine) seal(v *hostVolume) error {
	sum, err := fingerprint(v.dir)
	if err != nil {
		return fmt.Errorf("volume %s: %w", v.name, err)
	}
	e.seeded[v.name] = sum
	return nil
}

// untouched reports whether nobody but Docker and this restore has written to v.
func (e *Engine) untouched(v *hostVolume) (bool, error) {
	want := e.seeded[v.name]
	if want == "" {
		return false, nil
	}
	sum, err := fingerprint(v.dir)
	return sum == want, err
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

// ---- is the data of a finished source still there? ----

// place identifies where the data of s lives on this host: the volume, or the volumes of its
// database container. "" means that this cannot be determined.
func (e *Engine) place(ctx context.Context, s model.Source) string {
	switch {
	case s.Kind == model.KindVolume || (inVolume(s) && !e.opts.FilesOnly):
		if v, err := e.locateVolume(ctx, s); err == nil && v != nil {
			return v.id
		}
	case model.IsDatabase(s.Kind):
		out, err := e.D.Run(ctx, "inspect", s.Container)
		if err != nil {
			return ""
		}
		cs, err := dockerx.ParseContainers(ctx, out, nil)
		if err != nil || len(cs) != 1 {
			return ""
		}
		var ids []string
		for _, m := range cs[0].Mounts {
			if m.Type == "volume" {
				created, err := e.D.Run(ctx, "volume", "inspect", "-f", "{{.CreatedAt}}", m.Name)
				if err != nil {
					return ""
				}
				ids = append(ids, m.Name+" "+strings.TrimSpace(string(created)))
			} else if st, err := os.Stat(m.Source); err == nil && st.IsDir() {
				if sys, ok := st.Sys().(*syscall.Stat_t); ok {
					ids = append(ids, fmt.Sprintf("%s %d:%d", m.Source, sys.Dev, sys.Ino))
				}
			}
		}
		if len(ids) == 0 {
			return "container " + cs[0].ID // the data is in its writable layer
		}
		slices.Sort(ids)
		return strings.Join(ids, ", ")
	}
	return ""
}

// stillRestored checks a source that an earlier run has finished. The operator may have recreated a
// volume or removed a directory since; --resume must not count such a source as restored.
func (e *Engine) stillRestored(ctx context.Context, r model.SourceResult) bool {
	s := r.Source
	exists := func(p string) bool {
		_, err := os.Lstat(filepath.Join(e.opts.Root, p))
		return err == nil
	}
	switch {
	case s.Kind == model.KindVolume || (inVolume(s) && !e.opts.FilesOnly):
		v, err := e.locateVolume(ctx, s)
		if err != nil || v == nil || v.id != e.places[s.ID] {
			return false
		}
		if s.Kind == model.KindVolume {
			empty, err := isEmptyDir(v.dir)
			return err == nil && !empty // extracting an empty archive again costs nothing
		}
		root, err := os.OpenRoot(v.dir)
		if err != nil {
			return false
		}
		defer root.Close()
		_, err = root.Lstat(strings.TrimPrefix(s.Meta["volume_relpath"], "/"))
		return err == nil
	case model.IsDatabase(s.Kind):
		now := e.place(ctx, s)
		return now != "" && now == e.places[s.ID]
	case s.Kind == model.KindProject || s.Kind == model.KindBind || s.Kind == model.KindSQLite:
		return exists(s.Path)
	case s.Kind == model.KindFiles:
		return !slices.ContainsFunc(s.Files, func(f string) bool { return !exists(f) })
	}
	return true
}

// recheckDone forgets sources finished by an earlier run whose data is gone, so that they are restored again.
func (e *Engine) recheckDone(ctx context.Context, rs []model.SourceResult) {
	for _, r := range rs {
		id := r.Source.ID
		if e.unverified[id] {
			delete(e.unverified, id)
			if e.stillRestored(ctx, r) {
				continue
			}
			e.pf("  %s changed on this host after it was restored; restoring it again\n", id)
			delete(e.done, id)
			delete(e.places, id)
		}
	}
}
