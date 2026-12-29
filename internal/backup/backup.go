// Package backup orchestrates a backup run: discovery, per-source streaming archives,
// verification, manifest, commit (complete marker + latest.json) and retention.
package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"gokupper/internal/config"
	"gokupper/internal/dbs"
	"gokupper/internal/discover"
	"gokupper/internal/dockerx"
	"gokupper/internal/model"
	"gokupper/internal/rclone"
	"gokupper/internal/repo"
	"gokupper/internal/status"
	"gokupper/internal/stream"
	"gokupper/internal/sysutil"
)

type Options struct {
	DryRun    bool
	SourceIDs []string
	// IgnoreJournal discards a stale recovery journal instead of refusing to run. Container
	// restarts are still attempted best-effort, but a leftover journal can no longer block
	// every future backup (GK-02).
	IgnoreJournal bool
}

type Runner struct {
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
	Inv     *discover.Inventory
	// ImageDigest replaces the question to the registry of an image, see discover.Builder.
	ImageDigest func(ctx context.Context, name string) (string, error)

	mu        sync.Mutex
	gate      rclone.Gate
	quiesceMu sync.Mutex
	results   map[string]*model.SourceResult
	journal   runState
	dbDur     time.Duration
	fileDur   time.Duration
	verDur    time.Duration
	rawSum    int64
	compSum   int64
	// journalOwned is set when this run wrote the recovery journal itself, and markerWritten
	// once the remote set marker exists: together they prove whether a clean failure left any
	// remote trace that a next run would report as PREVIOUS_RUN_INTERRUPTED (Live Forensics #6).
	journalOwned  bool
	markerWritten bool
}

// classify maps an error to its anonymous status code. It relies on error types: messages quote
// paths, container and database names, so words like "auth" or "rclone" in them prove nothing.
func classify(err error) string {
	var rcloneErr *rclone.CmdError
	switch {
	case errors.Is(err, ErrDatabaseLocked):
		return status.ErrDatabaseLocked
	case errors.Is(err, ErrLocalDisk) || errors.Is(err, syscall.ENOSPC):
		return status.ErrDiskSpace
	case errors.Is(err, repo.ErrVerification):
		return status.ErrVerificationFailed
	case errors.As(err, &rcloneErr):
		s := strings.ToLower(rcloneErr.Stderr)
		if strings.Contains(s, "quota") || strings.Contains(s, "insufficient storage") || strings.Contains(s, "no space") {
			return status.ErrRemoteFull
		}
		return status.ErrStorageUnavailable
	case errors.Is(err, rclone.ErrNotFound):
		return status.ErrStorageUnavailable
	case dbs.AuthFailed(err):
		return status.ErrAuthFailed
	}
	return status.ErrBackupFailed
}

// Result of a run.
type Result struct {
	SetID    string
	Complete bool
	Partial  bool
	Manifest *model.Manifest
}

func (r *Runner) printf(f string, a ...any) {
	if r.Out != nil {
		fmt.Fprintf(r.Out, f, a...)
	}
}

