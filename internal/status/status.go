// Package status writes /opt/gokupper/status.json. It only contains explicitly allowed,
// non-sensitive numeric and categorical fields: there is no free-form string field.
package status

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"gokupper/internal/sysutil"
)

// SchemaVersion 2 split last_verify_at from last_restore_test_at, which `verify` used to write.
const SchemaVersion = 2

// Anonymous error codes (never raw messages).
const (
	ErrStorageUnavailable  = "STORAGE_UNAVAILABLE"
	ErrAuthFailed          = "AUTH_FAILED"
	ErrBackupFailed        = "BACKUP_FAILED"
	ErrUnsupportedSource   = "UNSUPPORTED_SOURCE"
	ErrVerificationFailed  = "VERIFICATION_FAILED"
	ErrConfigRequired      = "CONFIGURATION_REQUIRED"
	ErrDiskSpace           = "INSUFFICIENT_DISK_SPACE"
	ErrRemoteFull          = "REMOTE_STORAGE_FULL"
	ErrRestoreFailed       = "RESTORE_FAILED"
	ErrInterruptedPrevious = "PREVIOUS_RUN_INTERRUPTED"
	ErrDatabaseLocked      = "DATABASE_LOCKED"
	ErrRetentionFailed     = "RETENTION_FAILED"
	ErrUnknown             = "UNKNOWN"
)

var validCodes = map[string]bool{ErrStorageUnavailable: true, ErrAuthFailed: true, ErrBackupFailed: true, ErrUnsupportedSource: true,
	ErrVerificationFailed: true, ErrConfigRequired: true, ErrDiskSpace: true, ErrRemoteFull: true, ErrRestoreFailed: true,
	ErrInterruptedPrevious: true, ErrDatabaseLocked: true, ErrRetentionFailed: true, ErrUnknown: true}

type General struct {
	GokupperVersion       string         `json:"gokupper_version"`
	SchemaVersion         int            `json:"schema_version"`
	UpdatedAt             time.Time      `json:"updated_at"`
	State                 string         `json:"state"` // idle | running
	LastRunStartedAt      *time.Time     `json:"last_run_started_at"`
	LastRunFinishedAt     *time.Time     `json:"last_run_finished_at"`
	LastSuccessAt         *time.Time     `json:"last_success_at"`
	LastCompleteBackupAt  *time.Time     `json:"last_complete_backup_at"`
	NextScheduledAt       *time.Time     `json:"next_scheduled_at"`
	LastRunDurationSec    *float64       `json:"last_run_duration_seconds"`
	LastResult            *string        `json:"last_result"` // success | incomplete | failed | running
	LastSuccessAgeSeconds *int64         `json:"last_success_age_seconds"`
	RetentionOK           *bool          `json:"retention_ok"`         // last retention run; null until one happened
	LastVerifyAt          *time.Time     `json:"last_verify_at"`       // last successful full `verify`
	LastRestoreAt         *time.Time     `json:"last_restore_at"`      // last finished restore, whatever its result
	LastRestoreResult     *string        `json:"last_restore_result"`  // success | incomplete | failed
	LastRestoreTestAt     *time.Time     `json:"last_restore_test_at"` // last successful restore --root of a whole set
	ErrorCount            int            `json:"error_count"`
	RetryCount            int            `json:"retry_count"`
	ErrorCodes            map[string]int `json:"error_codes"`
}

type Discovery struct {
	Containers         *int     `json:"containers"`
	ContainersRunning  *int     `json:"containers_running"`
	ContainersStopped  *int     `json:"containers_stopped"`
	Volumes            *int     `json:"volumes"`
	BindMounts         *int     `json:"bind_mounts"`
	PostgresInstances  *int     `json:"postgresql_instances"`
	PostgresDatabases  *int     `json:"postgresql_databases"`
	MongoInstances     *int     `json:"mongodb_instances"`
	MongoDatabases     *int     `json:"mongodb_databases"`
	MySQLInstances     *int     `json:"mysql_mariadb_instances"`
	RedisInstances     *int     `json:"redis_valkey_instances"`
	SQLiteDetected     *int     `json:"sqlite_detected"`
	SQLiteBackedUp     *int     `json:"sqlite_backed_up"`
	Projects           *int     `json:"projects"`
	SourcesProtected   *int     `json:"sources_protected"`
	SourcesExcluded    *int     `json:"sources_excluded"`
	SourcesUnsupported *int     `json:"sources_unsupported"`
	SourcesFailed      *int     `json:"sources_failed"`
	SourcesSucceeded   *int     `json:"sources_succeeded"`
	CoveragePercent    *float64 `json:"coverage_percent"`
}

