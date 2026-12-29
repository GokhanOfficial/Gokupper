package restore

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"gokupper/internal/backup"
	"gokupper/internal/config"
	"gokupper/internal/dockerx"
	"gokupper/internal/model"
	"gokupper/internal/rclone"
	"gokupper/internal/repo"
	"gokupper/internal/sqlite"
	"gokupper/internal/status"
	"gokupper/internal/stream"
	"gokupper/internal/sysutil"
)

type Options struct {
	DryRun      bool
	Resume      bool
	SetID       string
	SourceID    string
	Yes         bool
	InstallDeps bool
	FilesOnly   bool // skip all Docker phases
	Overwrite   bool // replace existing files (default: existing files are kept)
	// AllowIncomplete accepts the set named by SetID although its backup did not complete.
	AllowIncomplete bool
	Root            string // extraction root for file archives (default "/"); anything else requires FilesOnly
}

type Engine struct {
	Cfg     *config.Config
	Home    string
	Version string
	RC      *rclone.Client
	Repo    *repo.Repo
	D       *dockerx.Docker
	Log     *sysutil.Logger
	Tmp     *sysutil.Tmp
	Status  *status.Tracker
	Out     io.Writer

	man        *model.Manifest
	cs         *repo.Checksums
	base       string
	opts       Options
	done       map[string]bool
	extracting map[string]bool
	manual     []string
	warnings   []string
	inv        *invDoc
	conts      []dockerx.Container
	vols       map[string]dockerx.Volume // as recorded by the backup, by name
	failures   map[string]string         // source ID -> error
	kept       map[string]fileList       // source ID -> existing files that differ from the backup
	imageFiles map[string]fileList       // source ID -> files of an image that the backup does not have
	seeded     map[string]string         // anonymous volume made by this restore -> its fingerprint
	unlinked   map[string]fileList       // source ID -> hard links to files that were kept
	unverified map[string]string         // imported database -> why --resume cannot confirm it
	absent     map[string]bool           // containers that Compose did not bring back
	finished   map[string]bool           // sources of files that an earlier run finished, see again
	// inventoryTried avoids repeated downloads when a single source is restored.
	inventoryTried bool
	// initialized lists database containers whose first-start script has finished.
	initialized map[string]bool
}

type invDoc struct {
	Sources []model.Source                         `json:"sources"`
	Deps    []struct{ From, To, Kind, Why string } `json:"dependencies"`
}

type restoreState struct {
	SetID      string   `json:"set_id"`
	Target     string   `json:"target"`
	Done       []string `json:"done"`
	Extracting []string `json:"extracting,omitempty"`
	// Seeded holds the fingerprints of anonymous volumes that nobody but this restore has used.
	Seeded map[string]string `json:"seeded,omitempty"`
}

// pf writes progress to the console and to the log file. Both destinations are
// optional: a read-only dry run runs without a logger and without a tmp dir.
func (e *Engine) pf(f string, a ...any) {
	if e.Out != nil {
		fmt.Fprintf(e.Out, f, a...)
	}
	if e.Log != nil {
		e.Log.Quiet = true // console already shows it; the log file keeps a copy
		e.Log.Printf("%s", strings.TrimRight(fmt.Sprintf(f, a...), "\n"))
	}
}

// manifestBase is the remote directory a set's archives live in: partial sets
// written by `backup --source` are stored under partial/, never under sets/.
func manifestBase(m *model.Manifest) string { return repo.SetPathFor(m.SetID, m.Partial) }

func (e *Engine) statePath() string {
	return filepath.Join(e.Home, "state", "restore-"+e.man.SetID+".json")
}

func (e *Engine) restoreTarget() string {
	return e.targetForOverwrite(e.opts.Overwrite)
}

func (e *Engine) targetForOverwrite(overwrite bool) string {
	target, _ := json.Marshal(struct {
		Repository, ConfigFile, Root, SourceID  string
		FilesOnly, Overwrite, ApplySystemConfig bool
	}{e.RC.Full(""), e.RC.ConfigFile, e.opts.Root, e.opts.SourceID,
		e.opts.FilesOnly, overwrite, e.Cfg.Restore.ApplySystemConfig})
	return repo.Sum(target)
}

func (e *Engine) readProgress() (*restoreState, error) {
	b, err := os.ReadFile(e.statePath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read restore progress: %w", err)
	}
	var st restoreState
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("read restore progress: %w", err)
	}
	return &st, nil
}

func (e *Engine) loadProgress() error {
	st, err := e.readProgress()
	if err != nil || st == nil {
		return err
	}
	if st.SetID != e.man.SetID || !e.journalTargetMatches(st) {
		return errors.New(errProgressTarget)
	}
	maps.Copy(e.seeded, st.Seeded)
	// An interrupted extraction is only recoverable when the operator explicitly
	// allowed replacing existing files; without --overwrite the journal still
	// demands a fresh retry at a clean destination.
	if len(st.Extracting) > 0 && !e.opts.Overwrite {
		return interruptedExtraction(st.Extracting)
	}
	if err := e.adoptInterruptedExtractions(st); err != nil {
		return err
	}
	pending := map[string]bool{}
	for _, id := range st.Extracting {
		pending[id] = true
	}
	for _, id := range st.Done {
		// An interrupted source is re-extracted from scratch, so it is never
		// carried over as already restored.
		if !pending[id] {
			e.done[id] = true
		}
	}
	e.pf("resuming: %d sources already restored\n", len(e.done))
	return nil
}

const errProgressTarget = "restore progress belongs to a different or unknown target; use the original restore options or restart without --resume"

// journalTargetMatches accepts either fingerprint the journal may hold: an
// interrupted extraction can have been started without --overwrite, and adding
// the flag later must not throw the recorded progress away.
func (e *Engine) journalTargetMatches(st *restoreState) bool {
	if st.Target == e.restoreTarget() {
		return true
	}
	return len(st.Extracting) > 0 && st.Target == e.targetForOverwrite(false)
}