// Run executes a backup.
func (r *Runner) Run(ctx context.Context, opts Options) (*Result, error) {
	start := time.Now().UTC()
	r.gate = rclone.Gate{}
	r.results = map[string]*model.SourceResult{}
	r.journalOwned, r.markerWritten = false, false
	diagnose := func(format string, args ...any) {
		r.printf("%s\n", sysutil.Redact(fmt.Sprintf(format, args...)))
	}
	if !opts.DryRun {
		diagnose = r.Log.Printf
		r.Status.Begin(start)
		if err := r.RecoverInterrupted(ctx); err != nil {
			if !opts.IgnoreJournal {
				r.Status.AddError(classify(err))
				r.finishFailed(start)
				return nil, fmt.Errorf("cannot recover interrupted backup: %w", err)
			}
			r.Log.Printf("WARNING: ignoring the stale backup journal as requested: %v", err)
			if len(r.journal.Stopped) > 0 {
				r.Log.Printf("MANUAL ACTION REQUIRED: discarding the journal while these containers may still be stopped: %s (start them with `docker start <name>`)", strings.Join(r.journal.Stopped, ", "))
			}
			if err := os.Remove(r.statePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
				r.Log.Printf("WARNING: could not remove the stale backup journal: %v", err)
			}
			r.journal = runState{}
		}
	}
	checks := preflight(ctx, r.Cfg, r.RC, r.Home, opts.DryRun)
	for _, c := range checks {
		if !c.OK && c.Fatal {
			if !opts.DryRun {
				r.Status.AddError(preflightErrorCode(c.Name))
				r.finishFailed(start)
			}
			return nil, fmt.Errorf("preflight failed: %s: %s", c.Name, c.Detail)
		}
		if !c.OK {
			diagnose("preflight warning: %s: %s", c.Name, c.Detail)
		}
	}
	b := &discover.Builder{Cfg: r.Cfg, D: r.D, Probe: true, Log: diagnose, Logger: r.Log, ImageDigest: r.ImageDigest}
	inv, err := b.Build(ctx)
	if err != nil {
		if !opts.DryRun {
			r.Status.AddError(status.ErrBackupFailed)
			r.finishFailed(start)
		}
		return nil, err
	}
	r.Inv = inv
	plan := inv.Sources
	partial := len(opts.SourceIDs) > 0
	if !partial && inv.DockerErr != "" {
		if !opts.DryRun {
			r.Status.AddError(status.ErrBackupFailed)
			r.finishFailed(start)
		}
		return nil, fmt.Errorf("docker discovery is incomplete: %s", inv.DockerErr)
	}
	if partial {
		want, selected := map[string]bool{}, map[string]bool{}
		for _, id := range opts.SourceIDs {
			want[id], selected[id] = true, true
		}
		var sel []*model.Source
		for _, s := range inv.Sources {
			// A selected source brings along the nested mounts its archive misses, so that a
			// partial set reports the gap just like a full one.
			if want[s.ID] || selected[s.Meta["nested_in"]] {
				sel = append(sel, s)
				delete(want, s.ID)
			}
		}
		if len(want) > 0 {
			if !opts.DryRun {
				// The run already marked status.json as running: leaving it there after an
				// unknown --source id is returned would look like a backup that never ends (P2-3).
				r.Status.AddError(status.ErrBackupFailed)
				r.finishFailed(start)
			}
			return nil, fmt.Errorf("unknown source id(s): %v (see `gokupper discover`)", slices.Sorted(maps.Keys(want)))
		}
		plan = sel
	}
	setID, err := repo.NewSetID(start)
	if err != nil {
		if !opts.DryRun {
			r.Status.AddError(status.ErrBackupFailed)
			r.finishFailed(start)
		}
		return nil, fmt.Errorf("create backup set ID: %w", err)
	}
	base := repo.SetPathFor(setID, partial)
	if opts.DryRun {
		r.printDryRun(plan, base)
		return &Result{SetID: setID, Partial: partial}, nil
	}
	if !partial {
		r.warnRemoteCapacity(ctx)
	}
	if err := r.saveState(runState{PID: os.Getpid(), SetID: setID, Base: base, Started: start}); err != nil {
		r.Status.AddError(status.ErrBackupFailed)
		r.finishFailed(start)
		return nil, err
	}
	r.journalOwned = true
	r.RC.Retries = r.Cfg.Timeouts.Retries
	r.RC.Backoff = time.Duration(r.Cfg.Timeouts.BackoffSeconds) * time.Second
	if err := r.RC.PutBytes(ctx, base+"/"+repo.MarkerName, mustJSON(repo.Marker{SetID: setID, Created: start, Tool: "gokupper " + r.Version})); err != nil {
		r.Status.AddError(status.ErrStorageUnavailable)
		r.finishFailed(start)
		return nil, fmt.Errorf("cannot write set marker: %w", err)
	}
	r.markerWritten = true
	r.Log.Printf("backup set %s started: %d sources", setID, len(plan))

	// Stages: recovery+images, databases, sqlite, files/volumes.
	stages := [][]string{
		{model.KindConfig, model.KindDockerInventory, model.KindSystemConfig, model.KindImage},
		{model.KindPostgresGlobals, model.KindPostgres, model.KindMongo, model.KindMySQLUsers, model.KindMySQL, model.KindRedis},
		{model.KindSQLite},
		{model.KindVolume, model.KindProject, model.KindBind, model.KindFiles},
	}
	var deferred, lateFiles []*model.Source
	pendingParents := map[string]bool{}
	for si, kinds := range stages {
		if si == 3 {
			r.verifySizes(ctx, setID, partial, true)
			r.applySQLiteExcludes(plan)
			for _, s := range deferred {
				if s.Kind == model.KindSQLite && s.Meta["parent"] != "" {
					pendingParents[s.Meta["parent"]] = true
				}
			}
		}
		var jobs []*model.Source
		for _, s := range plan {
			if s.State == model.StateDetected && slices.Contains(kinds, s.Kind) {
				if pendingParents[s.ID] {
					// The parent must know whether to include the SQLite files.
					lateFiles = append(lateFiles, s)
				} else {
					jobs = append(jobs, s)
				}
			}
		}
		deferred = append(deferred, r.runStage(ctx, jobs, base, false)...)
		if ctx.Err() != nil {
			break
		}
	}
	r.runStage(ctx, deferred, base, true)
	if len(lateFiles) > 0 && ctx.Err() == nil {
		r.verifySizes(ctx, setID, partial, true)
		r.applySQLiteExcludes(deferred)
		lateDeferred := r.runStage(ctx, lateFiles, base, false)
		r.runStage(ctx, lateDeferred, base, true)
	}
	result, err := r.finalize(ctx, start, setID, base, plan, partial)
	if err == nil && ctx.Err() == nil && len(r.journal.Stopped) == 0 {
		if err := os.Remove(r.statePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			r.Log.Printf("could not remove backup journal: %v", err)
		}
	}
	return result, err
}

