package discover

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"gokupper/internal/config"
	"gokupper/internal/dbs"
	"gokupper/internal/dockerx"
	"gokupper/internal/model"
	"gokupper/internal/sysutil"
)

// Dep is an application -> database/service dependency used for restore ordering.
type Dep struct {
	From string `json:"from"`
	To   string `json:"to"`
	Kind string `json:"kind"`
	Why  string `json:"why"`
}

// Inventory is the result of one discovery run.
type Inventory struct {
	Time          time.Time
	DockerVersion string
	DockerErr     string
	Containers    []dockerx.Container
	Volumes       []dockerx.Volume
	Networks      []dockerx.Network
	Images        []dockerx.ImageInfo
	Instances     []*dbs.Instance
	Sources       []*model.Source
	SQLite        []SQLiteFile
	Deps          []Dep
	Notes         []string
	// ExcludedContainers are filtered out by containers.include/exclude; they are not part of the backup.
	ExcludedContainers map[string]bool
	// NestedMounts are the mount points below a source that discovery has accounted for.
	NestedMounts map[string]bool
}

// Builder runs discovery.
type Builder struct {
	Cfg   *config.Config
	D     *dockerx.Docker
	Probe bool
	Log   func(format string, a ...any)
	// Logger receives secrets resolved while probing databases (nil-safe, optional).
	// It is deliberately not named Log to keep the diagnose callback above intact.
	Logger *sysutil.Logger
	// ImageDigest returns the digest a registry has for an image name; nil asks the real one.
	ImageDigest func(ctx context.Context, name string) (string, error)
}

var prefixes = map[string]string{
	model.KindConfig: "cfg", model.KindDockerInventory: "dinv", model.KindSystemConfig: "sys",
	model.KindPostgres: "pg", model.KindPostgresGlobals: "pgg", model.KindMongo: "mongo",
	model.KindMySQL: "mysql", model.KindMySQLUsers: "mysqlu", model.KindRedis: "redis",
	model.KindSQLite: "sqlite", model.KindVolume: "vol", model.KindProject: "proj",
	model.KindBind: "bind", model.KindFiles: "files", model.KindImage: "img",
}

// SourceID is stable across runs for the same logical source.
func SourceID(kind, key string) string {
	h := sha256.Sum256([]byte(kind + "\x00" + key))
	return prefixes[kind] + "-" + hex.EncodeToString(h[:])[:8]
}

// RestoreRank orders the manifest (restore engine additionally enforces phase ordering).
func RestoreRank(kind string) int {
	switch kind {
	case model.KindConfig:
		return 0
	case model.KindDockerInventory:
		return 1
	case model.KindSystemConfig:
		return 5
	case model.KindProject, model.KindBind, model.KindFiles:
		return 10
	case model.KindImage:
		return 15
	case model.KindVolume:
		return 20
	case model.KindSQLite:
		return 30
	case model.KindPostgresGlobals, model.KindMySQLUsers:
		return 40
	}
	return 45
}

func (b *Builder) logf(f string, a ...any) {
	if b.Log != nil {
		b.Log(f, a...)
	}
}

func matchAny(pats []string, name string) bool {
	for _, p := range pats {
		if ok, _ := path.Match(p, name); ok || p == name {
			return true
		}
	}
	return false
}

func within(parent, child string) bool {
	parent, child = filepath.Clean(parent), filepath.Clean(child)
	if parent == "/" {
		return true
	}
	return child == parent || strings.HasPrefix(child, parent+"/")
}