// adoptInterruptedExtractions takes over the pending extractions of a journal
// when --overwrite allows repairing them. Every adopted source stays marked
// until it is extracted again, so an interrupted run is never reported clean.
func (e *Engine) adoptInterruptedExtractions(st *restoreState) error {
	if len(st.Extracting) == 0 {
		return nil
	}
	if !e.opts.Overwrite || st.SetID != e.man.SetID || !e.journalTargetMatches(st) {
		return interruptedExtraction(st.Extracting)
	}
	if e.Cfg.Restore.ApplySystemConfig {
		for _, r := range e.man.Results {
			for _, id := range st.Extracting {
				if r.Source.ID == id && r.Source.Kind == model.KindSystemConfig {
					return errors.New("incomplete system config extraction requires a separate GOKUPPER_HOME and clean destination; automatic system config apply keeps existing files")
				}
			}
		}
	}
	for _, id := range st.Extracting {
		e.extracting[id] = true
		e.pf("resuming interrupted extraction of %s with --overwrite\n", id)
	}
	return nil
}

func interruptedExtraction(ids []string) error {
	return fmt.Errorf("restore interrupted during extraction of %s; inspect the affected files, then repeat the original restore options with --overwrite and without --resume, or use a separate GOKUPPER_HOME and a clean destination", strings.Join(ids, ", "))
}

// A fresh retry can resolve a pending extraction only by explicitly replacing
// files at the original target. A separate working directory preserves its journal.
func (e *Engine) checkFreshProgress() error {
	st, err := e.readProgress()
	if err != nil || st == nil {
		return err
	}
	if e.journalTargetMatches(st) {
		maps.Copy(e.seeded, st.Seeded)
	}
	return e.adoptInterruptedExtractions(st)
}

func (e *Engine) saveProgress() error {
	st := restoreState{SetID: e.man.SetID, Target: e.restoreTarget(), Seeded: e.seeded}
	for k := range e.done {
		st.Done = append(st.Done, k)
	}
	for k := range e.finished {
		if !e.done[k] {
			st.Done = append(st.Done, k)
		}
	}
	sort.Strings(st.Done)
	for id := range e.extracting {
		st.Extracting = append(st.Extracting, id)
	}
	sort.Strings(st.Extracting)
	b, _ := json.Marshal(st)
	if err := sysutil.WriteFileAtomic(e.statePath(), b, 0o600); err != nil {
		return fmt.Errorf("save restore progress: %w", err)
	}
	return nil
}