func mustJSON(v any) []byte { b, _ := json.MarshalIndent(v, "", "  "); return b }

func (r *Runner) warnRemoteCapacity(ctx context.Context) {
	ab, err := r.RC.About(ctx)
	if err != nil || ab == nil || ab.Free == nil {
		return
	}
	var last int64
	for _, rn := range r.Status.S.Runs {
		last = rn.TotalBytes
	}
	if last > 0 && *ab.Free < last {
		r.Log.Printf("WARNING: remote free space (%d MiB) is below the size of the previous set (%d MiB); upload may fail", *ab.Free>>20, last>>20)
	}
}

func (r *Runner) runStage(ctx context.Context, jobs []*model.Source, base string, finalAttempt bool) []*model.Source {
	var candidates, anonymous, other []*model.Source
	for _, s := range jobs {
		switch {
		case !bundleCandidate(s):
			other = append(other, s)
		case dockerx.IsAnonymousName(s.Volume):
			// Anonymous volumes are restored in a later phase. Keep their
			// snapshots separate to avoid downloading a bundle twice.
			anonymous = append(anonymous, s)
		default:
			candidates = append(candidates, s)
		}
	}
	var deferred []*model.Source
	if len(candidates)+len(anonymous) > 1 {
		deferred = r.backupSQLite(ctx, candidates, base, finalAttempt)
		deferred = append(deferred, r.backupSQLite(ctx, anonymous, base, finalAttempt)...)
		jobs = other
	}
	sem := make(chan struct{}, r.Cfg.MaxConcurrent)
	var wg sync.WaitGroup
	for _, s := range jobs {
		sem <- struct{}{}
		wg.Add(1)
		go func(s *model.Source) {
			defer func() { <-sem; wg.Done() }()
			res, rateLimited := r.backupSource(ctx, s, base, finalAttempt)
			if rateLimited && !finalAttempt && ctx.Err() == nil {
				r.Log.Printf("deferring rate-limited source %s (%s): %s", s.ID, s.Kind, res.Error)
				r.mu.Lock()
				deferred = append(deferred, s)
				r.mu.Unlock()
				return
			}
			r.recordResult(s, res)
		}(s)
	}
	wg.Wait()
	return deferred
}

func (r *Runner) recordResult(s *model.Source, res *model.SourceResult) {
	if res.Error != "" {
		r.Log.Printf("source %s (%s) FAILED [%s]: %s", s.ID, s.Kind, res.Code, res.Error)
	}
	r.mu.Lock()
	r.results[s.ID] = res
	if res.Error != "" {
		s.State, s.Reason = model.StateFailed, res.Code
		r.Status.AddError(res.Code)
	} else {
		s.State = model.StateProtected
	}
	r.mu.Unlock()
}