type Storage struct {
	RemoteTotalBytes   *int64     `json:"remote_total_bytes"`
	RemoteUsedBytes    *int64     `json:"remote_used_bytes"`
	RemoteFreeBytes    *int64     `json:"remote_free_bytes"`
	RemoteUsedPercent  *float64   `json:"remote_used_percent"`
	GokupperBytes      *int64     `json:"gokupper_total_bytes"`
	SetsTotal          *int       `json:"sets_total"`
	SetsComplete       *int       `json:"sets_complete"`
	SetsIncomplete     *int       `json:"sets_incomplete"`
	ArchivesTotal      *int       `json:"archives_total"`
	OldestBackupAt     *time.Time `json:"oldest_backup_at"`
	NewestBackupAt     *time.Time `json:"newest_backup_at"`
	LastSetBytes       *int64     `json:"last_set_bytes"`
	LocalFreeBytes     *int64     `json:"local_free_bytes"`
	TmpPeakBytes       *int64     `json:"tmp_peak_bytes"`
	RemoteReachable    *bool      `json:"remote_reachable"`
	CapacityMeasuredAt *time.Time `json:"capacity_measured_at"`
}

type Performance struct {
	RawBytes          *int64   `json:"uncompressed_bytes"`
	CompressedBytes   *int64   `json:"compressed_bytes"`
	CompressionRatio  *float64 `json:"compression_ratio"`
	AvgThroughputBps  *float64 `json:"avg_throughput_bytes_per_second"`
	TransferredBytes  *int64   `json:"transferred_bytes"`
	DurationSec       *float64 `json:"duration_seconds"`
	DBDurationSec     *float64 `json:"database_backup_seconds"`
	FileDurationSec   *float64 `json:"file_backup_seconds"`
	VerifyDurationSec *float64 `json:"verification_seconds"`
	SelfPeakRSSKB     *int64   `json:"gokupper_peak_rss_kb"`
	HelperMaxRSSKB    *int64   `json:"helper_largest_peak_rss_kb"` // largest single helper process; helper total is not measurable
	SelfCPUSeconds    *float64 `json:"gokupper_cpu_seconds"`
	HelperCPUSeconds  *float64 `json:"helper_cpu_seconds"`
}

type Run struct {
	Date          string         `json:"date"`
	StartedAt     time.Time      `json:"started_at"`
	FinishedAt    time.Time      `json:"finished_at"`
	Success       bool           `json:"success"`
	Complete      bool           `json:"complete"`
	TotalBytes    int64          `json:"total_bytes"`
	Archives      int            `json:"archives"`
	SourcesOK     int            `json:"sources_ok"`
	SourcesFailed int            `json:"sources_failed"`
	DurationSec   float64        `json:"duration_seconds"`
	Verification  string         `json:"verification"` // verified | failed | skipped
	DBTypes       map[string]int `json:"database_types"`
}

// Status is the whole file.
type Status struct {
	General     General     `json:"general"`
	Discovery   Discovery   `json:"discovery"`
	Storage     Storage     `json:"storage"`
	Performance Performance `json:"performance"`
	Runs        []Run       `json:"recent_runs"`
}

// Tracker updates and atomically saves the file.
type Tracker struct {
	Path    string
	Version string
	History int
	S       Status
}

// Load reads the existing file (history survives across runs) or starts fresh.
func Load(path, version string, history int) *Tracker {
	t := &Tracker{Path: path, Version: version, History: history}
	t.S, _ = read(path)
	if history < 1 {
		t.History = 20
	}
	return t
}

// read parses the file; ok is false when there is none (or it is unreadable) and s is empty.
func read(path string) (s Status, ok bool) {
	if b, err := os.ReadFile(path); err == nil {
		ok = json.Unmarshal(b, &s) == nil
	}
	g := &s.General
	if g.ErrorCodes == nil {
		g.ErrorCodes = map[string]int{}
	}
	if g.SchemaVersion < 2 && g.LastRestoreTestAt != nil {
		g.LastVerifyAt, g.LastRestoreTestAt = g.LastRestoreTestAt, nil
	}
	return s, ok
}

// lockTimeout bounds the wait for another process that is writing status.json, which only
// takes milliseconds.
const lockTimeout = 10 * time.Second

// lock serializes read-modify-write cycles on status.json. gokupper.lock cannot do that: a
// backup holds it for hours, and `verify` may finish in the meantime.
func (t *Tracker) lock() (*sysutil.Lock, error) {
	return sysutil.AcquireLockWait(filepath.Join(filepath.Dir(t.Path), "state", "status.lock"), lockTimeout)
}

// Save writes the state of a backup run. Fields that other commands own are taken from the
// file, because they may have changed since this tracker was loaded.
func (t *Tracker) Save() error {
	l, err := t.lock()
	if err != nil {
		return err
	}
	defer l.Release()
	if disk, ok := read(t.Path); ok {
		g, d := &t.S.General, disk.General
		g.LastVerifyAt = d.LastVerifyAt
		g.LastRestoreAt, g.LastRestoreResult, g.LastRestoreTestAt = d.LastRestoreAt, d.LastRestoreResult, d.LastRestoreTestAt
	}
	return t.write()
}