// Run executes the restore.
func (e *Engine) Run(ctx context.Context, opts Options) error {
	e.opts = opts
	e.done = map[string]bool{}
	e.extracting = map[string]bool{}
	e.initialized = map[string]bool{}
	e.failures = map[string]string{}
	e.kept, e.imageFiles = map[string]fileList{}, map[string]fileList{}
	e.unverified, e.absent = map[string]string{}, map[string]bool{}
	e.unlinked, e.seeded, e.finished = map[string]fileList{}, map[string]string{}, map[string]bool{}
	e.inventoryTried = false
	if e.opts.Root == "" {
		e.opts.Root = "/"
	}
	root, err := filepath.Abs(e.opts.Root)
	if err != nil {
		return err
	}
	e.opts.Root = root
	// Containers, volumes and databases belong to the Docker daemon, not to a directory:
	// --root cannot redirect them, so a rehearsal would run against the live ones.
	if root != "/" && !opts.FilesOnly {
		return fmt.Errorf("--root %s only redirects files; Docker containers, volumes and databases would still be restored on this host: add --files-only for a rehearsal, or rehearse the full restore on a separate machine", root)
	}
	start := time.Now()
	// 3. choose the set
	var warn string
	if opts.SetID != "" {
		m, cs, err := e.loadNamedSet(ctx, opts)
		if err != nil {
			return err
		}
		e.man, e.cs = m, cs
	} else {
		resolve := e.Repo.ResolveLatest
		if opts.SourceID == "" {
			resolve = e.Repo.ResolveLatestAvailable
		}
		m, cs, w, err := resolve(ctx)
		if err != nil {
			return err
		}
		e.man, e.cs, warn = m, cs, w
	}
	if warn != "" {
		e.pf("WARNING: %s\n", warn)
	}
	e.base = manifestBase(e.man)
	e.pf("restore set %s (created %s, %d archives)\n", e.man.SetID, e.man.CreatedAt.Format(time.RFC3339), e.archiveCount())
	// 5. sizes pre-check (cheap); checksums are verified while downloading each archive
	srcs := e.selected()
	if len(srcs) == 0 {
		return e.nothingSelected()
	}
	if !e.man.Complete {
		missing, _ := e.missing()
		e.pf("WARNING: this set is INCOMPLETE: its backup did not finish successfully. It has no archive of %d requested source(s)\n", len(missing))
	}
	if err := e.preflight(ctx, srcs); err != nil {
		return err
	}
	if opts.DryRun {
		if opts.Resume {
			if err := e.loadProgress(); err != nil {
				return err
			}
		}
		e.plan("RESTORE PLAN (dry run, nothing changed)", srcs)
		return nil
	}
	e.plan("RESTORE PLAN", srcs)
	if !opts.Yes && !e.confirm() {
		return errors.New("aborted: not confirmed (use --yes for unattended restore)")
	}
	lock, err := sysutil.AcquireLock(filepath.Join(e.Home, "state", "gokupper.lock"))
	if err != nil {
		return err
	}
	defer lock.Release()
	if opts.Resume {
		if err := e.loadProgress(); err != nil {
			return err
		}
	} else if err := e.checkFreshProgress(); err != nil {
		return err
	}
	if err := e.saveProgress(); err != nil {
		return err
	}
	if e.Tmp != nil {
		e.Tmp.CleanStale()
	}

	byKind := func(kinds ...string) []model.SourceResult {
		var out []model.SourceResult
		for _, r := range srcs {
			for _, k := range kinds {
				if r.Source.Kind == k {
					out = append(out, r)
				}
			}
		}
		return out
	}
	var failed []string
	fail := func(phase string, err error) {
		if err != nil {
			e.pf("  FAILED: %s: %v\n", phase, err)
			failed = append(failed, phase+": "+err.Error())
		}
	}
	// A failure lets the current phase finish, because its sources do not depend on each other,
	// but no later phase starts: those build on the earlier ones.
	runSources := func(phase string, rs []model.SourceResult, fn func(context.Context, model.SourceResult) error) {
		for _, r := range rs {
			if ctx.Err() != nil {
				err := errors.New("the remaining sources were not restored; repeat the command with --resume to continue")
				if len(e.extracting) > 0 {
					err = interruptedExtraction(slices.Sorted(maps.Keys(e.extracting)))
				}
				fail("interrupted", err)
				return
			}
			id := r.Source.ID
			if e.done[id] {
				if !again(r.Source.Kind) {
					e.pf("  skip (already restored): %s\n", id)
					continue
				}
				delete(e.done, id)
				e.finished[id] = true
			}
			e.pf("[%s] %s %s\n", phase, r.Source.Kind, id)
			if err := fn(ctx, r); err != nil {
				e.failures[id] = err.Error()
				fail(id, err)
				continue
			}
			wasExtracting := e.extracting[id]
			delete(e.extracting, id)
			e.done[id] = true
			if err := e.saveProgress(); err != nil {
				delete(e.done, id)
				if wasExtracting {
					e.extracting[id] = true
				}
				e.failures[id] = err.Error()
				fail(id, err)
			}
		}
	}
	do := func(phase string, rs []model.SourceResult, fn func(context.Context, model.SourceResult) error) {
		if len(failed) == 0 {
			runSources(phase, rs, fn)
		}
	}
	// Keep the journal and failure handling per database. A failed
	// download affects its group, and the rest of the phase still runs.
	doSQLite := func(phase string, rs []model.SourceResult) {
		if len(failed) > 0 || len(rs) == 0 {
			return
		}
		bundles := map[string][]model.SourceResult{}
		for _, group := range model.Archives(e.man.Results) {
			if a := group[0].Archive; a.Member != nil {
				bundles[a.Path] = group
			}
		}
		for _, group := range model.Archives(rs) {
			a := group[0].Archive
			if a.Member == nil {
				runSources(phase, group, e.restoreSQLite)
			} else {
				selected := map[string]bool{}
				for _, r := range group {
					selected[r.Source.ID] = true
				}
				dir, err := os.MkdirTemp(e.Tmp.Dir, "bundle-*")
				if err == nil {
					err = e.Repo.ReadBundle(ctx, e.base, bundles[a.Path], dir, selected)
				}
				runSources(phase, group, func(ctx context.Context, r model.SourceResult) error {
					if err != nil {
						return err
					}
					return e.installSQLite(ctx, r, filepath.Join(dir, r.Source.ID+".sqlite"), r.Archive.Member.SQLiteMetadata)
				})
				if dir != "" {
					os.RemoveAll(dir)
				}
			}
			if ctx.Err() != nil && len(failed) > 0 {
				return
			}
		}
	}
	step := func(phase string, fn func() error) {
		if len(failed) == 0 {
			fail(phase, fn())
		}
	}
	inventory := byKind(model.KindDockerInventory)
	if opts.SourceID != "" {
		do("docker-inventory", inventory, e.restoreInventory)
	} else if len(inventory) > 0 {
		step("docker inventory", func() error { return e.loadSetInventory(ctx) })
		if len(failed) == 0 {
			e.done[inventory[0].Source.ID] = true
		}
	}
	// 9. files
	do("files", byKind(model.KindProject, model.KindBind, model.KindFiles), e.restoreRooted)
	do("system-config", byKind(model.KindSystemConfig), e.restoreSystemConfig)
	// Data in an anonymous volume has to wait for the container that brings the volume.
	split := func(rs []model.SourceResult) (now, later []model.SourceResult) {
		for _, r := range rs {
			if e.inAnonymousVolume(r.Source) {
				later = append(later, r)
			} else {
				now = append(now, r)
			}
		}
		return now, later
	}
	volumes, anonymous := split(byKind(model.KindVolume))
	sqlites, anonymousSQLites := split(byKind(model.KindSQLite))
	if !opts.FilesOnly {
		// 11. images
		do("images", byKind(model.KindImage), e.restoreImage)
		// 15. volumes then sqlite, before Docker could fill empty volumes with image files
		if len(volumes) > 0 {
			step("volume directories", func() error { return e.checkVolumeDirs(ctx) })
		}
		do("volumes", volumes, e.restoreVolume)
	}
	doSQLite("sqlite", sqlites)
	if !opts.FilesOnly {
		// 10. networks / containers
		step("docker create", func() error { return e.createDocker(ctx) })
		do("anonymous volumes", anonymous, e.restoreVolume)
		doSQLite("anonymous sqlite", anonymousSQLites)
		step("container mounts", func() error { return e.verifyMounts(ctx) })
		redis := byKind(model.KindRedis)
		databases := byKind(model.KindPostgresGlobals, model.KindMySQLUsers, model.KindPostgres, model.KindMongo, model.KindMySQL)
		targets := func(rs []model.SourceResult) func() error {
			return func() error {
				if err := e.checkImportedDatabases(ctx, rs); err != nil {
					return err
				}
				return e.checkDatabaseTargets(ctx, rs)
			}
		}
		step("redis targets", targets(redis))
		do("redis before start", redis, e.restoreDB)
		step("start databases", func() error { return e.startDatabases(ctx, append(redis, databases...)) })
		// Every target is checked before the first import, so a refusal never leaves the
		// server half restored.
		step("database targets", targets(databases))
		do("database", databases, e.restoreDB)
		if len(failed) > 0 {
			e.pf("Application startup skipped because an earlier restore step failed\n")
		}
		step("start applications", func() error { return e.startApps(ctx, append(redis, databases...)) })
	}
	do("gokupper-config", byKind(model.KindConfig), e.restoreConfig)
	return e.finish(start, srcs, failed)
}

// again reports whether --resume runs a finished source once more. The journal cannot know what has
// happened to its files since, so missing ones are added and different ones are reported. They are
// never replaced, not even with --overwrite: somebody may have worked with them.
func again(kind string) bool {
	switch kind {
	case model.KindProject, model.KindBind, model.KindFiles, model.KindSystemConfig, model.KindVolume, model.KindSQLite:
		return true
	}
	return false
}

// overwrite reports whether existing files of a source may be replaced.
func (e *Engine) overwrite(id string) bool { return e.opts.Overwrite && !e.finished[id] }