var archiveBackoff = rclone.NextBackoff

func (r *Runner) backupSource(ctx context.Context, s *model.Source, base string, finalAttempt bool) (res *model.SourceResult, rateLimited bool) {
	res = &model.SourceResult{Source: *s}
	var sourceErr error
	fail := func(err error) *model.SourceResult {
		sourceErr = err
		res.Error, res.Code = err.Error(), classify(err)
		return res
	}
	rel := base + "/" + archiveDir(s.Kind) + "/" + s.ID + ".tar.gz"
	if stop := s.Meta["stop"]; stop != "" {
		// A running container can be shared by multiple volume jobs.
		r.quiesceMu.Lock()
		defer r.quiesceMu.Unlock()
		if len(r.journal.Stopped) != 0 {
			return fail(errors.New("an earlier container restart is still pending")), false
		}
		if err := r.gate.Wait(ctx); err != nil {
			return fail(err), false
		}
		cleanupCtx := context.WithoutCancel(ctx)
		defer func() {
			if err := r.restartStopped(cleanupCtx); err != nil {
				fail(errors.Join(sourceErr, err))
				rateLimited = false
			}
		}()
		if err := r.stopContainers(ctx, strings.Split(stop, ",")); err != nil {
			return fail(err), false
		}
	}
	err, limited := r.retryArchive(ctx, s.ID, rel, finalAttempt, func(actx context.Context) error {
		start := time.Now()
		p, err := r.prepare(actx, s)
		if err != nil {
			return err
		}
		defer p.cleanup()
		res.Archive, err = r.upload(actx, s, base, rel, p.prod, start)
		return err
	})
	if err != nil {
		return fail(err), limited
	}
	res.Source = *s
	r.Log.Printf("source %s (%s) archived: %d bytes", s.ID, s.Kind, res.Archive.Size)
	return res, false
}

// A local snapshot has no remote path to delete on failure.
func (r *Runner) retryArchive(ctx context.Context, id, rel string, finalAttempt bool, fn func(context.Context) error) (err error, rateLimited bool) {
	var lastErr error
	baseBackoff := time.Duration(r.Cfg.Timeouts.BackoffSeconds) * time.Second
	backoff := baseBackoff
	retries := r.Cfg.Timeouts.Retries
	if finalAttempt {
		retries = 0
	}
	for attempt := 0; attempt <= retries; attempt++ {
		if err := r.gate.Wait(ctx); err != nil {
			return err, false
		}
		if finalAttempt || attempt > 0 {
			if finalAttempt {
				r.Log.Printf("retrying deferred source %s", id)
			} else {
				r.Log.Printf("retry %d for %s after error: %v", attempt, id, lastErr)
			}
			r.mu.Lock()
			r.Status.AddRetry()
			r.mu.Unlock()
		}
		actx, cancel := context.WithTimeout(ctx, time.Duration(r.Cfg.Timeouts.ArchiveSeconds)*time.Second)
		err := fn(actx)
		cancel()
		if err == nil {
			return nil, false
		}
		lastErr = err
		// SQLite already spent its busy timeout. A failed verification is
		// retried with a new upload: VerifyRemote has repeated the read itself.
		stopRetrying := errors.Is(err, ErrLocalDisk) || errors.Is(err, ErrDatabaseLocked)
		rateLimited = !stopRetrying && rclone.IsRateLimited(err)
		if !stopRetrying && (rateLimited || attempt < retries) {
			backoff = archiveBackoff(baseBackoff, backoff, err)
		}
		if rateLimited {
			r.gate.Trip(backoff)
		}
		if rel != "" {
			_ = r.RC.DeleteFile(context.WithoutCancel(ctx), rel)
		}
		if stopRetrying {
			break
		}
		if !rateLimited && attempt < retries {
			if err := sysutil.Sleep(ctx, backoff); err != nil {
				return err, false
			}
		}
		backoff *= 2
	}
	return lastErr, rateLimited
}