func canon(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

func devIno(p string) (uint64, uint64, bool) {
	st, err := os.Stat(p)
	if err != nil {
		return 0, 0, false
	}
	s, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(s.Dev), s.Ino, true
}

// Build performs the full discovery.
func (b *Builder) Build(ctx context.Context) (*Inventory, error) {
	inv := &Inventory{Time: time.Now().UTC()}
	cfg := b.Cfg
	add := func(s *model.Source) *model.Source {
		if s.ID == "" {
			key := s.Path
			switch s.Kind {
			case model.KindVolume:
				key = s.Volume
			case model.KindImage:
				key = s.Image
			case model.KindConfig, model.KindDockerInventory, model.KindSystemConfig:
				key = s.Kind
			case model.KindFiles:
				key = strings.Join(s.Files, "\n")
			}
			if s.DBType != "" {
				key = s.Container + "/" + s.DBName
			}
			s.ID = SourceID(s.Kind, key)
		}
		if s.State == "" {
			s.State = model.StateDetected
		}
		s.RestoreRank = RestoreRank(s.Kind)
		inv.Sources = append(inv.Sources, s)
		return s
	}

	// ---- recovery sources ----
	add(&model.Source{Kind: model.KindConfig, Name: "gokupper-config"})
	add(&model.Source{Kind: model.KindDockerInventory, Name: "docker-inventory"})
	var sysFiles []string
	for _, p := range cfg.SystemPaths {
		if _, err := os.Lstat(p); err == nil {
			sysFiles = append(sysFiles, p)
		}
	}
	if len(sysFiles) > 0 {
		add(&model.Source{Kind: model.KindSystemConfig, Name: "system-config", Path: "/", Files: sysFiles, Meta: map[string]string{"recurse": "1"}})
	}

	// ---- docker facts ----
	noteDockerError := func(code string, err error) {
		if inv.DockerErr == "" {
			inv.DockerErr = err.Error()
		} else {
			inv.DockerErr += "\n" + err.Error()
		}
		inv.Notes = append(inv.Notes, code+": "+err.Error())
	}
	var containers []dockerx.Container
	var volumes []dockerx.Volume
	if cfg.Discovery.Docker {
		ver, err := b.D.Available(ctx)
		if err != nil {
			noteDockerError("DOCKER_UNAVAILABLE", err)
		} else {
			inv.DockerVersion = ver
			noteVanished := func(kind string, gone []dockerx.Vanished) {
				for _, v := range gone {
					n := fmt.Sprintf("%s_VANISHED: %s was removed while the backup looked at it and is not part of it", kind, v.Name)
					inv.Notes = append(inv.Notes, n)
					b.logf("%s", n)
				}
			}
			var gone []dockerx.Vanished
			if containers, gone, err = b.D.Containers(ctx, true); err != nil {
				return nil, fmt.Errorf("docker containers: %w", err)
			}
			noteVanished("CONTAINER", gone)
			if volumes, gone, err = b.D.Volumes(ctx); err != nil {
				return nil, fmt.Errorf("docker volumes: %w", err)
			}
			noteVanished("VOLUME", gone)
			if inv.Networks, gone, err = b.D.Networks(ctx); err != nil {
				noteDockerError("DOCKER_NETWORK_INVENTORY_FAILED", err)
			}
			noteVanished("NETWORK", gone)
		}
	}
	inv.Containers, inv.Volumes = containers, volumes
	excludedContainer := map[string]bool{}
	for _, c := range containers {
		if (len(cfg.Containers.Include) > 0 && !matchAny(cfg.Containers.Include, c.Name)) || matchAny(cfg.Containers.Exclude, c.Name) {
			excludedContainer[c.Name] = true
		}
	}
	inv.ExcludedContainers = excludedContainer
	groupOf := func(c *dockerx.Container) string { return cmp.Or(c.ComposeProject, c.Name) }

	// ---- database instances ----
	volCoveredBy := map[string]string{} // volume -> reason
	volBlocked := map[string]string{}   // volume -> state:reason (running DB with no usable dump)
	bindBlocked := map[string]string{}  // canonical host bind path -> state:reason (same, for bind mounts)
	for i := range containers {
		c := &containers[i]
		kind, ev, ok := dbs.Detect(c)
		if !ok {
			continue
		}
		in := &dbs.Instance{C: c, Kind: kind, Evidence: ev, DataDirs: dbs.DataDirsFor(c, kind)}
		inv.Instances = append(inv.Instances, in)
		stype := dbSourceKind(kind)
		placeholder := func(state, reason string) {
			add(&model.Source{Kind: stype, Name: c.Name, State: state, Reason: reason, Container: c.Name, DBType: kind, Group: groupOf(c), Image: c.Image})
		}
		if excludedContainer[c.Name] {
			in.State = "skipped"
			placeholder(model.StateExcluded, "container excluded by configuration")
			continue
		}
		if !c.Running {
			in.Cold = true
			in.State = "cold"
			inv.Notes = append(inv.Notes, fmt.Sprintf("STOPPED_DB: %s (%s) is stopped: its data volume is archived raw (a stopped database is consistent)", c.Name, kind))
			continue
		}
		adapter := dbs.AdapterFor(kind)
		env := &dbs.Env{D: b.D, Cfg: cfg, Log: b.Logger}
		if !b.Probe {
			in.State = "unprobed"
			placeholder(model.StateDetected, "not probed (discover --no-probe)")
			continue
		}
		if err := adapter.Probe(ctx, env, in); err != nil {
			b.logf("probe %s: %s", c.Name, in.State)
			switch in.State {
			case "auth_failed", "unreachable":
				placeholder(model.StateRequiresConfig, "DB_"+strings.ToUpper(in.State)+": "+in.Reason)
			case "unsupported":
				placeholder(model.StateUnsupported, in.Reason)
			case "cache_only", "skipped":
				placeholder(model.StateExcluded, in.Reason)
			default:
				placeholder(model.StateFailed, in.Reason)
			}
			markData(c, in, in.State, in.Reason, volBlocked, bindBlocked)
			continue
		}
		markData(c, in, "ok", "", volCoveredBy, bindBlocked)
		for _, n := range in.Notes {
			inv.Notes = append(inv.Notes, fmt.Sprintf("CONSISTENCY: %s: %s", c.Name, n))
		}
		for _, db := range in.DBs {
			s := &model.Source{Kind: stype, Name: c.Name + "/" + db.Name, Container: c.Name, DBType: kind, DBName: db.Name,
				DBVersion: in.Version, Group: groupOf(c), Image: c.Image, Meta: map[string]string{"owner": db.Owner, "note": db.Note, "major": in.Major}}
			s.Notes = append(s.Notes, in.Notes...)
			add(s)
		}
		if a := adapter.GlobalsEntry(); a != "" {
			gk := model.KindPostgresGlobals
			if stype == model.KindMySQL {
				gk = model.KindMySQLUsers
			}
			add(&model.Source{Kind: gk, Name: c.Name + "/globals", Container: c.Name, DBType: kind, DBName: "_globals", DBVersion: in.Version, Group: groupOf(c),
				Meta: map[string]string{"major": in.Major}})
		}
	}

	// ---- path sources: host dirs ----
	type pathSrc struct {
		src  *model.Source
		path string
	}
	var pathSources []pathSrc
	addPath := func(s *model.Source) {
		add(s)
		pathSources = append(pathSources, pathSrc{s, s.Path})
	}
	excludesFor := func(root string, projName string) []string {
		var ex []string
		for _, p := range cfg.Exclude.Paths {
			if within(root, p) && filepath.Clean(p) != filepath.Clean(root) {
				ex = append(ex, filepath.Clean(p))
			}
		}
		for _, rel := range cfg.Exclude.Projects[projName] {
			ex = append(ex, filepath.Join(root, rel))
		}
		return ex
	}
	isExcludedPath := func(p string) bool {
		for _, e := range cfg.Exclude.Paths {
			if filepath.Clean(e) == filepath.Clean(p) {
				return true
			}
		}
		return false
	}
	for _, h := range cfg.HostDirs {
		st, err := os.Stat(h.Path)
		if err != nil || !st.IsDir() {
			inv.Notes = append(inv.Notes, "HOST_DIR_MISSING: "+h.Path)
			continue
		}
		if h.Mode == "whole" {
			s := &model.Source{Kind: model.KindProject, Name: filepath.Base(h.Path), Path: filepath.Clean(h.Path), Group: filepath.Base(h.Path)}
			s.Excludes = excludesFor(s.Path, s.Name)
			if isExcludedPath(s.Path) {
				s.State, s.Reason = model.StateExcluded, "excluded by configuration"
			}
			addPath(s)
			continue
		}
		ents, err := os.ReadDir(h.Path)
		if err != nil {
			inv.Notes = append(inv.Notes, "HOST_DIR_UNREADABLE: "+h.Path)
			continue
		}
		var loose []string
		for _, e := range ents {
			full := filepath.Join(h.Path, e.Name())
			if e.Type()&os.ModeSymlink != 0 || !e.IsDir() {
				loose = append(loose, full)
				continue
			}
			s := &model.Source{Kind: model.KindProject, Name: e.Name(), Path: full, Group: e.Name()}
			s.Excludes = excludesFor(full, e.Name())
			if isExcludedPath(full) {
				s.State, s.Reason = model.StateExcluded, "excluded by configuration"
			}
			if dev1, _, ok1 := devIno(full); ok1 {
				if dev2, _, ok2 := devIno(h.Path); ok2 && dev1 != dev2 {
					s.Note("project is a separate mount point; archived with --one-file-system semantic of its own root")
				}
			}
			addPath(s)
		}
		if len(loose) > 0 {
			s := &model.Source{Kind: model.KindFiles, Name: filepath.Base(h.Path) + "-loose-files", Path: h.Path, Files: loose, Group: filepath.Base(h.Path)}
			addPath(s)
		}
	}
	mounts, err := readMounts()
	if err != nil {
		inv.Notes = append(inv.Notes, "NESTED_MOUNTS_UNKNOWN: "+err.Error())
	}
	// A source does not cover what lies on a filesystem mounted below it, so such a path (a
	// container's bind mount, typically) gets a source of its own.
	crossesMount := func(root, p string) bool {
		for _, mp := range skippedMounts(root, mounts) {
			if within(mp, p) {
				return true
			}
		}
		return false
	}
	coveringPath := func(p string) *model.Source {
		var best *model.Source
		bl := -1
		for _, ps := range pathSources {
			if ps.src.Kind == model.KindFiles || ps.src.State == model.StateExcluded {
				continue
			}
			if within(ps.path, p) && len(ps.path) > bl && !crossesMount(ps.path, p) {
				best, bl = ps.src, len(ps.path)
			}
		}
		return best
	}

	// ---- volumes ----
	attached := map[string][]*dockerx.Container{}
	for i := range containers {
		for _, m := range containers[i].Mounts {
			if m.Type == "volume" {
				attached[m.Name] = append(attached[m.Name], &containers[i])
			}
		}
	}
	var volumeSources []*model.Source
	for _, v := range volumes {
		cs := attached[v.Name]
		group := v.Labels["com.docker.compose.project"]
		if group == "" && len(cs) > 0 {
			group = groupOf(cs[0])
		}
		if group == "" {
			group = v.Name
		}
		dir, badState, badReason := volumeFiles(v, len(cs) > 0)
		s := &model.Source{Kind: model.KindVolume, Name: v.Name, Volume: v.Name, Path: dir, Group: group, Project: v.Labels["com.docker.compose.project"],
			Meta: map[string]string{"driver": v.Driver, "class": volumeClass(v.Name), "anonymous": fmt.Sprint(v.Anonymous)}}
		var users []string
		allExcluded := len(cs) > 0
		for _, c := range cs {
			users = append(users, c.Name)
			if !excludedContainer[c.Name] {
				allExcluded = false
			}
		}
		sort.Strings(users)
		s.Meta["containers"] = strings.Join(users, ",")
		forced := matchAny(cfg.Volumes.Include, v.Name) && len(cfg.Volumes.Include) > 0
		switch {
		case (len(cfg.Volumes.Include) > 0 && !forced) || matchAny(cfg.Volumes.Exclude, v.Name):
			s.State, s.Reason = model.StateExcluded, "excluded by configuration"
		case allExcluded:
			s.State, s.Reason = model.StateExcluded, "only used by excluded container(s)"
		case badState != "":
			s.State, s.Reason = badState, badReason
		}
		if s.State == "" && dir != v.Mountpoint && hiddenFiles(v.Mountpoint, dir) {
			inv.Notes = append(inv.Notes, fmt.Sprintf("BIND_VOLUME_HIDDEN_FILES: %s has files in %s that no container sees, because %s is mounted over them; they are not archived", v.Name, v.Mountpoint, dir))
		}
		if s.State == "" {
			if r, ok := volCoveredBy[v.Name]; ok {
				s.State, s.Reason = model.StateProtected, "covered by native dump: "+r
				s.Meta["covered"] = "dump"
				s.Meta["covered_by"] = r
			} else if r, ok := volBlocked[v.Name]; ok && !forced {
				st, reason, _ := strings.Cut(r, "|")
				s.State, s.Reason = dbBlockedState(st), blockedDBReason(reason)
			}
			// The directory of a bind volume can be part of a project. Its archive must not get
			// a torn copy of a running database.
			if s.State != "" && dir != v.Mountpoint {
				if cov := coveringPath(dir); cov != nil {
					cov.Excludes = append(cov.Excludes, dir)
					cov.Note("raw database data dir " + dir + " excluded (volume " + v.Name + ": " + s.Reason + ")")
				}
			}
		}
		if s.State == "" {
			for _, c := range cs {
				if c.Running {
					for _, m := range c.Mounts {
						if m.Name == v.Name && m.RW {
							s.Note("attached read-write to running container " + c.Name + ": archive is crash-consistent only")
						}
					}
				}
				if st := cfg.StopStrategy(c.Name); st != nil && st.AllowStop && c.Running {
					s.Meta["stop"] = appendCSV(s.Meta["stop"], c.Name)
				}
			}
			if len(cs) == 0 {
				s.Note("volume is not attached to any container")
			}
		}
		for _, c := range cs {
			if !c.Running && s.State == "" {
				for _, in := range inv.Instances {
					if in.C == c {
						s.NoteColdDatabase(c.Name)
					}
				}
			}
		}
		add(s)
		volumeSources = append(volumeSources, s)
	}

	// ---- bind mounts ----
	seenBind := map[[2]uint64]string{}
	sysPrefix := []string{"/var/run", "/run", "/proc", "/sys", "/dev", "/etc/localtime", "/etc/timezone", "/etc/resolv.conf", "/etc/hosts", "/etc/hostname", "/var/lib/docker", "/tmp"}
	for i := range containers {
		c := &containers[i]
		if excludedContainer[c.Name] {
			continue
		}
		for _, m := range c.Mounts {
			if m.Type != "bind" {
				continue
			}
			p := canon(m.Source)
			skip := p == "/" || strings.HasSuffix(p, ".sock")
			for _, sp := range sysPrefix {
				if within(sp, p) {
					skip = true
				}
			}
			if skip {
				continue
			}
			st, err := os.Stat(p)
			if err != nil {
				inv.Notes = append(inv.Notes, fmt.Sprintf("BIND_SOURCE_MISSING: %s (container %s)", m.Source, c.Name))
				continue
			}
			isDBData := false
			if in := instanceOf(inv.Instances, c); in != nil && !in.Cold && in.State == "ok" {
				for _, dd := range in.DataDirs {
					if m.Destination == dd {
						isDBData = true
					}
				}
			}
			// markData stores either the container name (a native dump covers the dir) or
			// "state|reason" when a running database could not be dumped at all.
			bstate, breason, blocked := strings.Cut(bindBlocked[p], "|")
			if isDBData {
				blocked = false
			}
			if dv, di, ok := devIno(p); ok {
				if prev, dup := seenBind[[2]uint64{dv, di}]; dup {
					inv.Notes = append(inv.Notes, fmt.Sprintf("BIND_DEDUP: %s used by %s already covered by %s", p, c.Name, prev))
					continue
				}
				seenBind[[2]uint64{dv, di}] = p
			}
			if cov := coveringPath(p); cov != nil {
				switch {
				case isDBData:
					cov.Excludes = append(cov.Excludes, p)
					cov.Note("raw database data dir " + p + " excluded (covered by native dump of " + c.Name + ")")
				case blocked:
					// A running database that cannot be dumped must not be archived raw by
					// the parent either: that copy is torn and would look restorable. Drop
					// it from the parent and report the gap as its own source instead.
					cov.Excludes = append(cov.Excludes, p)
					cov.Note("raw database data dir " + p + " excluded from parent archive (running database " + c.Name + " cannot be copied raw consistently)")
					add(&model.Source{Kind: model.KindBind, Name: filepath.Base(p), Path: p, Group: groupOf(c), Container: c.Name,
						State: dbBlockedState(bstate), Reason: blockedDBReason(breason)})
				}
				continue
			}
			var s *model.Source
			if st.IsDir() {
				s = &model.Source{Kind: model.KindBind, Name: filepath.Base(p), Path: p, Group: groupOf(c), Container: c.Name}
				s.Excludes = excludesFor(p, filepath.Base(p))
			} else {
				s = &model.Source{Kind: model.KindFiles, Name: filepath.Base(p), Path: p, Files: []string{p}, Group: groupOf(c), Container: c.Name}
			}
			if isDBData {
				s.State, s.Reason = model.StateProtected, "covered by native dump of "+c.Name
				s.Meta = map[string]string{"covered": "dump", "covered_by": c.Name}
			} else if isExcludedPath(p) {
				s.State, s.Reason = model.StateExcluded, "excluded by configuration"
			} else if blocked && !forcedBind(cfg, c.Name, p) {
				s.State, s.Reason = dbBlockedState(bstate), blockedDBReason(breason)
			} else if !c.Running {
				// nothing
			} else if m.RW && st.IsDir() {
				if blocked {
					s.Note("forced by configuration: raw copy of the running database data dir " + p + " may be inconsistent")
				}
				s.Note("bind mount used read-write by running container " + c.Name + ": crash-consistent only")
			}
			addPath(s)
		}
	}

	// ---- compose files not covered by any path source ----
	seenCompose := map[string]bool{}
	for i := range containers {
		c := &containers[i]
		if c.ComposeProject == "" || seenCompose[c.ComposeProject] || excludedContainer[c.Name] {
			continue
		}
		seenCompose[c.ComposeProject] = true
		var need []string
		cands := append([]string{}, c.ComposeFiles...)
		if c.ComposeDir != "" {
			cands = append(cands, filepath.Join(c.ComposeDir, ".env"))
		}
		for _, f := range cands {
			if _, err := os.Lstat(f); err != nil {
				continue
			}
			if coveringPath(canon(f)) == nil && coveringPath(f) == nil {
				need = append(need, f)
			}
		}
		if len(need) > 0 {
			add(&model.Source{Kind: model.KindFiles, Name: "compose-" + c.ComposeProject, Path: c.ComposeDir, Files: need, Project: c.ComposeProject, Group: c.ComposeProject})
		}
	}

	// ---- filesystems mounted below a source ----
	for _, s := range checkNestedMounts(inv, cfg, mounts) {
		add(s)
	}

	// ---- SQLite ----
	if cfg.Discovery.SQLite {
		var roots []string
		roots = append(roots, cfg.SQLite.Roots...)
		for _, ps := range pathSources {
			if ps.src.State != model.StateExcluded && ps.src.Kind != model.KindFiles {
				roots = append(roots, ps.path)
			}
		}
		for _, vs := range volumeSources {
			if vs.State == "" || vs.State == model.StateDetected {
				roots = append(roots, vs.Path)
			}
		}
		exc := append([]string{}, cfg.Exclude.Paths...)
		for _, ps := range pathSources {
			exc = append(exc, ps.src.Excludes...)
		}
		found, notes := ScanSQLite(ctx, ScanOpts{Roots: roots, SkipDirs: append(append([]string{}, cfg.SQLite.SkipDirs...), "lost+found"), ExcludePaths: exc})
		inv.SQLite = found
		inv.Notes = append(inv.Notes, notes...)
		sort.Slice(found, func(i, j int) bool { return found[i].Path < found[j].Path })
		var parents []*model.Source
		for _, ps := range pathSources {
			parents = append(parents, ps.src)
		}
		parents = append(parents, volumeSources...)
		for _, f := range found {
			if f.Class == ClassLookalike {
				add(&model.Source{Kind: model.KindSQLite, Name: filepath.Base(f.Path), Path: f.Path, State: model.StateUnsupported,
					Reason: "database-like file without SQLite signature (encrypted/other format)"})
				continue
			}
			if f.Class == ClassOldBackup {
				inv.Notes = append(inv.Notes, "SQLITE_OLD_BACKUP: "+f.Path+" is an old SQLite backup copy; archived as a plain file with its project")
				continue
			}
			if f.Class != ClassMain {
				continue
			}
			s := &model.Source{Kind: model.KindSQLite, Name: filepath.Base(f.Path), Path: f.Path, Meta: map[string]string{"size": fmt.Sprint(f.Size)}}
			if parent := parentOf(f.Path, parents); parent != nil {
				s.Meta["parent"] = parent.ID
				s.Group = parent.Group
				s.Volume = parent.Volume
				if parent.Kind == model.KindVolume {
					s.Meta["volume_relpath"] = strings.TrimPrefix(f.Path, parent.Path)
				}
			}
			add(s)
		}
	}

	// ---- custom images ----
	imgSeen := map[string]bool{}
	var imgIDs []string
	for _, c := range containers {
		if excludedContainer[c.Name] {
			continue
		}
		if c.ImageID != "" && !imgSeen[c.ImageID] {
			imgSeen[c.ImageID] = true
			imgIDs = append(imgIDs, c.ImageID)
		}
	}
	if infos, missing, err := b.D.Images(ctx, imgIDs); err != nil {
		noteDockerError("DOCKER_IMAGE_INVENTORY_FAILED", err)
	} else {
		for _, id := range missing {
			var users, refs []string
			group := "images"
			for _, c := range containers {
				if c.ImageID == id && !excludedContainer[c.Name] {
					if len(users) == 0 {
						group = groupOf(&c)
					}
					users = append(users, c.Name)
					refs = append(refs, c.Image)
				}
			}
			reason := fmt.Sprintf("image no longer exists locally (removed while in use by %s); it cannot be saved, restore must pull or rebuild %s",
				strings.Join(users, ","), strings.Join(refs, ","))
			add(&model.Source{Kind: model.KindImage, Name: cmp.Or(strings.Join(refs, ","), id), Image: id, Group: group,
				State: model.StateUnsupported, Reason: reason, Meta: map[string]string{"containers": strings.Join(users, ",")}})
			inv.Notes = append(inv.Notes, "IMAGE_MISSING: "+id+" used by "+strings.Join(users, ",")+": "+reason)
		}
		inv.Images = infos
		for _, im := range infos {
			var refs []string
			for _, c := range containers {
				if c.ImageID == im.ID && !excludedContainer[c.Name] && !slices.Contains(refs, c.Image) {
					refs = append(refs, c.Image)
				}
			}
			reason := builtHere
			if cfg.Discovery.SaveCustomImages {
				var moved []string
				reason, moved = b.mustSave(ctx, im, refs)
				inv.Notes = append(inv.Notes, moved...)
			} else if len(pulledRepos(im)) > 0 {
				reason = "" // nothing would be saved, so no registry is asked
			}
			if reason == "" {
				continue
			}
			name := cmp.Or(strings.Join(im.Tags, ","), im.ID)
			s := &model.Source{Kind: model.KindImage, Name: name, Image: im.ID, Group: "images", Meta: map[string]string{"tags": strings.Join(im.Tags, ",")}}
			if !cfg.Discovery.SaveCustomImages {
				s.State, s.Reason = model.StateExcluded, "custom image saving disabled"
			} else {
				s.Note(imageNote(im, reason))
			}
			for _, c := range containers {
				if c.ImageID == im.ID && !excludedContainer[c.Name] {
					s.Group = groupOf(&c)
					break
				}
			}
			add(s)
		}
	}

	// ---- app -> db dependencies ----
	byName := map[string]*dockerx.Container{}
	for i := range containers {
		c := &containers[i]
		byName[c.Name] = c
		if c.ComposeService != "" {
			byName[c.ComposeProject+"/"+c.ComposeService] = c
		}
	}
	for i := range containers {
		c := &containers[i]
		if excludedContainer[c.Name] {
			continue
		}
		for _, d := range dbs.AppDependencies(c.Env) {
			target := byName[d.Host]
			if target == nil {
				target = byName[c.ComposeProject+"/"+d.Host]
			}
			if target != nil && target.Name != c.Name {
				inv.Deps = append(inv.Deps, Dep{From: c.Name, To: target.Name, Kind: d.Kind, Why: "env-reference"})
			} else if target == nil && d.Host != "" {
				inv.Notes = append(inv.Notes, fmt.Sprintf("EXTERNAL_DB: container %s references external %s host %s (not auto-protected; Cloudflare D1 and other external DBs need an export adapter)", c.Name, d.Kind, d.Host))
			}
		}
		for _, svc := range c.DependsOn {
			if t := byName[c.ComposeProject+"/"+svc]; t != nil {
				inv.Deps = append(inv.Deps, Dep{From: c.Name, To: t.Name, Kind: "compose", Why: "depends_on"})
			}
		}
		if c.DiffCount > 0 {
			inv.Notes = append(inv.Notes, fmt.Sprintf("WRITABLE_LAYER: container %s has %d filesystem changes in its writable layer that are NOT backed up", c.Name, c.DiffCount))
		}
	}

	sort.SliceStable(inv.Sources, func(i, j int) bool {
		a, b := inv.Sources[i], inv.Sources[j]
		if a.RestoreRank != b.RestoreRank {
			return a.RestoreRank < b.RestoreRank
		}
		return a.Name < b.Name
	})
	return inv, nil
}

func parentOf(p string, cands []*model.Source) *model.Source {
	var best *model.Source
	bl := -1
	for _, s := range cands {
		if s.State == model.StateExcluded || s.Kind == model.KindFiles {
			continue
		}
		if within(s.Path, p) && len(s.Path) > bl {
			best, bl = s, len(s.Path)
		}
	}
	return best
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func instanceOf(ins []*dbs.Instance, c *dockerx.Container) *dbs.Instance {
	for _, i := range ins {
		if i.C == c {
			return i
		}
	}
	return nil
}

func dbSourceKind(kind string) string {
	switch kind {
	case dbs.Postgres:
		return model.KindPostgres
	case dbs.Mongo:
		return model.KindMongo
	case dbs.MySQL, dbs.MariaDB:
		return model.KindMySQL
	}
	return model.KindRedis
}

// markData records, for every mount of a database instance that exposes a raw data dir,
// what the dump path achieved: a name for "covered by a native dump", or "state|reason"
// for a running database that could not be dumped. Named volumes and bind mounts are
// recorded separately because volumes are archived as volume sources and bind mounts can
// end up inside a host dir archive.
func markData(c *dockerx.Container, in *dbs.Instance, state, reason string, vols, binds map[string]string) {
	val := c.Name
	if state != "ok" {
		val = state + "|" + reason
	}
	for _, m := range c.Mounts {
		for _, dd := range in.DataDirs {
			if m.Destination == dd || strings.HasPrefix(m.Destination, dd+"/") {
				switch m.Type {
				case "volume":
					vols[m.Name] = val
				case "bind":
					binds[canon(m.Source)] = val
				}
			}
		}
	}
}

// dbBlockedState maps a failed database probe state to the manifest state of the raw data
// dir it owns.
func dbBlockedState(state string) string {
	switch state {
	case "auth_failed", "unreachable":
		return model.StateRequiresConfig
	case "unsupported":
		return model.StateUnsupported
	case "cache_only", "skipped":
		return model.StateExcluded
	}
	return model.StateFailed
}

func blockedDBReason(reason string) string {
	return "running database data dir cannot be copied raw consistently: " + reason
}

// forcedBind reports whether the operator explicitly asked for the raw copy of a bind
// mounted data dir anyway (databases[].force or an explicit volumes.include entry).
func forcedBind(cfg *config.Config, container, path string) bool {
	if ov := cfg.Override(container); ov != nil && ov.Force {
		return true
	}
	return len(cfg.Volumes.Include) > 0 && matchAny(cfg.Volumes.Include, path)
}

func volumeClass(name string) string {
	l := strings.ToLower(name)
	switch {
	case strings.Contains(l, "cache"):
		return "possible-cache"
	case strings.Contains(l, "tmp") || strings.Contains(l, "temp"):
		return "possible-temp"
	}
	return "persistent"
}

func appendCSV(s, v string) string {
	if s == "" {
		return v
	}
	return s + "," + v
}