// loadNamedSet loads the set given with --set. An incomplete one needs the operator's consent.
func (e *Engine) loadNamedSet(ctx context.Context, opts Options) (*model.Manifest, *repo.Checksums, error) {
	if opts.AllowIncomplete {
		return e.Repo.LoadIncomplete(ctx, opts.SetID)
	}
	m, cs, err := e.Repo.LoadManifest(ctx, opts.SetID)
	if !errors.Is(err, repo.ErrIncomplete) {
		return m, cs, err
	}
	newest := "there is no complete set"
	if latest, _, _, lerr := e.Repo.ResolveLatest(ctx); lerr == nil {
		newest = "the newest complete set is " + latest.SetID
	}
	return nil, nil, fmt.Errorf("%w; %s; add --allow-incomplete to restore the archives this set does have", err, newest)
}

// nothingSelected explains why there is nothing to restore.
func (e *Engine) nothingSelected() error {
	if e.opts.SourceID == "" {
		return errors.New("no archived sources selected")
	}
	for _, r := range e.man.Results {
		if r.Source.ID != e.opts.SourceID {
			continue
		}
		if r.Archive != nil {
			return fmt.Errorf("source %s (%s) is not restored with --files-only", r.Source.ID, r.Source.Kind)
		}
		return fmt.Errorf("set %s has no archive of source %s (%s)", e.man.SetID, r.Source.ID, cmp.Or(r.Source.Reason, r.Error, r.Source.State))
	}
	return fmt.Errorf("set %s has no source %s", e.man.SetID, e.opts.SourceID)
}

// archiveCount is the number of archives this set actually stores: sources
// without an archive are listed in the manifest but were never backed up.
func (e *Engine) archiveCount() int {
	if e.cs != nil && len(e.cs.Files) > 0 {
		return len(e.cs.Files)
	}
	n := 0
	for _, r := range e.man.Results {
		if r.Archive != nil {
			n++
		}
	}
	return n
}

func (e *Engine) selected() []model.SourceResult {
	rank := map[string]int{}
	for i, id := range e.man.RestoreOrder {
		rank[id] = i
	}
	var out []model.SourceResult
	for _, r := range e.man.Results {
		if r.Archive == nil || !e.requested(r.Source) {
			continue
		}
		if _, ok := rank[r.Source.ID]; !ok {
			rank[r.Source.ID] = len(e.man.RestoreOrder) // unknown to the order: last, never dropped
		}
		out = append(out, r)
	}
	slices.SortStableFunc(out, func(a, b model.SourceResult) int { return cmp.Compare(rank[a.Source.ID], rank[b.Source.ID]) })
	return out
}

// remoteSizes returns the sizes of every object below the set directory, keyed
// by path relative to e.base (the form manifest archive paths use), from a single
// recursive `rclone lsjson -R` call. A single-archive preflight keeps using Stat,
// and a failed listing simply yields an empty map, so the caller falls back to
// Stat per archive instead of failing the restore.
func (e *Engine) remoteSizes(ctx context.Context, srcs int) map[string]int64 {
	if srcs <= 1 {
		return nil
	}
	ents, err := e.RC.List(ctx, e.base, true)
	if err != nil {
		return nil
	}
	sizes := make(map[string]int64, len(ents))
	for _, ent := range ents {
		if ent.IsDir {
			continue
		}
		sizes[trimSetPrefix(ent.Path)] = ent.Size
	}
	return sizes
}

// trimSetPrefix normalizes a listing path into the manifest's relative form.
func trimSetPrefix(p string) string {
	for _, pre := range []string{"./", "/"} {
		p = strings.TrimPrefix(p, pre)
	}
	return p
}

func (e *Engine) preflight(ctx context.Context, srcs []model.SourceResult) error {
	if e.man.OS != "linux" {
		return fmt.Errorf("backup was created on %s; only linux is supported", e.man.OS)
	}
	var need uint64
	// A multi-archive preflight asks the remote for one recursive listing instead
	// of one Stat - and therefore one rclone process - per archive. On a slow
	// backend (crypt over a cloud drive) the per-archive form turns a dry run
	// into a multi-minute wait.
	archives := model.Archives(srcs)
	sizes := e.remoteSizes(ctx, len(archives))
	for _, group := range archives {
		r := group[0]
		if r.Archive.Member == nil {
			need = max(need, tmpBytes(r))
		} else {
			var staged uint64
			for _, item := range group {
				staged += uint64(item.Archive.Member.Size)
			}
			need = max(need, staged)
		}
		size, ok := sizes[r.Archive.Path]
		if !ok {
			ent, err := e.RC.Stat(ctx, e.base+"/"+r.Archive.Path)
			if err != nil {
				return fmt.Errorf("archive %s missing in remote: %w", r.Archive.Path, err)
			}
			size = ent.Size
		}
		if size != r.Archive.Size {
			return fmt.Errorf("archive %s has wrong size (%d != %d)", r.Archive.Path, size, r.Archive.Size)
		}
		if cs, ok := e.cs.Files[r.Archive.Path]; !ok || cs.SHA256 != r.Archive.SHA256 {
			return fmt.Errorf("checksums.json disagrees with manifest for %s", r.Archive.Path)
		}
	}
	// A dry run may arrive without a tmp dir; never dereference a nil e.Tmp and
	// never create state/, logs/ or tmp/ just to print a plan.
	tmpDir := sysutil.ResolveTmpDir(e.Home)
	if e.Tmp != nil {
		tmpDir = e.Tmp.Dir
	}
	free, err := sysutil.FreeBytes(tmpDir)
	if err != nil {
		return err
	}
	need += (uint64(e.Cfg.MinFreeDiskMB) << 20) / 4
	if free < need {
		return fmt.Errorf("not enough local disk space to unpack the largest archive (%d MiB needed in %s, %d MiB free)", need>>20, tmpDir, free>>20)
	}
	if e.man.Arch != runtime.GOARCH {
		e.warnings = append(e.warnings, fmt.Sprintf("architecture differs (backup %s, here %s): custom docker images may not run", e.man.Arch, runtime.GOARCH))
	}
	tools := map[string]bool{toolTar: true}
	needCompose := !e.opts.FilesOnly && e.opts.SourceID == ""
	if needCompose {
		tools[toolDocker] = true
	}
	for _, r := range srcs {
		if r.Source.Kind == model.KindSQLite {
			tools[toolSQLite3] = true
		}
		if usesDocker(r.Source.Kind) {
			tools[toolDocker] = true
		}
	}
	missing := hostMissing(tools, needCompose)
	if len(missing) == 0 {
		return nil
	}
	pm, havePM := detectPkgManager(exec.LookPath)
	if e.opts.DryRun {
		w := "missing tools (install with --install-deps): " + strings.Join(missing, ", ")
		if havePM {
			w += fmt.Sprintf("; %s would install: %s", pm.Name, strings.Join(pm.planned(missing), " "))
		}
		e.warnings = append(e.warnings, w)
		return nil
	}
	if !(e.opts.InstallDeps || e.Cfg.Restore.InstallPackages) {
		return fmt.Errorf("missing tools: %s (install them or pass --install-deps)", strings.Join(missing, ", "))
	}
	if !havePM {
		return fmt.Errorf("missing tools: %s; no supported package manager (apt-get, dnf, yum, zypper, pacman) found, install them manually", strings.Join(missing, ", "))
	}
	// Package lists are refreshed before probing: on a fresh host both the probe
	// (apt-cache show) and the install would fail against an empty database.
	if line, err := pm.refresh(ctx); err != nil {
		return fmt.Errorf("install missing tools: %w", err)
	} else if line != "" {
		e.pf("refreshing package lists: %s\n", line)
	}
	pkgs, err := pm.resolvePackages(ctx, missing)
	if err != nil {
		return fmt.Errorf("install missing tools: %w", err)
	}
	argv := pm.installArgs(pkgs)
	e.pf("detected package manager: %s\n", pm.Name)
	e.pf("installing packages: %s\n", strings.Join(pkgs, " "))
	cmd := exec.CommandContext(ctx, pm.Name, argv...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("package installation failed (%s %s): %w", pm.Name, strings.Join(pkgs, " "), err)
	}
	// Apt/dnf happily exit 0 for a plugin package that only lands on the next
	// boot, so the tools are probed again instead of assuming success.
	if still := hostMissing(tools, needCompose); len(still) > 0 {
		return fmt.Errorf("package installation (%s %s) completed but these tools are still missing: %s; install them manually and re-run the restore", pm.Name, strings.Join(pkgs, " "), strings.Join(still, ", "))
	}
	return nil
}