// update applies fn to the current file contents, not to what was loaded at startup.
func (t *Tracker) update(fn func(*General)) error {
	l, err := t.lock()
	if err != nil {
		return err
	}
	defer l.Release()
	t.S, _ = read(t.Path)
	fn(&t.S.General)
	return t.write()
}

func (t *Tracker) write() error {
	t.S.General.GokupperVersion = t.Version
	t.S.General.SchemaVersion = SchemaVersion
	t.S.General.UpdatedAt = time.Now().UTC()
	if t.S.General.LastSuccessAt != nil {
		age := int64(time.Since(*t.S.General.LastSuccessAt).Seconds())
		t.S.General.LastSuccessAgeSeconds = &age
	}
	b, err := json.MarshalIndent(&t.S, "", "  ")
	if err != nil {
		return err
	}
	return sysutil.WriteFileAtomic(t.Path, append(b, '\n'), 0o644)
}

// Begin marks a run as started.
func (t *Tracker) Begin(now time.Time) {
	t.S.General.State = "running"
	t.S.General.LastRunStartedAt = &now
	t.S.General.LastRunFinishedAt = nil
	r := "running"
	t.S.General.LastResult = &r
	t.S.General.ErrorCount, t.S.General.RetryCount = 0, 0
	t.S.General.ErrorCodes = map[string]int{}
	_ = t.Save()
}

// AddError records an anonymous error code.
func (t *Tracker) AddError(code string) {
	if !validCodes[code] {
		code = ErrUnknown
	}
	t.S.General.ErrorCount++
	t.S.General.ErrorCodes[code]++
}

func (t *Tracker) AddRetry() { t.S.General.RetryCount++ }

// RunInput is everything a finished backup run reports (anonymous numbers only).
type RunInput struct {
	Start, End    time.Time
	Complete      bool
	Partial       bool
	Counts        Discovery
	Run           Run
	Perf          Performance
	TmpPeak       int64
	NextScheduled *time.Time
}

// FinishBackup records the result.
func (t *Tracker) FinishBackup(in RunInput) error {
	g := &t.S.General
	g.State = "idle"
	st, en := in.Start, in.End
	g.LastRunStartedAt, g.LastRunFinishedAt = &st, &en
	d := en.Sub(st).Seconds()
	g.LastRunDurationSec = &d
	res := "failed"
	switch {
	case in.Complete:
		res = "success"
	case in.Run.Archives > 0:
		res = "incomplete"
	}
	g.LastResult = &res
	if in.Complete {
		g.LastSuccessAt = &en
	}
	if in.Complete && !in.Partial {
		g.LastCompleteBackupAt = &en
	}
	g.NextScheduledAt = in.NextScheduled
	t.S.Discovery = in.Counts
	t.S.Performance = in.Perf
	tp := in.TmpPeak
	t.S.Storage.TmpPeakBytes = &tp
	t.S.Runs = append(t.S.Runs, in.Run)
	if len(t.S.Runs) > t.History {
		t.S.Runs = t.S.Runs[len(t.S.Runs)-t.History:]
	}
	return t.Save()
}

// SetRestore records a finished restore. rehearsal marks the files of a whole set restored
// under --root.
func (t *Tracker) SetRestore(now time.Time, ok, rehearsal bool) error {
	res := "failed"
	if ok {
		res = "success"
	}
	return t.setRestore(now, res, ok && rehearsal)
}

// SetRestoreIncomplete records a restore without errors that could not bring back everything,
// because the set has no archive of some sources.
func (t *Tracker) SetRestoreIncomplete(now time.Time, rehearsal bool) error {
	return t.setRestore(now, "incomplete", rehearsal)
}

func (t *Tracker) setRestore(now time.Time, result string, tested bool) error {
	return t.update(func(g *General) {
		g.LastRestoreAt, g.LastRestoreResult = &now, &result
		if tested {
			g.LastRestoreTestAt = &now
		}
	})
}

// SetVerify records a successful full verification.
func (t *Tracker) SetVerify(now time.Time) error {
	return t.update(func(g *General) { g.LastVerifyAt = &now })
}

// RecordRetention notes the outcome of a retention run. The caller saves.
func (t *Tracker) RecordRetention(ok bool) {
	g := &t.S.General
	g.RetentionOK = &ok
	if !ok {
		t.AddError(ErrRetentionFailed)
	}
}

// SetRetention is RecordRetention for the standalone command. The error counters otherwise
// describe the last backup run, so a code from an earlier attempt is replaced, not added to.
func (t *Tracker) SetRetention(ok bool) error {
	return t.update(func(g *General) {
		g.ErrorCount -= g.ErrorCodes[ErrRetentionFailed]
		delete(g.ErrorCodes, ErrRetentionFailed)
		t.RecordRetention(ok)
	})
}

// P helpers for pointer fields.
func PInt(v int) *int           { return &v }
func PInt64(v int64) *int64     { return &v }
func PFloat(v float64) *float64 { return &v }
func PBool(v bool) *bool        { return &v }