func (r *Runner) upload(actx context.Context, s *model.Source, base, rel string, prod stream.Producer, t0 time.Time) (*model.ArchiveRecord, error) {
	if err := r.gate.Wait(actx); err != nil {
		return nil, err
	}
	res, err := stream.Upload(actx, r.RC, rel, r.Cfg.Compression, prod)
	if err != nil {
		return nil, err
	}
	dur := time.Since(t0)
	v0 := time.Now()
	var mode string
	if r.Cfg.VerifyUpload != config.VerifySize { // otherwise verifySizes checks the whole set
		if mode, err = r.Repo.VerifyRemote(actx, rel, res.Size, res.SHA256); err != nil {
			return nil, err
		}
	}
	vd := time.Since(v0)
	r.mu.Lock()
	r.verDur += vd
	if model.IsDatabase(s.Kind) || s.Kind == model.KindSQLite {
		r.dbDur += dur
	} else {
		r.fileDur += dur
	}
	r.rawSum += res.RawSize
	r.compSum += res.Size
	r.mu.Unlock()
	return &model.ArchiveRecord{SourceID: s.ID, Kind: s.Kind, Path: strings.TrimPrefix(rel, base+"/"), Size: res.Size, RawSize: res.RawSize,
		SHA256: res.SHA256, DurationMS: dur.Milliseconds(), Verified: mode != "", VerifyMode: mode, Warnings: res.Warnings, CompletedAt: time.Now().UTC()}, nil
}

// verifySizes is the verification of a run with verify_upload "size": rclone has compared the
// checksum of every upload, and a listing proves each archive exists in full.
// Check SQLite before excluding it from parents.
func (r *Runner) verifySizes(ctx context.Context, setID string, partial, sqliteOnly bool) {
	var pending []*model.SourceResult
	for _, res := range r.results {
		if res.Archive != nil && !res.Archive.Verified && (!sqliteOnly || res.Source.Kind == model.KindSQLite) {
			pending = append(pending, res)
		}
	}
	if len(pending) == 0 {
		return
	}
	start := time.Now()
	sizes, err := r.Repo.ArchiveSizes(ctx, setID, partial)
	r.verDur += time.Since(start)
	for _, res := range pending {
		a := res.Archive
		size, ok := sizes[repo.SetPathFor(setID, partial)+"/"+a.Path]
		var problem error
		switch {
		case err != nil:
			problem = fmt.Errorf("%w: %w", repo.ErrVerification, err)
		case !ok:
			problem = fmt.Errorf("%w: remote object missing", repo.ErrVerification)
		case size != a.Size:
			problem = fmt.Errorf("%w: size mismatch: remote %d, expected %d", repo.ErrVerification, size, a.Size)
		default:
			a.Verified, a.VerifyMode = true, "size"
			continue
		}
		res.Archive, res.Error, res.Code = nil, problem.Error(), classify(problem)
		r.Log.Printf("source %s (%s) FAILED [%s]: %s", a.SourceID, a.Kind, res.Code, res.Error)
		r.Status.AddError(res.Code)
		for _, s := range r.Inv.Sources {
			if s.ID == a.SourceID {
				s.State, s.Reason = model.StateFailed, res.Code
			}
		}
	}
}

// applySQLiteExcludes removes successfully backed-up SQLite files (and sidecars) from the
// archives of their parent project/volume. Failed SQLite backups stay in the parent archive.
func (r *Runner) applySQLiteExcludes(plan []*model.Source) {
	byID := map[string]*model.Source{}
	for _, s := range r.Inv.Sources {
		byID[s.ID] = s
	}
	for _, s := range plan {
		if s.Kind != model.KindSQLite || s.State != model.StateProtected {
			continue
		}
		if res := r.results[s.ID]; res == nil || res.Archive == nil || !res.Archive.Verified {
			continue
		}
		parent := byID[s.Meta["parent"]]
		if parent == nil {
			continue
		}
		// Other archives can contain the file too: the directory of a bind volume in a project.
		// A restore would put their raw copy in place first and then keep it.
		for _, p := range r.Inv.Sources {
			switch p.Kind {
			case model.KindProject, model.KindBind, model.KindVolume:
				if p == parent || strings.HasPrefix(s.Path, strings.TrimSuffix(p.Path, "/")+"/") {
					p.Excludes = append(p.Excludes, s.Path, s.Path+"-wal", s.Path+"-shm", s.Path+"-journal")
				}
			}
		}
		parent.Note("SQLite file " + filepath.Base(s.Path) + " stored separately (consistent online backup)")
	}
}