// tmpBytes is the temporary space the restore of r takes. Dumps are unpacked next to the
// downloaded archive; everything else is unpacked straight to its destination.
func tmpBytes(r model.SourceResult) uint64 {
	n := r.Archive.Size
	if model.IsDatabase(r.Source.Kind) || r.Source.Kind == model.KindSQLite {
		n += max(r.Archive.RawSize, r.Archive.Size)
	}
	return uint64(n)
}

func (e *Engine) confirm() bool {
	st, err := os.Stdin.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	fmt.Fprint(e.Out, "\nThis will overwrite files/containers/databases. Type 'yes' to continue: ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.TrimSpace(line) == "yes"
}

func (e *Engine) plan(title string, srcs []model.SourceResult) {
	e.pf("%s\n", title)
	var total int64
	for _, group := range model.Archives(srcs) {
		total += group[0].Archive.Size
	}
	for _, r := range srcs {
		size := r.Archive.Size
		mark := ""
		if r.Archive.Member != nil {
			size = r.Archive.Member.Size
			mark = " [shared archive]"
		}
		if e.done[r.Source.ID] {
			mark += " [already restored]"
		}
		dest := r.Source.Path
		if r.Source.Kind == model.KindVolume {
			dest = "docker volume " + r.Source.Volume
		}
		if model.IsDatabase(r.Source.Kind) {
			dest = fmt.Sprintf("%s %s in container %s", r.Source.DBType, r.Source.DBName, r.Source.Container)
		}
		e.pf("  %-9s %-14s %10d B  -> %s%s\n", r.Source.Kind, r.Source.ID, size, dest, mark)
	}
	e.pf("total download: %d MiB, one archive at a time\n", total>>20)
	if e.opts.Root != "/" {
		e.pf("files are extracted under --root %s; Docker is not touched\n", e.opts.Root)
	}
	for _, w := range e.warnings {
		e.pf("WARNING: %s\n", w)
	}
	missing, _ := e.missing()
	for _, g := range missing {
		e.pf("NOT RESTORABLE (not backed up): %s\n", g)
	}
}

func usesDocker(kind string) bool {
	return kind == model.KindImage || kind == model.KindVolume || model.IsDatabase(kind)
}

// fetchBackoff is a variable so tests do not have to wait out a rate limit.
var fetchBackoff = rclone.NextBackoff

// fetch downloads one archive into tmp and verifies size and SHA-256 BEFORE it is used.
func (e *Engine) fetch(ctx context.Context, rec *model.ArchiveRecord) (*sysutil.File, error) {
	f, err := e.Tmp.Create("restore")
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	var lastErr error
	base := time.Duration(e.Cfg.Timeouts.BackoffSeconds) * time.Second
	backoff := base
	for attempt := 0; attempt <= e.Cfg.Timeouts.Retries; attempt++ {
		if attempt > 0 {
			backoff = fetchBackoff(base, backoff, lastErr)
			if err := sysutil.Sleep(ctx, backoff); err != nil {
				break
			}
			backoff *= 2
		}
		_, _ = f.Seek(0, 0)
		_ = f.Truncate(0)
		h.Reset()
		lastErr = e.RC.Cat(ctx, e.base+"/"+rec.Path, io.MultiWriter(f, h))
		f.Track()
		if lastErr == nil {
			st, _ := f.Stat()
			switch {
			case st.Size() != rec.Size:
				lastErr = fmt.Errorf("size mismatch for %s: %d != %d", rec.Path, st.Size(), rec.Size)
			case hex.EncodeToString(h.Sum(nil)) != rec.SHA256:
				lastErr = fmt.Errorf("sha256 mismatch for %s: archive is corrupt, refusing to extract", rec.Path)
			default:
				if err := f.Sync(); err != nil {
					f.Remove()
					return nil, err
				}
				return f, nil
			}
		}
		if ctx.Err() != nil || errors.Is(lastErr, rclone.ErrNotFound) {
			break
		}
	}
	f.Remove()
	return nil, lastErr
}

func rel(abs string) string { return stream.CleanRel(abs) }

// relInside reports an error when dest is not root itself or a descendant of it,
// so a validated relative name can never resolve outside the intended directory.
func relInside(root, dest string) error {
	r, err := filepath.Rel(root, dest)
	if err != nil {
		return fmt.Errorf("cannot relate %q to %q: %w", dest, root, err)
	}
	if r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return fmt.Errorf("path %q escapes %q", dest, root)
	}
	return nil
}

