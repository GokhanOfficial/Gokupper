// Package repo implements the remote backup repository layout, verification and retention.
package repo

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"gokupper/internal/config"
	"gokupper/internal/model"
	"gokupper/internal/rclone"
)

const (
	MarkerName   = ".gokupper-set"
	LatestName   = "latest.json"
	SetsDir      = "sets"
	PartialDir   = "partial"
	CompleteName = "complete.json"
	ManifestName = "manifest.json"
	ChecksumName = "checksums.json"
	SetIDLayout  = "2006-01-02T150405Z"

	setIDPreciseLayout = "2006-01-02T150405.000000000Z"
	setIDEntropyBytes  = 16
)

// Repo is the remote repository handle.
type Repo struct{ RC *rclone.Client }

// NewSetID adds independent entropy so even overlapping writers get distinct set paths.
func NewSetID(t time.Time) (string, error) {
	var entropy [setIDEntropyBytes]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return "", fmt.Errorf("generate backup set ID: %w", err)
	}
	return t.UTC().Format(setIDPreciseLayout) + "-" + hex.EncodeToString(entropy[:]), nil
}

func SetPath(id string) string { return SetsDir + "/" + id }

// SetPathFor is SetPath for full sets and PartialDir/<id> for partial sets (backup --source).
func SetPathFor(id string, partial bool) string {
	if partial {
		return PartialDir + "/" + id
	}
	return SetPath(id)
}

// IsPartialPath reports whether base points into PartialDir.
func IsPartialPath(base string) bool {
	return strings.HasPrefix(base, PartialDir+"/")
}

// ParseSetID accepts current IDs and the original second-precision format.
func ParseSetID(id string) (time.Time, bool) {
	switch len(id) {
	case len(SetIDLayout):
		t, err := time.Parse(SetIDLayout, id)
		return t, err == nil
	case len(setIDPreciseLayout) + 1 + 2*setIDEntropyBytes:
		const end = len(setIDPreciseLayout)
		if id[end] != '-' {
			break
		}
		if _, err := hex.DecodeString(id[end+1:]); err != nil {
			break
		}
		t, err := time.Parse(setIDPreciseLayout, id[:end])
		return t, err == nil && t.Format(setIDPreciseLayout) == id[:end]
	}
	return time.Time{}, false
}

// Marker is written first into every set directory so retention can prove Gokupper created it.
type Marker struct {
	SetID   string    `json:"set_id"`
	Created time.Time `json:"created"`
	Tool    string    `json:"tool"`
}

// Checksums is checksums.json.
type Checksums struct {
	Files map[string]FileSum `json:"files"`
}
type FileSum struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// SetInfo is a listed set directory.
type SetInfo struct {
	ID       string
	Time     time.Time
	Marker   bool
	Complete bool // complete.json present (not yet validated)
	Partial  bool // listed from PartialDir (backup --source), not from SetsDir
}

func (r *Repo) PutJSON(ctx context.Context, rel string, v any) ([]byte, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return b, r.RC.PutBytes(ctx, rel, b)
}

func (r *Repo) ListSets(ctx context.Context) ([]SetInfo, error) {
	return r.listSetsIn(ctx, SetsDir, false)
}

// ListPartialSets lists the partial sets written by `backup --source`. They are kept apart from
// main sets so `latest.json` and restore never pick one up, but they are still real sets:
// restorable, verifiable, listable and subject to retention.
func (r *Repo) ListPartialSets(ctx context.Context) ([]SetInfo, error) {
	return r.listSetsIn(ctx, PartialDir, true)
}

func (r *Repo) listSetsIn(ctx context.Context, dir string, partial bool) ([]SetInfo, error) {
	ents, err := r.RC.List(ctx, dir, false)
	if errors.Is(err, rclone.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []SetInfo
	for _, e := range ents {
		if !e.IsDir {
			continue
		}
		t, ok := ParseSetID(e.Name)
		if !ok {
			continue // foreign directory: never touched
		}
		si := SetInfo{ID: e.Name, Time: t, Partial: partial}
		files, err := r.RC.List(ctx, SetPathFor(e.Name, partial), false)
		if err != nil && !errors.Is(err, rclone.ErrNotFound) {
			return nil, err
		}
		for _, f := range files {
			if f.IsDir {
				continue
			}
			switch f.Name {
			case MarkerName:
				si.Marker = true
			case CompleteName:
				si.Complete = true
			}
		}
		out = append(out, si)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Time.Equal(out[j].Time) {
			return out[i].ID < out[j].ID
		}
		return out[i].Time.Before(out[j].Time)
	})
	return out, nil
}

