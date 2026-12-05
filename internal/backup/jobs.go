package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"gokupper/internal/dbs"
	"gokupper/internal/dockerx"
	"gokupper/internal/model"
	"gokupper/internal/stream"
	"gokupper/internal/sysutil"
)

// ErrLocalDisk marks insufficient local disk space.
var ErrLocalDisk = errors.New("INSUFFICIENT_DISK_SPACE: local free space below configured minimum")

// ErrDatabaseLocked marks a SQLite database that could not be copied consistently because another
// process holds a lock that never yields (for example PRAGMA locking_mode=EXCLUSIVE).
var ErrDatabaseLocked = errors.New("sqlite database is locked")

// MetaDoc is meta.json stored inside DB and SQLite archives.
type MetaDoc struct {
	SourceID  string    `json:"source_id"`
	Kind      string    `json:"kind"`
	DBType    string    `json:"db_type,omitempty"`
	DBName    string    `json:"db_name,omitempty"`
	Owner     string    `json:"owner,omitempty"`
	Version   string    `json:"version,omitempty"`
	Major     string    `json:"major,omitempty"`
	Container string    `json:"container,omitempty"`
	OrigPath  string    `json:"original_path,omitempty"`
	Entry     string    `json:"entry"`
	Integrity string    `json:"integrity,omitempty"`
	Sidecars  []string  `json:"sidecars_seen,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Mode      uint32    `json:"mode,omitempty"`
	Uid       int       `json:"uid,omitempty"`
	Gid       int       `json:"gid,omitempty"`
	HasOwner  bool      `json:"has_owner,omitempty"`
}

// Archive directory per kind inside a set.
func archiveDir(kind string) string {
	switch kind {
	case model.KindConfig, model.KindDockerInventory, model.KindSystemConfig:
		return "recovery"
	case model.KindPostgres, model.KindPostgresGlobals:
		return "postgresql"
	case model.KindMongo:
		return "mongodb"
	case model.KindMySQL, model.KindMySQLUsers:
		return "mysql"
	case model.KindRedis:
		return "redis"
	case model.KindSQLite:
		return "sqlite"
	case model.KindVolume:
		return "volumes"
	case model.KindImage:
		return "images"
	}
	return "projects"
}

type guardWriter struct {
	f       *sysutil.File
	dir     string
	minFree uint64
	n, last int64
}

func (g *guardWriter) Write(p []byte) (int, error) {
	n, err := g.f.Write(p)
	g.n += int64(n)
	if g.n-g.last >= 64<<20 {
		g.last = g.n
		g.f.Track()
		if free, e := sysutil.FreeBytes(g.dir); e == nil && free < g.minFree {
			return n, ErrLocalDisk
		}
	}
	return n, err
}

// prepared is a ready-to-stream source plus its cleanup.
type prepared struct {
	prod    stream.Producer
	cleanup func()
}

func (r *Runner) minFree() uint64 { return uint64(r.Cfg.MinFreeDiskMB) << 20 / 4 }

func (r *Runner) relOf(abs string) string { return stream.CleanRel(abs) }

// prepare builds the producer for a source. Temp files exist only for DB dumps and SQLite copies,
// one source at a time.
func (r *Runner) prepare(ctx context.Context, s *model.Source) (*prepared, error) {
	noop := func() {}
	switch s.Kind {
	case model.KindConfig:
		return r.prepConfig()
	case model.KindDockerInventory:
		return r.prepInventory()
	case model.KindSystemConfig:
		var names []string
		for _, f := range s.Files {
			names = append(names, r.relOf(f))
		}
		return &prepared{stream.TarProducer(stream.TarOpts{Root: "/", Names: names}), noop}, nil
	case model.KindProject, model.KindBind:
		if _, err := os.Lstat(s.Path); err != nil {
			return nil, fmt.Errorf("source path vanished: %w", err)
		}
		o := stream.TarOpts{Root: "/", Names: []string{r.relOf(s.Path)}, Floating: r.Cfg.Exclude.Dirnames}
		for _, e := range s.Excludes {
			o.Anchored = append(o.Anchored, r.relOf(e))
		}
		r.noteNestedMounts(s)
		return &prepared{stream.TarProducer(o), noop}, nil
	case model.KindFiles:
		var rel []string
		for _, f := range s.Files {
			rel = append(rel, r.relOf(f))
		}
		return &prepared{stream.TarProducer(stream.TarOpts{Root: "/", Files: rel}), noop}, nil
	case model.KindVolume:
		if _, err := os.Stat(s.Path); err != nil {
			return nil, err
		}
		o := stream.TarOpts{Root: s.Path, Names: []string{"."}}
		for _, e := range s.Excludes {
			o.Anchored = append(o.Anchored, "./"+strings.TrimPrefix(strings.TrimPrefix(e, s.Path), "/"))
		}
		r.noteNestedMounts(s)
		return &prepared{stream.TarProducer(o), noop}, nil
	case model.KindImage:
		refs := []string{s.Image}
		if t := s.Meta["tags"]; t != "" {
			refs = strings.Split(t, ",")
		}
		return &prepared{stream.CmdProducer("docker", append([]string{"save"}, refs...)...), noop}, nil
	case model.KindSQLite:
		return r.prepSQLite(ctx, s)
	case model.KindPostgres, model.KindPostgresGlobals, model.KindMongo, model.KindMySQL, model.KindMySQLUsers, model.KindRedis:
		return r.prepDB(ctx, s)
	}
	return nil, fmt.Errorf("unknown source kind %s", s.Kind)
}

func (r *Runner) prepConfig() (*prepared, error) {
	var entries []stream.Entry
	b, err := os.ReadFile(filepath.Join(r.Home, "config.json"))
	if err != nil {
		b, _ = json.MarshalIndent(r.Cfg, "", "  ")
	}
	entries = append(entries, stream.Entry{Name: "config.json", Data: b})
	sd := os.Getenv("GOKUPPER_SYSTEMD_DIR")
	if sd == "" {
		sd = "/etc/systemd/system"
	}
	for _, n := range []string{"gokupper.service", "gokupper.timer", "gokupper.timer.d/schedule.conf"} {
		if d, err := os.ReadFile(filepath.Join(sd, n)); err == nil {
			entries = append(entries, stream.Entry{Name: "systemd/" + n, Data: d})
		}
	}
	return &prepared{stream.FilesProducer(entries), func() {}}, nil
}

// inventorySources returns a copy of the discovered sources taken under r.mu. Stage workers
// mutate s.State, s.Reason and s.Notes while holding r.mu, so inventory.json must never marshal
// the live pointers (P2-4: data race under max_concurrent > 1).
func (r *Runner) inventorySources() []model.Source {
	if r.Inv == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]model.Source, 0, len(r.Inv.Sources))
	for _, s := range r.Inv.Sources {
		c := *s
		c.Notes = append([]string(nil), s.Notes...)
		out = append(out, c)
	}
	return out
}

func (r *Runner) prepInventory() (*prepared, error) {
	if r.Inv == nil {
		return nil, errors.New("no discovery inventory for the docker inventory source")
	}
	inv := *r.Inv
	var keepC []dockerx.Container
	for _, c := range inv.Containers {
		if !inv.ExcludedContainers[c.Name] {
			keepC = append(keepC, c)
		}
	}
	inv.Containers = keepC
	j := func(v any) []byte { b, _ := json.MarshalIndent(v, "", "  "); return b }
	raws := func(n int, get func(i int) json.RawMessage) []byte {
		arr := make([]json.RawMessage, 0, n)
		for i := 0; i < n; i++ {
			arr = append(arr, get(i))
		}
		return j(arr)
	}
	type inst struct {
		Container, Kind, Version, Major, State, Reason string
		Cold                                           bool
		Databases                                      []string
	}
	var insts []inst
	for _, in := range inv.Instances {
		x := inst{Container: in.C.Name, Kind: in.Kind, Version: in.Version, Major: in.Major, State: in.State, Reason: in.Reason, Cold: in.Cold}
		for _, d := range in.DBs {
			x.Databases = append(x.Databases, d.Name)
		}
		insts = append(insts, x)
	}
	doc := map[string]any{"time": inv.Time, "docker_version": inv.DockerVersion, "sources": r.inventorySources(), "dependencies": inv.Deps, "notes": inv.Notes, "database_instances": insts}
	entries := []stream.Entry{
		{Name: "inventory.json", Data: j(doc)},
		{Name: "containers.json", Data: raws(len(inv.Containers), func(i int) json.RawMessage { return inv.Containers[i].Raw })},
		{Name: "volumes.json", Data: raws(len(inv.Volumes), func(i int) json.RawMessage { return inv.Volumes[i].Raw })},
		{Name: "networks.json", Data: raws(len(inv.Networks), func(i int) json.RawMessage { return inv.Networks[i].Raw })},
		{Name: "images.json", Data: raws(len(inv.Images), func(i int) json.RawMessage { return inv.Images[i].Raw })},
	}
	return &prepared{stream.FilesProducer(entries), func() {}}, nil
}

func (r *Runner) newTmpFile(prefix string) (*sysutil.File, error) {
	if free, err := sysutil.FreeBytes(r.Tmp.Dir); err == nil && free < r.minFree()*4 {
		return nil, ErrLocalDisk
	}
	return r.Tmp.Create(prefix)
}

func (r *Runner) prepDB(ctx context.Context, s *model.Source) (*prepared, error) {
	var in *dbs.Instance
	for _, i := range r.Inv.Instances {
		if i.C.Name == s.Container && i.State == "ok" {
			in = i
		}
	}
	if in == nil {
		return nil, fmt.Errorf("no probed database instance for container %s", s.Container)
	}
	a := dbs.AdapterFor(in.Kind)
	env := &dbs.Env{D: r.D, Cfg: r.Cfg, Log: r.Log}
	f, err := r.newTmpFile("dump")
	if err != nil {
		return nil, err
	}
	gw := &guardWriter{f: f, dir: r.Tmp.Dir, minFree: r.minFree()}
	entry := a.DumpEntry()
	switch s.Kind {
	case model.KindPostgresGlobals, model.KindMySQLUsers:
		entry = a.GlobalsEntry()
		_, err = a.DumpGlobals(ctx, env, in, gw)
	default:
		err = a.DumpDB(ctx, env, in, s.DBName, gw)
	}
	if err == nil {
		err = f.Sync()
	}
	f.Track()
	if err != nil {
		f.Remove()
		return nil, err
	}
	meta := MetaDoc{SourceID: s.ID, Kind: s.Kind, DBType: in.Kind, DBName: s.DBName, Owner: s.Meta["owner"], Version: in.Version, Major: in.Major,
		Container: s.Container, Entry: entry, CreatedAt: time.Now().UTC()}
	mb, _ := json.MarshalIndent(meta, "", "  ")
	return &prepared{stream.FilesProducer([]stream.Entry{{Name: "meta.json", Data: mb}, {Name: entry, Path: f.Name()}}), f.Remove}, nil
}

func (r *Runner) prepSQLite(ctx context.Context, s *model.Source) (*prepared, error) {
	st, err := os.Stat(s.Path)
	if err != nil {
		return nil, err
	}
	// A WAL database can be larger than its main file: the -wal/-shm sidecars are needed too.
	need := uint64(st.Size())
	for _, sc := range sidecarsOf(s.Path) {
		if ss, err := os.Stat(sc); err == nil {
			need += uint64(ss.Size())
		}
	}
	need += need / 10
	if free, e := sysutil.FreeBytes(r.Tmp.Dir); e == nil && free < need+r.minFree() {
		return nil, ErrLocalDisk
	}
	f, err := r.newTmpFile("sqlite")
	if err != nil {
		return nil, err
	}
	tmp := f.Name()
	_ = f.File.Close()
	rm := func() {
		f.Remove()
		for _, sfx := range []string{"-wal", "-shm", "-journal"} { // sqlite3 creates these for a WAL-mode copy
			os.Remove(tmp + sfx)
		}
	}
	fail := func(e error) (*prepared, error) { rm(); return nil, e }
	// The temporary directory is the working directory, so the dot command only ever receives a
	// quote-free file name from os.CreateTemp (GK-15: never interpolate quotes into .backup).
	base := filepath.Base(tmp)
	timeoutMS := r.sqliteBusyMS()
	if !sqliteReadersOK(ctx, s.Path) && isSQLiteWAL(s.Path) {
		// Only on a WAL database is a blocked reader proof of a permanent exclusive lock
		// (Anki-style locking_mode=EXCLUSIVE): no normal write transaction ever blocks a
		// -readonly reader there. Such a lock never yields to the busy timeout, so do not stall
		// for minutes and do not spend outer retries on it.
		// A rollback-journal database is different: BEGIN EXCLUSIVE legitimately blocks readers
		// for the duration of the transaction, so the full configured busy timeout must stand or
		// transient locks would be misclassified as permanent (P2-1).
		timeoutMS = min(timeoutMS, 10000)
	}
	cmd := exec.CommandContext(ctx, "sqlite3", "-bail", s.Path, fmt.Sprintf(".timeout %d", timeoutMS), ".backup main "+base)
	cmd.Dir = r.Tmp.Dir
	eb := sysutil.NewLimitedBuffer(2048)
	cmd.Stderr, cmd.Stdout = eb, eb
	if err := cmd.Run(); err != nil {
		if !isLockedMessage(eb.String()) {
			return fail(fmt.Errorf("sqlite3 .backup failed: %v: %s", err, eb.String()))
		}
		if cerr := r.sqliteLockedFallback(s, tmp); cerr != nil {
			return fail(fmt.Errorf("%w: %s", cerr, firstLine(eb.String())))
		}
	}
	check := "integrity_check"
	if st.Size() > 2<<30 {
		check = "quick_check"
	}
	out, err := exec.CommandContext(ctx, "sqlite3", "-readonly", tmp, "PRAGMA "+check+";").CombinedOutput()
	outStr := strings.TrimSpace(string(out))
	integrity := check + ":ok"
	switch {
	case err == nil && outStr == "ok":
	case unsupportedCollation(outStr):
		// The page copy is intact; only the CLI lacks the application's loadable collation
		// extension (Anki's "unicase"). Failing here would lose a perfectly good snapshot.
		integrity = check + ":skipped-unsupported-collation"
		s.Note("sqlite " + check + " skipped: database uses custom collation (" + firstLine(outStr) + ")")
	default:
		return fail(fmt.Errorf("sqlite %s failed on the backup copy: %s", check, outStr))
	}
	tf, _ := os.OpenFile(tmp, os.O_RDONLY, 0)
	f.File = tf
	f.Track()
	meta := MetaDoc{SourceID: s.ID, Kind: s.Kind, OrigPath: s.Path, Entry: "database.sqlite", Integrity: integrity, CreatedAt: time.Now().UTC()}
	meta.Mode = uint32(st.Mode().Perm())
	if sys, ok := st.Sys().(*syscall.Stat_t); ok {
		meta.Uid, meta.Gid, meta.HasOwner = int(sys.Uid), int(sys.Gid), true
	}
	for _, sc := range sidecarsOf(s.Path) {
		meta.Sidecars = append(meta.Sidecars, filepath.Base(sc))
	}
	mb, _ := json.MarshalIndent(meta, "", "  ")
	return &prepared{stream.FilesProducer([]stream.Entry{{Name: "meta.json", Data: mb}, {Name: "database.sqlite", Path: tmp}}), rm}, nil
}

// sqliteBusyMS is how long sqlite3 waits for a lock, from timeouts.sqlite_busy_seconds.
func (r *Runner) sqliteBusyMS() int {
	if r.Cfg == nil || r.Cfg.Timeouts.SQLiteBusySeconds <= 0 {
		return 300000
	}
	return r.Cfg.Timeouts.SQLiteBusySeconds * 1000
}

// sqliteReadersOK probes the database with a short read-only connection. A normal write
// transaction on a WAL database never blocks a reader, so a locked probe there means the lock is
// exclusive and permanent (Anki-style locking_mode=EXCLUSIVE) instead of transient. The caller
// must only draw that conclusion when isSQLiteWAL reports true (P2-1).
func sqliteReadersOK(ctx context.Context, path string) bool {
	out, err := exec.CommandContext(ctx, "sqlite3", "-readonly", path, ".timeout 5000", "PRAGMA schema_version;").CombinedOutput()
	if err == nil {
		return true
	}
	return !isLockedMessage(string(out))
}

// sqliteLockedFallback copies the database file byte-for-byte when sqlite.locked_fallback is
// "copy" and the WAL is empty (fully checkpointed), so the copy is consistent.
func (r *Runner) sqliteLockedFallback(s *model.Source, tmp string) error {
	if r.Cfg == nil || r.Cfg.SQLite.LockedFallback != "copy" {
		return fmt.Errorf("%w (sqlite.locked_fallback is not \"copy\")", ErrDatabaseLocked)
	}
	if wal, err := os.Stat(s.Path + "-wal"); err == nil && wal.Size() > 0 {
		return fmt.Errorf("%w (-wal holds %d bytes; a plain copy would be inconsistent)", ErrDatabaseLocked, wal.Size())
	}
	if j, err := os.Stat(s.Path + "-journal"); err == nil && j.Size() > 0 {
		return fmt.Errorf("%w (-journal holds %d bytes; a plain copy would be inconsistent)", ErrDatabaseLocked, j.Size())
	}
	src, err := os.Open(s.Path)
	if err != nil {
		return err
	}
	defer src.Close()
	_ = os.Remove(tmp) // discard whatever the failed .backup left behind
	dst, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	if err := checkSQLiteHeader(tmp); err != nil {
		return err
	}
	s.Note("sqlite locked fallback copy used (exclusive lock held, -wal empty)")
	return nil
}

// isSQLiteWAL reports whether the database file uses the WAL journal mode, read from the 100-byte
// SQLite header: write version and read version are both 2 in WAL mode, 1 in rollback-journal
// mode. An unreadable or non-SQLite file is reported as "not WAL", which only keeps the
// conservative full busy timeout.
func isSQLiteWAL(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	h := make([]byte, 100)
	if _, err := io.ReadFull(f, h); err != nil {
		return false
	}
	if string(h[:16]) != "SQLite format 3\x00" {
		return false
	}
	return h[18] == 2 && h[19] == 2
}

// checkSQLiteHeader rejects anything that is not a SQLite database file.
func checkSQLiteHeader(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := make([]byte, 16)
	if _, err := io.ReadFull(f, h); err != nil {
		return fmt.Errorf("copied database is unreadable: %w", err)
	}
	if string(h) != "SQLite format 3\x00" {
		return errors.New("copied file is not a SQLite database")
	}
	return nil
}

func isLockedMessage(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "database is locked") || strings.Contains(m, "database table is locked")
}

// noteNestedMounts records mount points beneath the source that --one-file-system will skip, so a
// truncated archive is never silent (GK-16).
func (r *Runner) noteNestedMounts(s *model.Source) {
	var skip []string
	skip = append(skip, s.Excludes...)
	skip = append(skip, r.Cfg.Exclude.Paths...)
	if mounts := nestedMounts(s.Path, skip); len(mounts) > 0 {
		s.Note("nested mount point(s) not archived due to --one-file-system: " + strings.Join(mounts, ", "))
	}
}

// mountInfoPath is the proc file listing mounts; a variable so tests can substitute it.
var mountInfoPath = "/proc/self/mountinfo"

// nestedMounts returns mount points strictly beneath root, excluding pseudo filesystems and
// already-excluded paths. It is best effort: without /proc/self/mountinfo nothing is reported.
func nestedMounts(root string, excluded []string) []string {
	b, err := os.ReadFile(mountInfoPath)
	if err != nil {
		return nil
	}
	root = filepath.Clean(root)
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		mp := unescapeMountPoint(fields[4])
		if mp == root || !strings.HasPrefix(mp, root+"/") {
			continue
		}
		if pseudoMount(mp) || excludedPath(mp, excluded) {
			continue
		}
		out = append(out, mp)
	}
	return out
}

func unescapeMountPoint(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(s)
}

// pseudoMount lists kernel filesystems that are never part of a backup.
func pseudoMount(p string) bool {
	for _, prefix := range []string{"/proc", "/sys", "/dev", "/run"} {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return true
		}
	}
	return false
}

func excludedPath(p string, excluded []string) bool {
	for _, e := range excluded {
		if e == "" {
			continue
		}
		e = filepath.Clean(e)
		if p == e || strings.HasPrefix(p, e+"/") {
			return true
		}
	}
	return false
}

func unsupportedCollation(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "no such collation sequence") || strings.Contains(m, "unknown collation")
}

func sidecarsOf(p string) []string {
	var r []string
	for _, s := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(p + s); err == nil {
			r = append(r, p+s)
		}
	}
	return r
}