// recordExtraction persists a flag before starting a non-atomic extraction and
// reports whether the source was already marked before the call.
func (e *Engine) recordExtraction(id string, extracting bool) (alreadyMarked bool, err error) {
	alreadyMarked = e.extracting[id]
	if extracting {
		e.extracting[id] = true
	} else {
		delete(e.extracting, id)
	}
	if err := e.saveProgress(); err != nil {
		if alreadyMarked {
			e.extracting[id] = true
		} else {
			delete(e.extracting, id)
		}
		return alreadyMarked, err
	}
	return alreadyMarked, nil
}

func (e *Engine) tarExtract(ctx context.Context, id, archive, dir string, extra ...string) error {
	args := []string{"-x", "-z", "-f", archive, "-C", dir, "--numeric-owner", "--acls", "--xattrs", "--xattrs-include=*", "--xattrs-exclude=security.*", "-p"}
	if os.Geteuid() == 0 {
		args = append(args, "--same-owner")
	}
	args = append(args, extra...)
	// The context is bound to the process so SIGINT/SIGTERM stops tar promptly
	// instead of leaving a full-archive extraction running to completion.
	cmd := exec.CommandContext(ctx, "tar", args...)
	cmd.Env = append(cmd.Environ(), "LC_ALL=C")
	eb := sysutil.NewLimitedBuffer(4096)
	cmd.Stderr = eb
	alreadyMarked, err := e.recordExtraction(id, true)
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		// No extractor started, so the source can be retried safely.
		startErr := fmt.Errorf("start tar extract: %w", err)
		if alreadyMarked {
			return startErr
		}
		_, clearErr := e.recordExtraction(id, false)
		return errors.Join(startErr, clearErr)
	}
	if err := cmd.Wait(); err != nil {
		// Whatever the error says, tar may have written files before it.
		return fmt.Errorf("tar extract: %w: %s", err, strings.TrimSpace(eb.String()))
	}
	// The source completion checkpoint clears this entry.
	return nil
}

func (e *Engine) restoreRooted(ctx context.Context, r model.SourceResult) error {
	var rules Rules
	s := r.Source
	switch s.Kind {
	case model.KindFiles:
		for _, f := range s.Files {
			rules.Exact = append(rules.Exact, rel(f))
		}
	default:
		rules.Prefixes = []string{rel(s.Path)}
	}
	return e.extractVerified(ctx, r, rules, e.opts.Root)
}

func (e *Engine) extractVerified(ctx context.Context, r model.SourceResult, rules Rules, dest string) error {
	f, err := e.fetch(ctx, r.Archive)
	if err != nil {
		return err
	}
	defer f.Remove()
	return e.extractKeeping(ctx, r, f.Name(), rules, dest, e.overwrite(r.Source.ID))
}

// extractKeeping validates and unpacks an archive. Unless replace is set, files that already exist
// on this host stay, and those that differ from the backup are recorded.
func (e *Engine) extractKeeping(ctx context.Context, r model.SourceResult, archive string, rules Rules, dest string, replace bool) error {
	c, err := compareArchive(archive, rules, dest, replace, nil)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	return e.unpack(ctx, r, archive, dest, replace, c)
}

// unpack extracts an archive that was compared with its destination.
func (e *Engine) unpack(ctx context.Context, r model.SourceResult, archive, dest string, replace bool, c *comparison) error {
	id, changes := r.Source.ID, c.missing
	var args []string
	if replace {
		changes += c.kept.Count + len(c.unlinked)
	} else {
		if c.kept.Count > 0 {
			e.kept[id] = c.kept
		}
		args = []string{"--skip-old-files", "--anchored", "--no-wildcards"}
		var links fileList
		for _, name := range c.unlinked {
			args = append(args, "--exclude="+name)
			links.add(filepath.Join(dest, name))
		}
		if links.Count > 0 {
			e.unlinked[id] = links
		}
	}
	if e.finished[id] {
		if changes == 0 {
			e.pf("  skip (already restored): %s\n", id)
			return nil
		}
		e.pf("  %d file(s) of %s changed on this host after it was restored; restoring it again\n", changes, id)
	}
	return e.tarExtract(ctx, id, archive, dest, args...)
}

func (e *Engine) restoreSystemConfig(ctx context.Context, r model.SourceResult) error {
	var rules Rules
	for _, f := range r.Source.Files {
		rules.Prefixes = append(rules.Prefixes, rel(f))
	}
	stage := filepath.Join(e.Home, "state", "restored-system-config")
	if e.Cfg.Restore.ApplySystemConfig {
		// Never overwrite: existing system files are kept.
		f, err := e.fetch(ctx, r.Archive)
		if err != nil {
			return err
		}
		defer f.Remove()
		return e.extractKeeping(ctx, r, f.Name(), rules, e.opts.Root, false)
	}
	e.manual = append(e.manual, "system configuration was extracted to "+stage+"; review and copy what you need (or set restore.apply_system_config=true). machine-id, SSH host keys and NIC configs are never restored automatically")
	return e.extractVerified(ctx, r, rules, stage)
}

func (e *Engine) restoreImage(ctx context.Context, r model.SourceResult) error {
	f, err := e.fetch(ctx, r.Archive)
	if err != nil {
		return err
	}
	defer f.Remove()
	gz, err := gzip.NewReader(io.NewSectionReader(f, 0, r.Archive.Size))
	if err != nil {
		return err
	}
	defer gz.Close()
	cmd := exec.CommandContext(ctx, "docker", "load")
	cmd.Stdin = gz
	eb := sysutil.NewLimitedBuffer(2048)
	cmd.Stderr, cmd.Stdout = eb, eb
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker load: %w: %s", err, eb.String())
	}
	return nil
}

