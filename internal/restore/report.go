package restore

import (
	"archive/tar"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gokupper/internal/model"
	"gokupper/internal/sysutil"
)

// ReportName is the file below <home>/state that describes the last restore. Unlike status.json it
// names sources and paths, so only the owner can read it.
const ReportName = "last-restore.json"

// IncompleteError reports a restore in which nothing failed, but the set has no archive of some of
// the sources that were asked for.
type IncompleteError struct {
	SetID   string
	Missing int
}

func (e *IncompleteError) Error() string {
	return fmt.Sprintf("restored everything set %s holds, but it has no archive of %d source(s); see NOT RESTORED above", e.SetID, e.Missing)
}

// sourceGap is a source of the set whose data is not on this host after the restore.
type sourceGap struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

func gapOf(s model.Source, reason string) sourceGap {
	return sourceGap{ID: s.ID, Kind: s.Kind, Name: s.Name, Reason: reason}
}

func (g sourceGap) String() string {
	return fmt.Sprintf("%s %s (%s): %s", g.Kind, g.Name, g.ID, g.Reason)
}

const maxListedFiles = 20

// fileList is a list of files that stays readable, and small in the journal, for any number of them.
type fileList struct {
	Count    int      `json:"count"`
	Examples []string `json:"examples"` // at most maxListedFiles paths
}

func (k *fileList) add(path string) {
	k.Count++
	if len(k.Examples) < maxListedFiles {
		k.Examples = append(k.Examples, path)
	}
}

// restoreReport is ReportName.
type restoreReport struct {
	SetID            string              `json:"set_id"`
	SetComplete      bool                `json:"set_complete"`
	StartedAt        time.Time           `json:"started_at"`
	FinishedAt       time.Time           `json:"finished_at"`
	Result           string              `json:"result"` // success | incomplete | failed
	Options          map[string]any      `json:"options"`
	Restored         []string            `json:"restored"`
	Missing          []sourceGap         `json:"missing"`            // the set has no archive
	NotAttempted     []sourceGap         `json:"not_attempted"`      // failed, or behind a failed step
	NotRequested     []sourceGap         `json:"not_requested"`      // left out by --files-only or --source
	ExcludedAtBackup []sourceGap         `json:"excluded_at_backup"` // left out by the backup configuration
	Kept             map[string]fileList `json:"kept"`               // existing files that differ from the backup
	ImageFiles       map[string]fileList `json:"image_files"`        // put into a volume by Docker, not in the backup
	Failures         []string            `json:"failures"`
	ManualActions    []string            `json:"manual_actions"`
	Warnings         []string            `json:"warnings"`
}

// requested reports whether the options of this restore ask for a source.
func (e *Engine) requested(s model.Source) bool {
	if e.opts.SourceID != "" && s.ID != e.opts.SourceID {
		return false
	}
	return !e.opts.FilesOnly || !(usesDocker(s.Kind) || (s.Kind == model.KindDockerInventory && e.opts.SourceID == ""))
}

// holder returns the source whose archive contains the file of s as a plain file.
func (e *Engine) holder(s model.Source) *model.Source {
	for i := range e.man.Results {
		p := &e.man.Results[i].Source
		if e.man.Results[i].Archive == nil || p.Path == "" {
			continue
		}
		switch p.Kind {
		case model.KindProject, model.KindBind, model.KindVolume:
		default:
			continue
		}
		excluded := slices.ContainsFunc(p.Excludes, func(x string) bool { return isBelow(x, s.Path) })
		if isBelow(p.Path, s.Path) && !excluded {
			return p
		}
	}
	return nil
}

func isBelow(dir, path string) bool {
	return dir != "" && (path == dir || strings.HasPrefix(path, strings.TrimSuffix(dir, "/")+"/"))
}

// missing lists the requested sources that this set has no archive of although the backup should
// have contained them. excluded lists those that its configuration left out.
func (e *Engine) missing() (missing, excluded []sourceGap) {
	for _, r := range e.man.Results {
		s := r.Source
		if r.Archive != nil || !e.requested(s) {
			continue
		}
		reason := cmp.Or(s.Reason, r.Code, "no archive in this set")
		if r.Error != "" && r.Error != s.Reason {
			line, _, _ := strings.Cut(strings.TrimSpace(r.Error), "\n")
			reason += ": " + line
		}
		switch {
		case s.State == model.StateExcluded:
			excluded = append(excluded, gapOf(s, reason))
			continue
		case s.State == model.StateProtected && s.Meta["covered"] == "dump":
			continue // the dumps of its database are sources of their own
		}
		if s.Kind == model.KindSQLite && s.Path != "" {
			if h := e.holder(s); h != nil {
				if s.State == model.StateUnsupported {
					continue // not a SQLite file after all: the archive around it has it
				}
				reason += fmt.Sprintf("; the archive of %s has a raw copy of the file, which can be inconsistent", h.ID)
			}
		}
		missing = append(missing, gapOf(s, s.State+": "+reason))
	}
	return missing, excluded
}