func (r *Runner) printDryRun(plan []*model.Source, base string) {
	r.printf("DRY RUN - nothing is written. Set directory: %s\n", base)
	r.printf("global excluded dir names: %s\n", strings.Join(r.Cfg.Exclude.Dirnames, ", "))
	for _, s := range plan {
		r.printf("\n[%s] %s  %s  (%s)\n", s.State, s.ID, s.Kind, s.Name)
		if s.Reason != "" {
			r.printf("    reason: %s\n", s.Reason)
		}
		if s.State == model.StateDetected {
			if bundleCandidate(s) {
				r.printf("    -> %s/sqlite/ (may share a SQLite archive)\n", base)
			} else {
				r.printf("    -> %s/%s/%s.tar.gz\n", base, archiveDir(s.Kind), s.ID)
			}
			for _, e := range s.Excludes {
				r.printf("    exclude: %s\n", e)
			}
		}
		for _, n := range s.Notes {
			r.printf("    note: %s\n", n)
		}
	}
}

// finishFailed records a failed run. A failure that happened before anything was written to the
// remote (and before any container was stopped) leaves nothing to recover: dropping the journal
// stops the next run from reporting a clean failure as PREVIOUS_RUN_INTERRUPTED.
func (r *Runner) finishFailed(start time.Time) {
	end := time.Now().UTC()
	if r.journalOwned && !r.markerWritten && len(r.journal.Stopped) == 0 {
		if err := os.Remove(r.statePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			r.Log.Printf("could not remove backup journal: %v", err)
		}
		r.journalOwned = false
		r.journal = runState{}
	}
	_ = r.Status.FinishBackup(status.RunInput{Start: start, End: end, Run: status.Run{Date: start.Format("2006-01-02"), StartedAt: start, FinishedAt: end, Verification: "skipped", DBTypes: map[string]int{}}})
}

// preflightErrorCode maps a fatal preflight check to its anonymous status code.
func preflightErrorCode(name string) string {
	switch name {
	case "local-disk":
		return status.ErrDiskSpace
	case "remote-capacity":
		return status.ErrRemoteFull
	}
	return status.ErrStorageUnavailable
}