func (e *Engine) restoreVolume(ctx context.Context, r model.SourceResult) error {
	v, err := e.volumeForRestore(ctx, r.Source)
	if err != nil {
		return err
	}
	empty, err := isEmptyDir(v.dir)
	if err != nil {
		return err
	}
	f, err := e.fetch(ctx, r.Archive)
	if err != nil {
		return err
	}
	defer f.Remove()
	untouched, err := e.untouched(ctx, v)
	if err != nil {
		return err
	}
	// Image files that the backup does not have. Its databases are sources of their own.
	surplus := map[string]bool{}
	if untouched {
		files, err := filesBelow(v.dir)
		if err != nil {
			return err
		}
		for _, name := range files {
			surplus[name] = true
		}
		for _, o := range e.man.Results {
			if o.Archive != nil && inVolume(o.Source) && o.Source.Volume == r.Source.Volume {
				delete(surplus, strings.TrimPrefix(o.Source.Meta["volume_relpath"], "/"))
			}
		}
	}
	overwrite := e.overwrite(r.Source.ID)
	c, err := compareArchive(f.Name(), Rules{Any: true}, v.dir, overwrite || untouched, func(name string) error {
		delete(surplus, name)
		if link := symlinkAbove(v.dir, name); link != "" {
			return fmt.Errorf("%s is a symlink on this host but a directory in the backup; refusing to write through it", link)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("volume %s: %w", v.name, err)
	}
	// Mixing the files of a cold database copy with those of an existing server corrupts both,
	// so "keep existing files" is not a safe default here.
	if db := r.Source.ColdDatabase(); db != "" && !empty && !untouched && !overwrite && c.missing+c.kept.Count > 0 {
		return fmt.Errorf("volume %s already contains files and holds the raw data of database container %s: %s", v.name, db, needsOverwrite)
	}
	if untouched && !overwrite {
		// The comparison took a while, so this is checked right before writing.
		if ok, err := e.untouched(ctx, v); err != nil || !ok {
			return errors.Join(fmt.Errorf("volume %s was used while it was being restored; stop whatever uses it and repeat the restore", v.name), err)
		}
	}
	if err := e.unpack(ctx, r, f.Name(), v.dir, overwrite || untouched, c); err != nil {
		return err
	}
	if empty && c.root != "" {
		// An empty volume has nothing to keep except its own directory, whose owner and mode
		// belong to the backup too.
		if err := e.tarExtract(ctx, r.Source.ID, f.Name(), v.dir, "--no-recursion", "--occurrence=1", c.root); err != nil {
			return err
		}
	}
	if untouched {
		e.noteImageFiles(r.Source.ID, v.dir, slices.Sorted(maps.Keys(surplus)))
		return e.seal(ctx, v)
	}
	return nil
}

// sqlitePath returns where a database belongs, relative to its volume or to the restore root. The
// archive decides that, so the recorded path is validated as carefully as a tar member.
func (e *Engine) sqlitePath(s model.Source) (string, error) {
	path := s.Path
	if inVolume(s) && !e.opts.FilesOnly {
		path = s.Meta["volume_relpath"]
	}
	rel, err := cleanMember(strings.TrimPrefix(path, "/"))
	if err == nil && rel == "." {
		err = errors.New("empty path")
	}
	if err != nil {
		return "", fmt.Errorf("sqlite source %s: unsafe path: %w", s.ID, err)
	}
	return rel, nil
}

type sqliteTarget struct {
	dir       *os.Root // the directory of the database
	path      string   // of the database
	volume    *hostVolume
	untouched bool // the volume contains nothing but image files
}

// openSQLiteTarget opens the directory that a database belongs in, and creates it if needed.
func (e *Engine) openSQLiteTarget(ctx context.Context, s model.Source) (*sqliteTarget, error) {
	rel, err := e.sqlitePath(s)
	if err != nil {
		return nil, err
	}
	if !inVolume(s) || e.opts.FilesOnly {
		t := &sqliteTarget{path: filepath.Join(cmp.Or(e.opts.Root, "/"), rel)}
		if err := os.MkdirAll(filepath.Dir(t.path), 0o755); err != nil {
			return nil, err
		}
		t.dir, err = os.OpenRoot(filepath.Dir(t.path))
		return t, err
	}
	v, err := e.volumeForRestore(ctx, s)
	if err != nil {
		return nil, err
	}
	t := &sqliteTarget{path: filepath.Join(v.dir, rel), volume: v}
	if t.untouched, err = e.untouched(ctx, v); err != nil {
		return nil, err
	}
	// os.Root refuses every path that leaves the volume, also through a symlink.
	root, err := os.OpenRoot(v.dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err = root.MkdirAll(filepath.Dir(rel), 0o755); err == nil {
		t.dir, err = root.OpenRoot(filepath.Dir(rel))
	}
	if err != nil {
		return nil, fmt.Errorf("sqlite source %s: volume %s: %w", s.ID, v.name, err)
	}
	return t, nil
}

func (e *Engine) restoreSQLite(ctx context.Context, r model.SourceResult) error {
	if _, err := e.sqlitePath(r.Source); err != nil {
		return err
	}
	f, err := e.fetch(ctx, r.Archive)
	if err != nil {
		return err
	}
	defer f.Remove()
	if _, err := ValidateArchive(f.Name(), Rules{Exact: []string{"meta.json", "database.sqlite"}}); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(e.Tmp.Dir, "sq")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	files, err := ExtractEntries(f.Name(), dir, "meta.json", "database.sqlite")
	if err != nil || files["database.sqlite"] == "" {
		return fmt.Errorf("sqlite archive incomplete: %v", err)
	}
	var meta backup.MetaDoc
	if b, err := os.ReadFile(files["meta.json"]); err == nil {
		_ = json.Unmarshal(b, &meta)
	}
	return e.installSQLite(ctx, r, files["database.sqlite"], meta.SQLiteMetadata)
}

func (e *Engine) installSQLite(ctx context.Context, r model.SourceResult, database string, meta model.SQLiteMetadata) error {
	if err := e.checkSQLite(ctx, r, database); err != nil {
		return err
	}
	target, err := e.openSQLiteTarget(ctx, r.Source)
	if err != nil {
		return err
	}
	defer target.dir.Close()
	name, dest := filepath.Base(target.path), target.path
	overwrite := e.overwrite(r.Source.ID)
	replace := overwrite || target.untouched
	keep := func() {
		e.pf("  skip (destination exists): %s\n", dest)
		e.kept[r.Source.ID] = fileList{Count: 1, Examples: []string{dest}}
	}
	sidecars := []string{name + "-wal", name + "-shm", name + "-journal"}
	before, err := fileStates(target.dir, append(sidecars, name))
	if err != nil {
		return err
	}
	if !overwrite {
		// SQLite applies a log to the database next to it: to an existing one, which then is not
		// what its main file says, or to the restored one.
		var log string
		for _, sc := range sidecars {
			if activeLog(target.dir, sc) {
				log = sc
			}
		}
		if _, err := target.dir.Lstat(name); err == nil && !replace {
			if log == "" && sameDatabase(target.dir, name, database) {
				e.pf("  skip (already restored): %s\n", dest)
			} else {
				keep()
			}
			return nil
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if log != "" {
			return fmt.Errorf("%s belongs to a different database than the backup; move it away, or use --overwrite to delete it", filepath.Join(filepath.Dir(dest), log))
		}
	}
	in, err := os.Open(database)
	if err != nil {
		return err
	}
	defer in.Close()
	tmpName := ".gokupper-restore-" + rand.Text()
	tmp, err := target.dir.OpenFile(tmpName, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer target.dir.Remove(tmpName)
	defer tmp.Close()
	if _, err := io.Copy(tmp, in); err != nil {
		return err
	}
	if meta.Mode != 0 {
		// Only permission bits are applied: setuid, setgid and sticky bits from the
		// archive must never reach a file this host keeps executing.
		if err := tmp.Chmod(os.FileMode(meta.Mode) & 0o0777); err != nil {
			return err
		}
	}
	if os.Geteuid() == 0 && meta.Uid >= 0 && meta.HasOwner {
		if err := tmp.Chown(meta.Uid, meta.Gid); err != nil {
			return err
		}
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	// Removing the sidecars and replacing the database is not atomic, so the
	// journal records the destructive phase before it starts (as tarExtract does).
	alreadyMarked, err := e.recordExtraction(r.Source.ID, true)
	if err != nil {
		return err
	}
	// The copy took a while. Nothing may have changed since the decision to write.
	if err := e.checkSQLiteTarget(ctx, target, overwrite, before, append(sidecars, name)); err != nil {
		if !alreadyMarked {
			_, _ = e.recordExtraction(r.Source.ID, false)
		}
		return fmt.Errorf("%s: %w; stop whatever uses it and repeat the restore", dest, err)
	}
	if overwrite {
		for _, sc := range sidecars {
			if err := target.dir.Remove(sc); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	if replace {
		if err := target.dir.Rename(tmpName, name); err != nil {
			return err
		}
	} else if err := target.dir.Link(tmpName, name); err != nil {
		if errors.Is(err, os.ErrExist) {
			keep()
			return nil
		}
		return err
	}
	if target.untouched {
		// The fingerprint must describe the volume without the temporary file, whose name is gone.
		_ = target.dir.Remove(tmpName)
		if err := e.seal(ctx, target.volume); err != nil {
			return err
		}
	}
	if !alreadyMarked {
		_, _ = e.recordExtraction(r.Source.ID, false)
	}
	return nil
}

// checkSQLiteTarget refuses to write next to somebody who uses the database.
func (e *Engine) checkSQLiteTarget(ctx context.Context, t *sqliteTarget, overwrite bool, before string, names []string) error {
	if t.volume != nil {
		out, err := e.D.Run(ctx, "ps", "-q", "--filter", "volume="+t.volume.name)
		if err != nil {
			return err
		}
		if len(strings.Fields(string(out))) > 0 {
			return fmt.Errorf("volume %s is in use by a running container", t.volume.name)
		}
		if t.untouched && !overwrite && !e.neverStarted(ctx, t.volume.name) {
			return fmt.Errorf("volume %s was used while it was being restored", t.volume.name)
		}
	}
	now, err := fileStates(t.dir, names)
	if err == nil && now != before {
		err = errors.New("the database was changed while it was being restored")
	}
	return err
}

// fileStates describes files so that every change to one of them shows.
func fileStates(dir *os.Root, names []string) (string, error) {
	var out strings.Builder
	for _, name := range names {
		st, err := dir.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintf(&out, "%q absent\n", name)
			continue
		}
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&out, "%q %s\n", name, fileState(st))
	}
	return out.String(), nil
}

// activeLog reports whether SQLite would apply a log to the database next to it. An empty one, a
// rollback journal with a zeroed header (journal_mode=PERSIST) and the index of a WAL have no content.
func activeLog(dir *os.Root, name string) bool {
	st, err := dir.Lstat(name)
	if errors.Is(err, os.ErrNotExist) || strings.HasSuffix(name, "-shm") {
		return false
	}
	if err != nil || !st.Mode().IsRegular() {
		return true
	}
	if !strings.HasSuffix(name, "-journal") {
		return st.Size() > 0
	}
	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return true
	}
	defer f.Close()
	header := make([]byte, 28)
	n, err := io.ReadFull(f, header)
	return (err != nil && n > 0) || len(bytes.Trim(header[:n], "\x00")) > 0
}

// checkSQLite validates a staged database file. A custom or mapping collation the
// host's sqlite3 does not know makes quick_check fail on an otherwise intact
// file, so that failure alone is downgraded to a warning backed by a header
// check. Real corruption still aborts the restore.
func (e *Engine) checkSQLite(ctx context.Context, r model.SourceResult, path string) error {
	out, err := exec.CommandContext(ctx, "sqlite3", "-readonly", path, "PRAGMA quick_check;").CombinedOutput()
	check := strings.TrimSpace(string(out))
	if err == nil && check == "ok" {
		return nil
	}
	if !sqlite.UnsupportedCollation(check) {
		if check == "" && err != nil {
			check = err.Error()
		}
		return fmt.Errorf("restored sqlite file failed quick_check: %s", check)
	}
	e.pf("  WARNING: sqlite quick_check skipped for %s (unsupported custom collation: %s)\n", r.Source.Name, check)
	e.warnings = append(e.warnings, fmt.Sprintf("sqlite quick_check skipped for %s (unsupported custom collation: %s)", r.Source.Name, check))
	return sqlite.CheckHeader(path)
}