func (e *Engine) warn(format string, a ...any) {
	e.warnings = append(e.warnings, fmt.Sprintf(format, a...))
}

func (e *Engine) manualOnce(m string) {
	if !slices.Contains(e.manual, m) {
		e.manual = append(e.manual, m)
	}
}

// finish prints and records what a restore did and, above all, what it did not do.
func (e *Engine) finish(start time.Time, srcs []model.SourceResult, failed []string) error {
	missing, excluded := e.missing()
	rep := restoreReport{
		SetID: e.man.SetID, SetComplete: e.man.Complete, StartedAt: start.UTC(), FinishedAt: time.Now().UTC(), Result: "success",
		Options: map[string]any{"files_only": e.opts.FilesOnly, "source": e.opts.SourceID, "root": e.opts.Root,
			"overwrite": e.opts.Overwrite, "resume": e.opts.Resume, "allow_incomplete": e.opts.AllowIncomplete},
		Missing: missing, ExcludedAtBackup: excluded, Kept: map[string]fileList{}, ImageFiles: map[string]fileList{}, Failures: failed, ManualActions: e.manual, Warnings: e.warnings,
	}
	for _, r := range srcs {
		if e.done[r.Source.ID] {
			rep.Restored = append(rep.Restored, r.Source.ID)
			continue
		}
		reason, ok := e.failures[r.Source.ID]
		if !ok {
			reason = "not attempted, because an earlier step failed"
			if len(failed) == 0 {
				reason = "this version of gokupper cannot restore this kind of source"
				rep.Missing = append(rep.Missing, gapOf(r.Source, reason))
				continue
			}
		}
		rep.NotAttempted = append(rep.NotAttempted, gapOf(r.Source, reason))
	}
	for _, r := range e.man.Results {
		if r.Archive != nil && !e.requested(r.Source) {
			rep.NotRequested = append(rep.NotRequested, gapOf(r.Source, "not requested"))
		}
		if k, ok := e.kept[r.Source.ID]; ok && k.Count > 0 {
			rep.Kept[r.Source.ID] = k
		}
		if f, ok := e.imageFiles[r.Source.ID]; ok {
			rep.ImageFiles[r.Source.ID] = f
		}
	}
	switch {
	case len(failed) > 0:
		rep.Result = "failed"
	case len(rep.Missing) > 0:
		rep.Result = "incomplete"
	}

	for _, m := range e.manual {
		e.pf("MANUAL ACTION: %s\n", m)
	}
	for _, w := range e.warnings {
		e.pf("WARNING: %s\n", w)
	}
	for _, r := range e.man.Results {
		s := r.Source
		if k, ok := rep.Kept[s.ID]; ok {
			e.pf("KEPT: %s %s (%s): %d existing file(s) differ from the backup and were not replaced (use --overwrite to replace them):\n", s.Kind, s.Name, s.ID, k.Count)
			e.pfFiles(k)
		}
		if f, ok := rep.ImageFiles[s.ID]; ok {
			e.pf("NOT IN THE BACKUP: %s %s (%s): %d file(s) that Docker copied from the image are in the volume; delete them if they should not be there:\n", s.Kind, s.Name, s.ID, f.Count)
			e.pfFiles(f)
		}
	}
	for _, g := range append(slices.Clone(rep.Missing), rep.NotAttempted...) {
		e.pf("NOT RESTORED: %s\n", g)
	}
	if n := len(rep.NotRequested); n > 0 {
		e.pf("%d archived source(s) were left out by --source or --files-only\n", n)
	}
	if n := len(rep.ExcludedAtBackup); n > 0 {
		e.pf("%d source(s) are not in the backup because its configuration excluded them\n", n)
	}
	redactReport(&rep)
	e.recordResult(rep)
	e.pf("restore finished in %s, %d failure(s), %d source(s) not restored\n", time.Since(start).Round(time.Second), len(failed), len(rep.Missing)+len(rep.NotAttempted))

	if len(failed) > 0 {
		return fmt.Errorf("restore incomplete: %s", strings.Join(failed, "; "))
	}
	if err := os.Remove(e.statePath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear restore progress: %w", err)
	}
	if len(rep.Missing) > 0 {
		return &IncompleteError{SetID: e.man.SetID, Missing: len(rep.Missing)}
	}
	return nil
}