// SetBase resolves where a set actually lives: sets/<id> first, partial/<id> as a fallback.
// Restore and verify use it so both full and partial sets resolve without special cases.
func (r *Repo) SetBase(ctx context.Context, id string) (string, error) {
	return r.resolveSetBase(ctx, id)
}

func (r *Repo) resolveSetBase(ctx context.Context, id string) (string, error) {
	if _, ok := ParseSetID(id); !ok {
		return "", fmt.Errorf("invalid backup set ID %q", id)
	}
	err := r.checkMarkerAt(ctx, id, SetPath(id))
	if err == nil {
		return SetPath(id), nil
	}
	if !errors.Is(err, rclone.ErrNotFound) {
		return "", err
	}
	err = r.checkMarkerAt(ctx, id, SetPathFor(id, true))
	if err == nil {
		return SetPathFor(id, true), nil
	}
	if !errors.Is(err, rclone.ErrNotFound) {
		return "", err
	}
	return "", fmt.Errorf("set %s: ownership marker: %w", id, rclone.ErrNotFound)
}

func (r *Repo) checkMarker(ctx context.Context, id string) error {
	return r.checkMarkerAt(ctx, id, SetPath(id))
}

func (r *Repo) checkMarkerAt(ctx context.Context, id, base string) error {
	if _, ok := ParseSetID(id); !ok {
		return fmt.Errorf("invalid backup set ID %q", id)
	}
	b, err := r.RC.GetBytes(ctx, base+"/"+MarkerName)
	if err != nil {
		return fmt.Errorf("set %s: ownership marker: %w", id, err)
	}
	var marker Marker
	if err := json.Unmarshal(b, &marker); err != nil || marker.SetID != id || !strings.HasPrefix(marker.Tool, "gokupper ") {
		return fmt.Errorf("set %s: invalid ownership marker", id)
	}
	return nil
}

