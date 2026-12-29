package backup

import (
	"context"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"gokupper/internal/dbs"
	"gokupper/internal/model"
	"gokupper/internal/repo"
	"gokupper/internal/status"
	"gokupper/internal/sysutil"
)

func tvSec(t syscall.Timeval) float64 { return float64(t.Sec) + float64(t.Usec)/1e6 }

// CPUSeconds returns own and children (helper) CPU seconds.
func CPUSeconds() (self, helpers float64, helperMaxRSSKB int64) {
	var a, b syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &a)
	_ = syscall.Getrusage(syscall.RUSAGE_CHILDREN, &b)
	return tvSec(a.Utime) + tvSec(a.Stime), tvSec(b.Utime) + tvSec(b.Stime), int64(b.Maxrss)
}

// NextScheduled asks systemd for the next timer elapse; nil if unknown. The call is bounded so a
// wedged D-Bus or systemctl can never hang a backup run.
func NextScheduled() *time.Time {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "show", "gokupper.timer", "-p", "NextElapseUSecRealtime", "--value").Output()
	if err != nil {
		return nil
	}
	s := strings.TrimSpace(string(out))
	if s == "" || s == "n/a" {
		return nil
	}
	t, err := time.Parse("Mon 2006-01-02 15:04:05 MST", s)
	if err != nil {
		return nil
	}
	return &t
}

func (r *Runner) reportStatus(ctx context.Context, start time.Time, complete, partial bool, m *model.Manifest, total int64, archives, ok, failed int, dbTypes map[string]int) {
	end := time.Now().UTC()
	inv := r.Inv
	cnt := status.Discovery{}
	var running, stopped, binds int
	for _, c := range inv.Containers {
		if c.Running {
			running++
		} else {
			stopped++
		}
		for _, mt := range c.Mounts {
			if mt.Type == "bind" {
				binds++
			}
		}
	}
	cnt.Containers, cnt.ContainersRunning, cnt.ContainersStopped = status.PInt(len(inv.Containers)), status.PInt(running), status.PInt(stopped)
	cnt.Volumes, cnt.BindMounts = status.PInt(len(inv.Volumes)), status.PInt(binds)
	var pgI, moI, myI, reI, pgD, moD int
	for _, in := range inv.Instances {
		switch in.Kind {
		case dbs.Postgres:
			pgI++
			pgD += len(in.DBs)
		case dbs.Mongo:
			moI++
			moD += len(in.DBs)
		case dbs.MySQL, dbs.MariaDB:
			myI++
		default:
			reI++
		}
	}
	cnt.PostgresInstances, cnt.PostgresDatabases, cnt.MongoInstances, cnt.MongoDatabases = status.PInt(pgI), status.PInt(pgD), status.PInt(moI), status.PInt(moD)
	cnt.MySQLInstances, cnt.RedisInstances = status.PInt(myI), status.PInt(reI)
	var sqD, sqB, proj, prot, excl, unsup, fail int
	for _, s := range inv.Sources {
		switch s.Kind {
		case model.KindSQLite:
			if s.State != model.StateUnsupported {
				sqD++
			}
		case model.KindProject:
			proj++
		}
	}
	// Discovery covers the host. Only sources selected for this run have
	// outcomes: an unselected database in a partial backup did not fail.
	for _, result := range m.Results {
		s := result.Source
		switch s.State {
		case model.StateProtected:
			prot++
			if s.Kind == model.KindSQLite {
				sqB++
			}
		case model.StateExcluded:
			excl++
		case model.StateUnsupported:
			unsup++
		case model.StateFailed, model.StateRequiresConfig, model.StateDetected:
			fail++
		}
	}
	cnt.SQLiteDetected, cnt.SQLiteBackedUp, cnt.Projects = status.PInt(sqD), status.PInt(sqB), status.PInt(proj)
	cnt.SourcesProtected, cnt.SourcesExcluded, cnt.SourcesUnsupported, cnt.SourcesFailed, cnt.SourcesSucceeded = status.PInt(prot), status.PInt(excl), status.PInt(unsup), status.PInt(fail), status.PInt(ok)
	if den := prot + unsup + fail; den > 0 {
		cnt.CoveragePercent = status.PFloat(float64(prot) * 100 / float64(den))
	}
	dur := end.Sub(start).Seconds()
	self, help, hmax := CPUSeconds()
	perf := status.Performance{DurationSec: &dur, SelfCPUSeconds: &self, HelperCPUSeconds: &help, HelperMaxRSSKB: &hmax}
	if rss := sysutil.PeakRSSKB(); rss > 0 {
		perf.SelfPeakRSSKB = &rss
	}
	r.mu.Lock()
	raw, comp := r.rawSum, r.compSum
	d1, d2, d3 := r.dbDur.Seconds(), r.fileDur.Seconds(), r.verDur.Seconds()
	r.mu.Unlock()
	if comp > 0 {
		perf.RawBytes, perf.CompressedBytes, perf.TransferredBytes = &raw, &comp, &comp
		if raw > 0 {
			perf.CompressionRatio = status.PFloat(float64(comp) / float64(raw))
		}
		if dur > 0 {
			perf.AvgThroughputBps = status.PFloat(float64(comp) / dur)
		}
	}
	perf.DBDurationSec, perf.FileDurationSec, perf.VerifyDurationSec = &d1, &d2, &d3
	// Verification only failed when a verification error was actually recorded: an incomplete run
	// caused by a failed source archived whatever it could verify.
	ver := "verified"
	switch {
	case complete:
	case r.Status.S.General.ErrorCodes[status.ErrVerificationFailed] > 0:
		ver = "failed"
	case archives == 0:
		ver = "skipped"
	default:
		ver = "partial"
	}
	run := status.Run{Date: start.Format("2006-01-02"), StartedAt: start, FinishedAt: end, Success: complete, Complete: complete && !partial, TotalBytes: total,
		Archives: archives, SourcesOK: ok, SourcesFailed: failed, DurationSec: dur, Verification: ver, DBTypes: dbTypes}
	r.fillStorage(ctx, total)
	_ = r.Status.FinishBackup(status.RunInput{Start: start, End: end, Complete: complete, Partial: partial, Counts: cnt, Run: run, Perf: perf,
		TmpPeak: r.Tmp.Peak(), NextScheduled: NextScheduled()})
}