func (e *Engine) pfFiles(l fileList) {
	for _, p := range l.Examples {
		e.pf("    %s\n", p)
	}
	if more := l.Count - len(l.Examples); more > 0 {
		e.pf("    and %d more\n", more)
	}
}

// redactReport removes credentials from error texts. It works on the values, because a pattern
// applied to the finished JSON could remove its quotes as well.
func redactReport(rep *restoreReport) {
	for _, list := range [][]sourceGap{rep.Missing, rep.NotAttempted, rep.ExcludedAtBackup} {
		for i := range list {
			list[i].Reason = sysutil.Redact(list[i].Reason)
		}
	}
	for _, list := range []*[]string{&rep.Failures, &rep.Warnings, &rep.ManualActions} {
		*list = slices.Clone(*list) // the caller still prints the originals
		for i := range *list {
			(*list)[i] = sysutil.Redact((*list)[i])
		}
	}
}

// recordResult writes the report and the anonymous outcome in status.json.
func (e *Engine) recordResult(rep restoreReport) {
	p := filepath.Join(e.Home, "state", ReportName)
	b, err := json.MarshalIndent(rep, "", "  ")
	if err == nil {
		err = sysutil.WriteFileAtomic(p, b, 0o600)
	}
	if err != nil {
		e.pf("WARNING: could not write the restore report: %v\n", err)
	} else {
		e.pf("report: %s\n", p)
	}
	if e.Status == nil {
		return
	}
	// A rehearsal proves that the archives of a set can be restored. A set the backup itself
	// calls incomplete is no such proof.
	rehearsal := e.opts.Root != "/" && e.opts.SourceID == "" && !e.man.Partial && e.man.Complete
	if rep.Result == "incomplete" {
		err = e.Status.SetRestoreIncomplete(rep.FinishedAt, rehearsal)
	} else {
		err = e.Status.SetRestore(rep.FinishedAt, rep.Result == "success", rehearsal)
	}
	if err != nil {
		e.pf("WARNING: could not record the result in status.json: %v\n", err)
	}
}

// keptMember compares an archive member with what is already at its destination, and reports
// whether extracting without --overwrite leaves something other than the backed-up version there.
func keptMember(root, name string, h *tar.Header, content io.Reader) bool {
	path := filepath.Join(root, name)
	st, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		return true // cannot be compared
	}
	switch h.Typeflag {
	case tar.TypeXGlobalHeader:
		return false
	case tar.TypeDir:
		st, err := os.Stat(path) // a symlink to a directory serves as well
		return err != nil || !st.IsDir()
	case tar.TypeSymlink:
		target, err := os.Readlink(path)
		return err != nil || target != h.Linkname
	case tar.TypeLink:
		other, err := os.Lstat(filepath.Join(root, h.Linkname))
		return err != nil || !os.SameFile(st, other)
	}
	if !st.Mode().IsRegular() || st.Size() != h.Size {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return true
	}
	defer f.Close()
	return !sameContent(f, content)
}

func sameContent(a, b io.Reader) bool {
	bufA, bufB := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		n, errA := io.ReadFull(a, bufA)
		m, errB := io.ReadFull(b, bufB)
		if !bytes.Equal(bufA[:n], bufB[:m]) {
			return false
		}
		endA, endB := errors.Is(errA, io.EOF) || errors.Is(errA, io.ErrUnexpectedEOF), errors.Is(errB, io.EOF) || errors.Is(errB, io.ErrUnexpectedEOF)
		if endA || endB {
			return endA && endB
		}
		if errA != nil || errB != nil {
			return false
		}
	}
}

// sameFile compares a file in dir with another file.
func sameFile(dir *os.Root, name, other string) bool {
	if st, err := dir.Lstat(name); err != nil || !st.Mode().IsRegular() {
		return false
	}
	a, err := dir.Open(name)
	if err != nil {
		return false
	}
	defer a.Close()
	b, err := os.Open(other)
	if err != nil {
		return false
	}
	defer b.Close()
	return sameContent(a, b)
}