// LoadManifest validates the ownership marker and commit documents of a set, full or partial.
func (r *Repo) LoadManifest(ctx context.Context, id string) (*model.Manifest, *Checksums, error) {
	base, err := r.SetBase(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	cb, err := r.RC.GetBytes(ctx, base+"/"+CompleteName)
	if err != nil {
		return nil, nil, fmt.Errorf("set %s: complete marker: %w", id, err)
	}
	var comp model.Complete
	if err := json.Unmarshal(cb, &comp); err != nil || comp.SetID != id {
		return nil, nil, fmt.Errorf("set %s: invalid complete marker", id)
	}
	mb, err := r.RC.GetBytes(ctx, base+"/"+ManifestName)
	if err != nil {
		return nil, nil, fmt.Errorf("set %s: manifest: %w", id, err)
	}
	if sum(mb) != comp.ManifestSHA256 {
		return nil, nil, fmt.Errorf("set %s: manifest checksum mismatch", id)
	}
	kb, err := r.RC.GetBytes(ctx, base+"/"+ChecksumName)
	if err != nil {
		return nil, nil, fmt.Errorf("set %s: checksums: %w", id, err)
	}
	if sum(kb) != comp.ChecksumsSHA {
		return nil, nil, fmt.Errorf("set %s: checksums.json checksum mismatch", id)
	}
	var m model.Manifest
	if err := json.Unmarshal(mb, &m); err != nil {
		return nil, nil, err
	}
	var cs Checksums
	if err := json.Unmarshal(kb, &cs); err != nil {
		return nil, nil, err
	}
	if !m.Complete || m.SetID != id {
		return nil, nil, fmt.Errorf("set %s: manifest not marked complete", id)
	}
	return &m, &cs, nil
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// Sum is exported for the writer side.
func Sum(b []byte) string { return sum(b) }

// ResolveLatest returns the newest valid, complete, full set. latest.json is only a hint: it is
// re-validated; when invalid the newest valid set found by scanning is used (with a warning).
func (r *Repo) ResolveLatest(ctx context.Context) (id string, m *model.Manifest, warn string, err error) {
	return r.resolveLatest(ctx, false)
}

// ResolveLatestAvailable also checks archive presence and sizes before choosing a set.
// Restore still verifies each archive's SHA-256 before using its contents.
func (r *Repo) ResolveLatestAvailable(ctx context.Context) (id string, m *model.Manifest, warn string, err error) {
	return r.resolveLatest(ctx, true)
}

func (r *Repo) resolveLatest(ctx context.Context, checkArchives bool) (id string, m *model.Manifest, warn string, err error) {
	load := func(id string) (*model.Manifest, error) {
		m, checksums, err := r.LoadManifest(ctx, id)
		if err != nil {
			return nil, err
		}
		if m.Partial {
			return nil, fmt.Errorf("set %s: partial backup", id)
		}
		if checkArchives {
			if err := r.checkArchiveSizes(ctx, m, checksums); err != nil {
				return nil, err
			}
		}
		return m, nil
	}

	var invalidHint string
	if b, e := r.RC.GetBytes(ctx, LatestName); e == nil {
		var l model.Latest
		if json.Unmarshal(b, &l) == nil && l.SetID != "" {
			if mm, e2 := load(l.SetID); e2 == nil {
				return l.SetID, mm, "", nil
			} else {
				invalidHint = l.SetID
				warn = "latest.json points to an invalid set (" + e2.Error() + "); scanning for the newest valid set"
			}
		}
	}
	sets, e := r.ListSets(ctx)
	if e != nil {
		return "", nil, warn, e
	}
	for i := len(sets) - 1; i >= 0; i-- {
		if !sets[i].Complete || !sets[i].Marker || sets[i].ID == invalidHint {
			continue
		}
		if mm, e := load(sets[i].ID); e == nil {
			return sets[i].ID, mm, warn, nil
		}
	}
	return "", nil, warn, errors.New("no complete and valid backup set found")
}

// checkArchiveSizes matches archive records against the checksum index and one remote listing.
func (r *Repo) checkArchiveSizes(ctx context.Context, m *model.Manifest, cs *Checksums) error {
	entries, err := r.RC.List(ctx, SetPath(m.SetID), true)
	if err != nil {
		return fmt.Errorf("set %s: listing archives: %w", m.SetID, err)
	}
	sizes := make(map[string]int64, len(entries))
	for _, entry := range entries {
		if !entry.IsDir {
			sizes[entry.Path] = entry.Size
		}
	}
	for _, result := range m.Results {
		archive := result.Archive
		if archive == nil {
			continue
		}
		checksum, ok := cs.Files[archive.Path]
		if !ok || checksum.Size != archive.Size || checksum.SHA256 != archive.SHA256 {
			return fmt.Errorf("set %s: checksums.json disagrees with manifest for %s", m.SetID, archive.Path)
		}
		size, ok := sizes[archive.Path]
		if !ok {
			return fmt.Errorf("set %s: archive %s missing in remote", m.SetID, archive.Path)
		}
		if size != archive.Size {
			return fmt.Errorf("set %s: archive %s has wrong size (%d != %d)", m.SetID, archive.Path, size, archive.Size)
		}
	}
	return nil
}

// VerifyRemote checks size and SHA-256 of an uploaded archive. It prefers the backend hash;
// otherwise it re-reads the object through `rclone cat` (no second local copy).
func (r *Repo) VerifyRemote(ctx context.Context, rel string, size int64, want string) (mode string, err error) {
	ent, err := r.RC.Stat(ctx, rel)
	if err != nil {
		return "", fmt.Errorf("remote object missing: %w", err)
	}
	if ent.Size != size {
		return "", fmt.Errorf("size mismatch: remote %d, expected %d", ent.Size, size)
	}
	if got, ok, herr := r.RC.Sha256(ctx, rel); herr == nil && ok {
		if got != want {
			return "", fmt.Errorf("sha256 mismatch (backend hash)")
		}
		return "backend-sha256", nil
	}
	pr, pw := io.Pipe()
	errc := make(chan error, 1)
	go func() {
		e := r.RC.Cat(ctx, rel, pw)
		pw.CloseWithError(e)
		errc <- e
	}()
	h := sha256.New()
	n, cerr := io.Copy(h, pr)
	pr.Close()
	if e := <-errc; e != nil {
		return "", e
	}
	if cerr != nil {
		return "", cerr
	}
	if n != size || hex.EncodeToString(h.Sum(nil)) != want {
		return "", fmt.Errorf("sha256 mismatch (re-read)")
	}
	return "reread-sha256", nil
}

// ---- retention (GFS) ----

// Plan is the outcome of the retention policy. Keep/Delete describe full sets (SetsDir);
// PartialKeep/PartialDelete describe partial sets (PartialDir). Reason covers both.
type Plan struct {
	Keep          []string
	Delete        []string
	PartialKeep   []string
	PartialDelete []string
	Reason        map[string]string
}

// PlanRetention decides which full sets to remove. Only Gokupper-marked set directories are
// considered. Incomplete sets are pruned once a newer complete set supersedes them, and are
// bounded afterwards by IncompleteKeepMax / IncompleteMaxAgeDays so consecutive failed runs
// cannot pile up forever (Live Forensics #4). The newest complete set is never deleted.
func PlanRetention(sets []SetInfo, ret config.Retention, now time.Time) Plan {
	p := Plan{Reason: map[string]string{}}
	var complete, incomplete []SetInfo
	for _, s := range sets {
		if !s.Marker || s.Partial {
			continue // not provably ours (or listed from the wrong directory): never delete
		}
		if s.Complete {
			complete = append(complete, s)
		} else {
			incomplete = append(incomplete, s)
		}
	}
	sortSetsByTime(complete)
	sortSetsByTime(incomplete)
	keep := map[string]string{}
	if n := len(complete); n > 0 {
		keep[complete[n-1].ID] = "latest complete set"
	}
	pick := func(count int, key func(time.Time) string, label string) {
		seen := map[string]bool{}
		for i := len(complete) - 1; i >= 0 && len(seen) < count; i-- {
			k := key(complete[i].Time)
			if !seen[k] {
				seen[k] = true
				if _, ok := keep[complete[i].ID]; !ok {
					keep[complete[i].ID] = label
				}
			}
		}
	}
	pick(ret.Daily, func(t time.Time) string { return t.Format("2006-01-02") }, "daily")
	pick(ret.Weekly, func(t time.Time) string { y, w := t.ISOWeek(); return fmt.Sprintf("%d-W%02d", y, w) }, "weekly")
	pick(ret.Monthly, func(t time.Time) string { return t.Format("2006-01") }, "monthly")
	var newestComplete time.Time
	if n := len(complete); n > 0 {
		newestComplete = complete[n-1].Time
	}
	prune := incompletePruneReasons(incomplete, ret, now, newestComplete, "set")
	for _, s := range sets {
		if !s.Marker || s.Partial {
			continue
		}
		if why, ok := keep[s.ID]; ok {
			p.Keep = append(p.Keep, s.ID)
			p.Reason[s.ID] = "keep: " + why
			continue
		}
		if why, ok := prune[s.ID]; ok {
			p.Delete = append(p.Delete, s.ID)
			p.Reason[s.ID] = why
			continue
		}
		if s.Complete {
			p.Delete = append(p.Delete, s.ID)
			p.Reason[s.ID] = "expired by retention policy"
			continue
		}
		p.Keep = append(p.Keep, s.ID)
		p.Reason[s.ID] = "keep: incomplete set may be a running backup"
	}
	return p
}

// PlanPartialRetention decides which partial sets (backup --source) to remove. It keeps the
// newest ret.PartialDaily complete partial sets and applies the same incomplete caps as full sets.
func PlanPartialRetention(partials []SetInfo, ret config.Retention, now time.Time) Plan {
	p := Plan{Reason: map[string]string{}}
	var complete, incomplete []SetInfo
	for _, s := range partials {
		if !s.Marker {
			continue
		}
		if s.Complete {
			complete = append(complete, s)
		} else {
			incomplete = append(incomplete, s)
		}
	}
	sortSetsByTime(complete)
	sortSetsByTime(incomplete)
	keep := map[string]string{}
	if ret.PartialDaily > 0 {
		for i := len(complete) - 1; i >= 0 && len(keep) < ret.PartialDaily; i-- {
			keep[complete[i].ID] = fmt.Sprintf("partial set within partial_daily (%d)", ret.PartialDaily)
		}
	}
	var newestComplete time.Time
	if n := len(complete); n > 0 {
		newestComplete = complete[n-1].Time
	}
	prune := incompletePruneReasons(incomplete, ret, now, newestComplete, "partial set")
	for _, s := range partials {
		if !s.Marker {
			continue
		}
		if why, ok := keep[s.ID]; ok {
			p.PartialKeep = append(p.PartialKeep, s.ID)
			p.Reason[s.ID] = "keep: " + why
			continue
		}
		if why, ok := prune[s.ID]; ok {
			p.PartialDelete = append(p.PartialDelete, s.ID)
			p.Reason[s.ID] = why
			continue
		}
		if s.Complete {
			p.PartialDelete = append(p.PartialDelete, s.ID)
			p.Reason[s.ID] = "expired by partial retention policy"
			continue
		}
		p.PartialKeep = append(p.PartialKeep, s.ID)
		p.Reason[s.ID] = "keep: partial set may be a running backup"
	}
	return p
}

func sortSetsByTime(sets []SetInfo) {
	sort.Slice(sets, func(i, j int) bool {
		if sets[i].Time.Equal(sets[j].Time) {
			return sets[i].ID < sets[j].ID
		}
		return sets[i].Time.Before(sets[j].Time)
	})
}

// incompletePruneReasons decides which incomplete sets to delete. A set older than the newest
// complete set is always superseded; newer ones are bounded by ret.IncompleteKeepMax (newest
// first) and ret.IncompleteMaxAgeDays. The newest incomplete set is never deleted while it is
// younger than 24h, so an active or just-failed run is not wiped immediately.
func incompletePruneReasons(incomplete []SetInfo, ret config.Retention, now time.Time, newestComplete time.Time, label string) map[string]string {
	del := map[string]string{}
	if len(incomplete) == 0 {
		return del
	}
	protected := map[string]bool{}
	if newest := incomplete[len(incomplete)-1]; now.Sub(newest.Time) < 24*time.Hour {
		protected[newest.ID] = true
	}
	maxAge := time.Duration(ret.IncompleteMaxAgeDays) * 24 * time.Hour
	kept := 0
	for i := len(incomplete) - 1; i >= 0; i-- {
		s := incomplete[i]
		if !newestComplete.IsZero() && s.Time.Before(newestComplete) {
			del[s.ID] = "incomplete " + label + " superseded by a newer complete set"
			continue
		}
		kept++
		if protected[s.ID] {
			continue
		}
		if ret.IncompleteKeepMax > 0 && kept > ret.IncompleteKeepMax {
			del[s.ID] = fmt.Sprintf("incomplete %s beyond incomplete_keep_max (%d)", label, ret.IncompleteKeepMax)
			continue
		}
		if maxAge > 0 && now.Sub(s.Time) > maxAge {
			del[s.ID] = fmt.Sprintf("incomplete %s older than incomplete_max_age_days (%d)", label, ret.IncompleteMaxAgeDays)
		}
	}
	return del
}

// ApplyRetention checks the sets that justify a deletion before purging expired sets. Both full
// sets and partial sets are pruned; a kept set that fails validation blocks every deletion.
func (r *Repo) ApplyRetention(ctx context.Context, ret config.Retention, dry bool, logf func(string, ...any)) (Plan, error) {
	sets, err := r.ListSets(ctx)
	if err != nil {
		return Plan{}, err
	}
	partials, err := r.ListPartialSets(ctx)
	if err != nil {
		return Plan{}, err
	}
	now := time.Now().UTC()
	plan := PlanRetention(sets, ret, now)
	partialPlan := PlanPartialRetention(partials, ret, now)
	for id, why := range partialPlan.Reason {
		plan.Reason[id] = why
	}
	plan.PartialKeep, plan.PartialDelete = partialPlan.PartialKeep, partialPlan.PartialDelete
	if len(plan.Delete) == 0 && len(plan.PartialDelete) == 0 {
		return plan, nil
	}
	complete := make(map[string]bool, len(sets))
	for _, s := range sets {
		complete[s.ID] = s.Marker && s.Complete
	}
	partialComplete := make(map[string]bool, len(partials))
	for _, s := range partials {
		partialComplete[s.ID] = s.Marker && s.Complete
	}
	for _, id := range plan.Keep {
		if !complete[id] {
			continue
		}
		m, cs, err := r.LoadManifest(ctx, id)
		if err != nil {
			return plan, fmt.Errorf("retention blocked by kept set %s: %w", id, err)
		}
		if m.Partial {
			return plan, fmt.Errorf("retention blocked by partial kept set %s", id)
		}
		if err := r.checkArchiveSizes(ctx, m, cs); err != nil {
			return plan, fmt.Errorf("retention blocked by kept set %s: %w", id, err)
		}
	}
	for _, id := range plan.PartialKeep {
		if !partialComplete[id] {
			continue
		}
		if _, _, err := r.LoadManifest(ctx, id); err != nil {
			return plan, fmt.Errorf("retention blocked by kept partial set %s: %w", id, err)
		}
	}
	purge := func(id string, partial bool) error {
		if logf != nil {
			logf("retention: %s %s (%s)", map[bool]string{true: "would delete", false: "deleting"}[dry], SetPathFor(id, partial), plan.Reason[id])
		}
		if dry {
			return nil
		}
		return r.RC.Purge(ctx, SetPathFor(id, partial))
	}
	for _, id := range plan.Delete {
		if err := r.checkMarker(ctx, id); err != nil {
			return plan, fmt.Errorf("retention cannot confirm ownership of set %s: %w", id, err)
		}
	}
	for _, id := range plan.PartialDelete {
		if err := r.checkMarkerAt(ctx, id, SetPathFor(id, true)); err != nil {
			return plan, fmt.Errorf("retention cannot confirm ownership of partial set %s: %w", id, err)
		}
	}
	// One set that cannot be deleted must not keep every other expired set alive.
	var failures []error
	for _, id := range plan.Delete {
		if err := purge(id, false); err != nil {
			failures = append(failures, fmt.Errorf("delete set %s: %w", id, err))
		}
	}
	for _, id := range plan.PartialDelete {
		if err := purge(id, true); err != nil {
			failures = append(failures, fmt.Errorf("delete partial set %s: %w", id, err))
		}
	}
	return plan, errors.Join(failures...)
}

// PruneIncomplete deletes only stale incomplete full sets (never touching any complete set) so
// repeated failed runs cannot accumulate unbounded incomplete sets on the remote.
func (r *Repo) PruneIncomplete(ctx context.Context, ret config.Retention, dry bool, logf func(string, ...any)) (int, error) {
	sets, err := r.ListSets(ctx)
	if err != nil {
		return 0, err
	}
	now := time.Now().UTC()
	var complete, incomplete []SetInfo
	for _, s := range sets {
		if s.Marker && s.Complete {
			complete = append(complete, s)
		} else if s.Marker {
			incomplete = append(incomplete, s)
		}
	}
	sortSetsByTime(complete)
	sortSetsByTime(incomplete)
	var newestComplete time.Time
	if len(complete) > 0 {
		newestComplete = complete[len(complete)-1].Time
	}
	reasons := incompletePruneReasons(incomplete, ret, now, newestComplete, "set")
	if len(reasons) == 0 {
		return 0, nil
	}
	var ids []string
	for id := range reasons {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := r.checkMarker(ctx, id); err != nil {
			return 0, fmt.Errorf("incomplete prune cannot confirm ownership of set %s: %w", id, err)
		}
	}
	deleted := 0
	var failures []error
	for _, id := range ids {
		if logf != nil {
			logf("retention: %s %s (%s)", map[bool]string{true: "would delete", false: "deleting"}[dry], SetPath(id), reasons[id])
		}
		if !dry {
			if err := r.RC.Purge(ctx, SetPath(id)); err != nil {
				failures = append(failures, fmt.Errorf("delete incomplete set %s: %w", id, err))
				continue
			}
		}
		deleted++
	}
	return deleted, errors.Join(failures...)
}