func (r *Runner) finalize(ctx context.Context, start time.Time, setID, base string, plan []*model.Source, partial bool) (*Result, error) {
	interrupted := ctx.Err() != nil
	ctx = context.WithoutCancel(ctx) // documents are still written so the set is clearly marked incomplete
	r.verifySizes(ctx, setID, partial, false)
	// Dump-covered volumes/binds are only protected if every dump of that container succeeded.
	for _, s := range r.Inv.Sources {
		if s.Meta["covered"] == "dump" {
			for _, d := range r.Inv.Sources {
				if model.IsDatabase(d.Kind) && d.Container == s.Meta["covered_by"] && d.State == model.StateFailed {
					s.State, s.Reason = model.StateFailed, "native dump of "+d.Container+" failed"
				}
			}
		}
	}
	m := &model.Manifest{SchemaVersion: 1, FormatVersion: model.LegacyFormat, GokupperVersion: r.Version, SetID: setID, OS: "linux", Arch: runtime.GOARCH, CreatedAt: start,
		Partial: partial, Compression: r.Cfg.Compression, DockerVersion: r.Inv.DockerVersion, RequiredTools: r.requiredTools(plan)}
	m.Hostname, _ = os.Hostname()
	if cb, err := json.Marshal(r.Cfg); err == nil {
		m.ConfigSHA256 = repo.Sum(cb)
	}
	cs := repo.Checksums{Files: map[string]repo.FileSum{}}
	var total int64
	var archives, failed, okSrc int
	complete := !interrupted
	sorted := append([]*model.Source{}, plan...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].RestoreRank < sorted[j].RestoreRank })
	dbTypes := map[string]int{}
	for _, s := range sorted {
		res := r.results[s.ID]
		if res == nil {
			res = &model.SourceResult{}
		}
		res.Source = *s
		if s.Required() {
			complete = false
			if res.Error == "" && s.State != model.StateProtected {
				res.Code = map[string]string{model.StateRequiresConfig: status.ErrConfigRequired}[s.State]
				res.Error = s.Reason
			}
			failed++
			if r.results[s.ID] == nil && res.Code != "" {
				r.Status.AddError(res.Code)
			}
		}
		if s.State == model.StateUnsupported {
			r.Status.AddError(status.ErrUnsupportedSource)
		}
		if res.Archive != nil {
			okSrc++
			if res.Archive.Member != nil {
				m.FormatVersion = model.BundleFormat
			}
			if _, seen := cs.Files[res.Archive.Path]; !seen {
				archives++
				total += res.Archive.Size
			}
			cs.Files[res.Archive.Path] = repo.FileSum{SHA256: res.Archive.SHA256, Size: res.Archive.Size}
		}
		if s.DBType != "" && s.DBName != "_globals" && res.Archive != nil {
			dbTypes[s.DBType]++
		}
		m.Results = append(m.Results, *res)
		m.RestoreOrder = append(m.RestoreOrder, s.ID)
	}
	m.Consistency = append(m.Consistency, r.Inv.Notes...)
	m.Complete, m.FinishedAt = complete, time.Now().UTC()
	mb := mustJSON(m)
	cs.ManifestSHA256 = repo.Sum(mb)
	kb := mustJSON(cs)
	commitErr := error(nil)
	put := func(name string, b []byte) {
		if commitErr == nil {
			commitErr = r.RC.PutBytes(ctx, base+"/"+name, b)
		}
	}
	put(repo.ManifestName, mb)
	put(repo.ChecksumName, kb)
	if commitErr == nil && complete {
		// Re-read what we wrote before declaring the set complete.
		for name, want := range map[string][]byte{repo.ManifestName: mb, repo.ChecksumName: kb} {
			if got, err := r.RC.GetBytes(ctx, base+"/"+name); err != nil || repo.Sum(got) != repo.Sum(want) {
				commitErr = fmt.Errorf("%w: %s mismatch after upload", repo.ErrVerification, name)
			}
		}
	}
	if commitErr == nil && complete {
		put(repo.CompleteName, mustJSON(model.Complete{SetID: setID, CompletedAt: time.Now().UTC(), ManifestSHA256: repo.Sum(mb), ChecksumsSHA: repo.Sum(kb), ArchiveCount: archives, TotalSize: total}))
		if commitErr == nil && !partial {
			if _, _, err := r.Repo.LoadManifest(ctx, setID); err != nil {
				commitErr = fmt.Errorf("%w: cannot validate completed set: %w", repo.ErrVerification, err)
			} else {
				commitErr = r.RC.PutBytes(ctx, repo.LatestName, mustJSON(model.Latest{SetID: setID, UpdatedAt: time.Now().UTC()}))
			}
		}
	}
	if commitErr != nil {
		complete = false
		r.Status.AddError(classify(commitErr))
		r.Log.Printf("commit failed: %v", commitErr)
	}
	if !partial {
		// The set itself is unaffected, so a retention failure never changes the run's result.
		// It is reported separately because old sets then pile up until the remote is full.
		var err error
		if complete {
			_, err = r.Repo.ApplyRetention(ctx, r.Cfg.Retention, false, r.Log.Printf)
		} else {
			_, err = r.Repo.PruneIncomplete(ctx, r.Cfg.Retention, false, r.Log.Printf)
		}
		if err != nil {
			r.Log.Printf("WARNING: retention failed, old sets were not pruned [%s]: %v", status.ErrRetentionFailed, err)
		}
		r.Status.RecordRetention(err == nil)
	}
	r.reportStatus(ctx, start, complete, partial, m, total, archives, okSrc, failed, dbTypes)
	r.Log.Printf("backup set %s finished: complete=%v archives=%d failed=%d", setID, complete, archives, failed)
	return &Result{SetID: setID, Complete: complete, Partial: partial, Manifest: m}, commitErr
}

func (r *Runner) requiredTools(plan []*model.Source) []string {
	t := map[string]bool{"tar": true, "gzip": true, "rclone": true}
	for _, s := range plan {
		switch {
		case s.Kind == model.KindSQLite:
			t["sqlite3"] = true
		case s.Kind == model.KindVolume || s.Kind == model.KindImage || s.Container != "":
			t["docker"] = true
		}
	}
	return slices.Sorted(maps.Keys(t))
}