// fillStorage measures repository and remote capacity (unknown values stay null). total is the
// size of the set that was just finished: FinishBackup appends its run only after this returns,
// so reading the last recorded run would report the previous set one run behind (P2).
func (r *Runner) fillStorage(ctx context.Context, total int64) {
	st := &r.Status.S.Storage
	now := time.Now().UTC()
	st.RemoteReachable = status.PBool(true)
	if ab, err := r.RC.About(ctx); err == nil && ab != nil {
		st.RemoteTotalBytes, st.RemoteUsedBytes, st.RemoteFreeBytes = ab.Total, ab.Used, ab.Free
		st.RemoteUsedPercent = nil
		if ab.Total != nil && ab.Used != nil && *ab.Total > 0 {
			st.RemoteUsedPercent = status.PFloat(float64(*ab.Used) * 100 / float64(*ab.Total))
		}
		st.CapacityMeasuredAt = &now
	} else {
		st.RemoteTotalBytes, st.RemoteUsedBytes, st.RemoteFreeBytes, st.RemoteUsedPercent, st.CapacityMeasuredAt = nil, nil, nil, nil, nil
		if err != nil {
			st.RemoteReachable = status.PBool(false)
		}
	}
	// Gokupper's own footprint, never the whole remote.
	if ents, err := r.RC.List(ctx, "", true); err == nil {
		var bytes int64
		arch := 0
		for path, size := range repo.Sizes(ents) {
			bytes += size
			if strings.HasSuffix(path, ".tar.gz") && strings.HasPrefix(path, repo.SetsDir+"/") {
				arch++
			}
		}
		st.GokupperBytes, st.ArchivesTotal = &bytes, &arch
		sets := repo.SetsIn(ents, false)
		total, comp := len(sets), 0
		var oldest, newest *time.Time
		for _, s := range sets {
			if s.Marker && s.Complete {
				comp++
				t := s.Time
				if oldest == nil {
					oldest = &t
				}
				newest = &t
			}
		}
		st.SetsTotal, st.SetsComplete, st.SetsIncomplete = &total, &comp, status.PInt(total-comp)
		st.OldestBackupAt, st.NewestBackupAt = oldest, newest
	}
	if free, err := sysutil.FreeBytes(r.Tmp.Dir); err == nil {
		st.LocalFreeBytes = status.PInt64(int64(free))
	}
	st.LastSetBytes = status.PInt64(total)
}
