package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gokupper/internal/rclone"
	"gokupper/internal/repo"
	"gokupper/internal/status"
	"gokupper/internal/sysutil"
)

type runState struct {
	PID     int       `json:"pid"`
	SetID   string    `json:"set_id"`
	Base    string    `json:"base"`
	Started time.Time `json:"started"`
	// Entries are containers observed running that may have been stopped by this run.
	// New entries are immutable Docker IDs. Older journals can contain names.
	Stopped []string `json:"stopped_containers,omitempty"`
	// Attempts counts restart attempts that may still succeed; it bounds retrying forever.
	Attempts int `json:"attempts,omitempty"`
}

func (r *Runner) statePath() string { return filepath.Join(r.Home, "state", "run.json") }

func (r *Runner) saveState(st runState) error {
	if err := sysutil.WriteFileAtomic(r.statePath(), mustJSON(st), 0o600); err != nil {
		return fmt.Errorf("write backup journal: %w", err)
	}
	r.journal = st
	return nil
}

// RecoverInterrupted retries any outstanding container restarts and cleans up
// the interrupted run. A newer run can start once recovery succeeds.
func (r *Runner) RecoverInterrupted(ctx context.Context) error {
	b, err := os.ReadFile(r.statePath())
	if errors.Is(err, os.ErrNotExist) {
		r.journal = runState{}
		return nil
	}
	if err != nil {
		return fmt.Errorf("read backup journal: %w", err)
	}
	var st runState
	if err := json.Unmarshal(b, &st); err != nil {
		return fmt.Errorf("decode backup journal: %w", err)
	}
	r.journal = st
	r.Log.Printf("previous run (set %s) did not finish; recovering", st.SetID)
	r.Status.AddError(status.ErrInterruptedPrevious)
	if err := r.restartStopped(ctx); err != nil {
		return err
	}
	if st.Base != "" {
		if err := r.cleanInterruptedSet(ctx, st); err != nil {
			return err
		}
	}
	r.Log.Printf("cleaned %d stale temp entries", r.Tmp.CleanStale())
	if err := os.Remove(r.statePath()); err != nil {
		return fmt.Errorf("remove recovered backup journal: %w", err)
	}
	return nil
}

func (r *Runner) cleanInterruptedSet(ctx context.Context, st runState) error {
	validPath := st.Base == repo.SetPathFor(st.SetID, false) || st.Base == repo.SetPathFor(st.SetID, true)
	if _, ok := repo.ParseSetID(st.SetID); !ok || !validPath {
		return fmt.Errorf("invalid set in backup journal: %q", st.SetID)
	}
	data, err := r.RC.GetBytes(ctx, st.Base+"/"+repo.MarkerName)
	if errors.Is(err, rclone.ErrNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read interrupted set marker: %w", err)
	}
	var marker repo.Marker
	if err := json.Unmarshal(data, &marker); err != nil || marker.SetID != st.SetID || !strings.HasPrefix(marker.Tool, "gokupper ") {
		return fmt.Errorf("invalid marker for interrupted set %s", st.SetID)
	}
	_, err = r.RC.GetBytes(ctx, st.Base+"/"+repo.CompleteName)
	if err == nil {
		return nil
	}
	if !errors.Is(err, rclone.ErrNotFound) {
		return fmt.Errorf("check interrupted set completion: %w", err)
	}
	if err := r.RC.Purge(ctx, st.Base); err != nil && !errors.Is(err, rclone.ErrNotFound) {
		return fmt.Errorf("remove interrupted set: %w", err)
	}
	r.Log.Printf("removed incomplete remote set %s", st.Base)
	return nil
}

func (r *Runner) stopContainers(ctx context.Context, names []string) error {
	for _, name := range names {
		out, err := r.D.Run(ctx, "inspect", "--format", "{{.Id}} {{.State.Running}}", name)
		if err != nil {
			return fmt.Errorf("inspect container %s before stopping: %w", name, err)
		}
		fields := strings.Fields(string(out))
		if len(fields) != 2 || (fields[1] != "true" && fields[1] != "false") {
			return fmt.Errorf("cannot determine whether container %s is running", name)
		}
		id, running := fields[0], fields[1] == "true"
		if !running || slices.Contains(r.journal.Stopped, id) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		st := r.journal
		st.Stopped = append(slices.Clone(st.Stopped), id)
		if err := r.saveState(st); err != nil {
			return err
		}
		// Wait for the stop request before restarting, even if the run is cancelled.
		if _, err := r.D.Run(context.WithoutCancel(ctx), "stop", id); err != nil {
			return fmt.Errorf("stop container %s: %w", name, err)
		}
	}
	return nil
}

// restartStopped starts every container the interrupted run stopped. A container that cannot make
// progress is handled without deadlocking the next run forever:
//   - "no such container" / "already running": the entry is dropped, the container needs nothing;
//   - a genuine transient failure keeps the entry and blocks the next run, up to the retry limit;
//   - past the retry limit the entry is dropped with a MANUAL ACTION warning.
func (r *Runner) restartStopped(ctx context.Context) error {
	var pending []string
	var failures []error
	attempts := r.journal.Attempts
	limit := r.restartAttemptLimit()
	for _, id := range r.journal.Stopped {
		if _, err := r.D.Run(ctx, "start", id); err != nil {
			msg := err.Error()
			if restartOutcome(msg) != restartTransient {
				// The container was removed (docker rm) or is already up: nothing to restart, and
				// keeping this entry would block every future backup.
				r.Log.Printf("container %s no longer exists or is already running; dropping from recovery journal (%s)", id, firstLine(msg))
				continue
			}
			attempts++
			if attempts > limit {
				r.Log.Printf("MANUAL ACTION REQUIRED: container %s was stopped by an interrupted backup and cannot be restarted (attempt %d); dropping it from the recovery journal so backups can run again. Start it manually with `docker start %s` and check `docker logs %s` (%s)",
					id, attempts, id, id, firstLine(msg))
				continue
			}
			pending = append(pending, id)
			failures = append(failures, fmt.Errorf("restart container %s: %w", id, err))
		} else {
			r.Log.Printf("restarted container %s", id)
		}
	}
	if len(pending) != len(r.journal.Stopped) || attempts != r.journal.Attempts {
		st := r.journal
		st.Stopped = pending
		st.Attempts = attempts
		if err := r.saveState(st); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// restartAttemptLimit bounds transient restart retries. With retries configured it follows the
// configured retry count, otherwise the third failure escalates to a manual action.
func (r *Runner) restartAttemptLimit() int {
	if r.Cfg == nil {
		return 3
	}
	if r.Cfg.Timeouts.Retries > 0 {
		return r.Cfg.Timeouts.Retries + 1
	}
	return 3
}

type restartVerdict int

const (
	restartTransient restartVerdict = iota
	restartUnneeded
)

// restartOutcome classifies a `docker start` failure from its message.
func restartOutcome(msg string) restartVerdict {
	m := strings.ToLower(msg)
	for _, s := range []string{"no such container", "no such object", "not found"} {
		if strings.Contains(m, s) {
			return restartUnneeded
		}
	}
	for _, s := range []string{"already started", "is already running", "already running"} {
		if strings.Contains(m, s) {
			return restartUnneeded
		}
	}
	return restartTransient
}

// firstLine keeps log lines readable when a helper command prints a long stderr.
func firstLine(s string) string {
	s = strings.TrimSpace(strings.SplitN(strings.TrimSpace(s), "\n", 2)[0])
	if s == "" {
		return "no output"
	}
	return s
}
