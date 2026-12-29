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
	"hash"
	"os"
	"path/filepath"
	"slices"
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

// ErrVerification marks remote data that is missing or differs from what was uploaded.
var ErrVerification = errors.New("verification failed")

// ErrIncomplete marks a set without complete.json: its backup failed in part or never finished.
var ErrIncomplete = errors.New("incomplete backup set")

// Repo is the remote repository handle.
type Repo struct {
	RC *rclone.Client
	// TmpDir holds the commit documents while they are read; "" uses the system default.
	TmpDir string
}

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
	// ManifestSHA256 proves the manifest of a set that has no complete.json. Older sets
	// do not record it.
	ManifestSHA256 string `json:"manifest_sha256,omitempty"`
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

func (r *Repo) ListSets(ctx context.Context) ([]SetInfo, error) {
	sets, _, err := r.listSetsIn(ctx, false, false)
	return sets, err
}

// ListPartialSets lists the partial sets written by `backup --source`. They are kept apart from
// main sets so `latest.json` and restore never pick one up, but they are still real sets:
// restorable, verifiable, listable and subject to retention.
func (r *Repo) ListPartialSets(ctx context.Context) ([]SetInfo, error) {
	sets, _, err := r.listSetsIn(ctx, true, false)
	return sets, err
}

// listSetsIn lists all full or partial sets with one rclone call. With archives, the listing goes
// all the way down and sizes maps every object, by its path in the repository, to its size.
func (r *Repo) listSetsIn(ctx context.Context, partial, archives bool) (sets []SetInfo, sizes map[string]int64, err error) {
	dir := SetsDir
	if partial {
		dir = PartialDir
	}
	var ents []rclone.Entry
	if archives {
		ents, err = r.RC.List(ctx, dir, true)
	} else {
		ents, err = r.RC.ListDepth(ctx, dir, 2)
	}
	if err != nil {
		// A set that vanishes meanwhile or a foreign directory that cannot be read fails the
		// whole listing. Neither may hide the other sets.
		ents, err = r.listEachSet(ctx, dir, archives)
	}
	if err != nil {
		return nil, nil, err
	}
	for i := range ents {
		ents[i].Path = dir + "/" + ents[i].Path
	}
	return SetsIn(ents, partial), Sizes(ents), nil
}

// listEachSet is the slow path of listSetsIn: one rclone call per set. Paths are relative to dir.
func (r *Repo) listEachSet(ctx context.Context, dir string, archives bool) ([]rclone.Entry, error) {
	top, err := r.RC.List(ctx, dir, false)
	if errors.Is(err, rclone.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []rclone.Entry
	for _, e := range top {
		if _, ok := ParseSetID(e.Name); !ok || !e.IsDir {
			continue // foreign entry: never touched
		}
		ents, err := r.RC.List(ctx, dir+"/"+e.Name, archives)
		if errors.Is(err, rclone.ErrNotFound) {
			continue // deleted since the first listing
		}
		if err != nil {
			return nil, err
		}
		out = append(out, e)
		for _, f := range ents {
			f.Path = e.Name + "/" + f.Path
			out = append(out, f)
		}
	}
	return out, nil
}

// SetsIn extracts the full or partial sets, oldest first, from a listing whose paths are relative
// to the repository. Directories that Gokupper did not create are ignored.
func SetsIn(ents []rclone.Entry, partial bool) []SetInfo {
	found := map[string]*SetInfo{}
	for _, e := range ents {
		dir, rest, _ := strings.Cut(e.Path, "/")
		if (partial && dir != PartialDir) || (!partial && dir != SetsDir) {
			continue
		}
		id, file, below := strings.Cut(rest, "/")
		t, ok := ParseSetID(id)
		if !ok || (!below && !e.IsDir) {
			continue // foreign entry: never touched
		}
		si := found[id]
		if si == nil {
			si = &SetInfo{ID: id, Time: t, Partial: partial}
			found[id] = si
		}
		if e.IsDir {
			continue
		}
		switch file {
		case MarkerName:
			si.Marker = true
		case CompleteName:
			si.Complete = true
		}
	}
	var out []SetInfo
	for _, si := range found {
		out = append(out, *si)
	}
	sortSetsByTime(out)
	return out
}

// Sizes maps the path of every file in a listing to its size.
func Sizes(ents []rclone.Entry) map[string]int64 {
	sizes := make(map[string]int64, len(ents))
	for _, e := range ents {
		if !e.IsDir {
			sizes[e.Path] = e.Size
		}
	}
	return sizes
}

// document returns a downloaded file, rclone.ErrNotFound when the repository does not have it, or
// the reason why it could not be read.
type document func(path string) ([]byte, error)

// withDocuments downloads small files (paths relative to the repository) with a single rclone
// process and calls fn while they exist locally. A file that cannot be read does not affect the
// others: only its own document call fails.
func (r *Repo) withDocuments(ctx context.Context, paths []string, fn func(doc document) error) error {
	dir, err := os.MkdirTemp(r.TmpDir, "docs-*") // 0700: manifests describe the whole server
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	copyErr := r.RC.CopyTo(ctx, "", paths, dir)
	return fn(func(p string) ([]byte, error) {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(p)))
		if !errors.Is(err, os.ErrNotExist) {
			return b, err
		}
		if copyErr != nil {
			return nil, copyErr
		}
		if _, err := os.Stat(dir); err != nil {
			return nil, fmt.Errorf("temporary directory was removed: %w", err)
		}
		return nil, rclone.ErrNotFound
	})
}

// checkMarker validates the ownership marker of the set stored at base.
func checkMarker(doc document, id, base string) error {
	b, err := doc(base + "/" + MarkerName)
	if err != nil {
		return fmt.Errorf("set %s: ownership marker: %w", id, err)
	}
	var marker Marker
	if err := json.Unmarshal(b, &marker); err != nil || marker.SetID != id || !strings.HasPrefix(marker.Tool, "gokupper ") {
		return fmt.Errorf("set %s: invalid ownership marker", id)
	}
	return nil
}

// checkDeletable confirms, right before a deletion, that Gokupper created every set and that a set
// listed as incomplete really is: a listing can miss files, and complete.json decides whether
// there is anything to lose.
func (r *Repo) checkDeletable(ctx context.Context, sets []SetInfo) error {
	var paths []string
	for _, s := range sets {
		base := SetPathFor(s.ID, s.Partial)
		paths = append(paths, base+"/"+MarkerName)
		if !s.Complete {
			paths = append(paths, base+"/"+CompleteName)
		}
	}
	return r.withDocuments(ctx, paths, func(doc document) error {
		for _, s := range sets {
			base := SetPathFor(s.ID, s.Partial)
			if err := checkMarker(doc, s.ID, base); err != nil {
				return err
			}
			if s.Complete {
				continue
			}
			switch _, err := doc(base + "/" + CompleteName); {
			case err == nil:
				return fmt.Errorf("set %s was listed as incomplete but has a %s", s.ID, CompleteName)
			case !errors.Is(err, rclone.ErrNotFound):
				return fmt.Errorf("set %s: complete marker: %w", s.ID, err)
			}
		}
		return nil
	})
}

// Loaded is the validated content of one set, or the reason why it is not usable.
type Loaded struct {
	Manifest  *model.Manifest
	Checksums *Checksums
	Err       error
}

func commitDocuments(base string) []string {
	return []string{base + "/" + MarkerName, base + "/" + CompleteName, base + "/" + ManifestName, base + "/" + ChecksumName}
}

// LoadManifest validates the ownership marker and commit documents of a set, full or partial.
// A set without complete.json fails with ErrIncomplete.
func (r *Repo) LoadManifest(ctx context.Context, id string) (*model.Manifest, *Checksums, error) {
	return r.loadManifest(ctx, id, loadSet)
}

// LoadIncomplete is LoadManifest for a set the operator named and accepted as incomplete. Only the
// absence of complete.json is tolerated: a set that has one must be valid, and without it the
// manifest and checksums.json must agree with each other in full.
func (r *Repo) LoadIncomplete(ctx context.Context, id string) (*model.Manifest, *Checksums, error) {
	return r.loadManifest(ctx, id, func(doc document, id, base string) Loaded {
		l := loadSet(doc, id, base)
		if errors.Is(l.Err, ErrIncomplete) {
			l = loadUncommitted(doc, id, base)
		}
		return l
	})
}

func (r *Repo) loadManifest(ctx context.Context, id string, load func(doc document, id, base string) Loaded) (*model.Manifest, *Checksums, error) {
	if _, ok := ParseSetID(id); !ok {
		return nil, nil, fmt.Errorf("invalid backup set ID %q", id)
	}
	// sets/<id> comes first, partial/<id> is the fallback.
	full, partial := SetPathFor(id, false), SetPathFor(id, true)
	var l Loaded
	err := r.withDocuments(ctx, append(commitDocuments(full), commitDocuments(partial)...), func(doc document) error {
		base := full
		if _, err := doc(full + "/" + MarkerName); errors.Is(err, rclone.ErrNotFound) {
			base = partial
		}
		l = load(doc, id, base)
		return l.Err
	})
	return l.Manifest, l.Checksums, err
}

// LoadSets is LoadManifest for many listed sets with a single rclone process. fn is called for
// each set in order, also when a set is damaged; an error from it ends the iteration.
func (r *Repo) LoadSets(ctx context.Context, sets []SetInfo, fn func(SetInfo, Loaded) error) error {
	var paths []string
	for _, s := range sets {
		paths = append(paths, commitDocuments(SetPathFor(s.ID, s.Partial))...)
	}
	return r.withDocuments(ctx, paths, func(doc document) error {
		for _, s := range sets {
			if err := fn(s, loadSet(doc, s.ID, SetPathFor(s.ID, s.Partial))); err != nil {
				return err
			}
		}
		return nil
	})
}

func loadSet(doc document, id, base string) Loaded {
	fail := func(format string, a ...any) Loaded {
		return Loaded{Err: fmt.Errorf("set %s: "+format, append([]any{id}, a...)...)}
	}
	if err := checkMarker(doc, id, base); err != nil {
		return Loaded{Err: err}
	}
	cb, err := doc(base + "/" + CompleteName)
	if errors.Is(err, rclone.ErrNotFound) {
		return fail("%w: complete marker: %w", ErrIncomplete, err)
	}
	if err != nil {
		return fail("complete marker: %w", err)
	}
	mb, err := doc(base + "/" + ManifestName)
	if err != nil {
		return fail("manifest: %w", err)
	}
	kb, err := doc(base + "/" + ChecksumName)
	if err != nil {
		return fail("checksums: %w", err)
	}
	var comp model.Complete
	if err := json.Unmarshal(cb, &comp); err != nil || comp.SetID != id {
		return fail("invalid complete marker")
	}
	if Sum(mb) != comp.ManifestSHA256 {
		return fail("manifest checksum mismatch")
	}
	if Sum(kb) != comp.ChecksumsSHA {
		return fail("checksums.json checksum mismatch")
	}
	var m model.Manifest
	if err := json.Unmarshal(mb, &m); err != nil {
		return fail("manifest: %w", err)
	}
	if err := checkBundles(&m); err != nil {
		return fail("manifest: %w", err)
	}
	var cs Checksums
	if err := json.Unmarshal(kb, &cs); err != nil {
		return fail("checksums: %w", err)
	}
	if !m.Complete || m.SetID != id {
		return fail("manifest not marked complete")
	}
	return Loaded{Manifest: &m, Checksums: &cs}
}

// loadUncommitted validates a set that has no complete.json, and therefore no digest of its
// commit documents outside of checksums.json. The caller has checked the ownership marker.
func loadUncommitted(doc document, id, base string) Loaded {
	fail := func(format string, a ...any) Loaded {
		return Loaded{Err: fmt.Errorf("set %s: "+format, append([]any{id}, a...)...)}
	}
	mb, err := doc(base + "/" + ManifestName)
	if errors.Is(err, rclone.ErrNotFound) {
		return fail("the backup stopped before it wrote a manifest, so its archives cannot be restored: %w", err)
	}
	if err != nil {
		return fail("manifest: %w", err)
	}
	kb, err := doc(base + "/" + ChecksumName)
	if err != nil {
		return fail("checksums: %w", err)
	}
	var m model.Manifest
	if err := json.Unmarshal(mb, &m); err != nil {
		return fail("manifest: %w", err)
	}
	if err := checkBundles(&m); err != nil {
		return fail("manifest: %w", err)
	}
	var cs Checksums
	if err := json.Unmarshal(kb, &cs); err != nil {
		return fail("checksums: %w", err)
	}
	if cs.ManifestSHA256 != "" && cs.ManifestSHA256 != Sum(mb) {
		return fail("manifest checksum mismatch")
	}
	if m.SetID != id || SetPathFor(id, m.Partial) != base {
		return fail("manifest belongs to a different set")
	}
	archives := map[string]bool{}
	for _, res := range m.Results {
		a := res.Archive
		if a == nil {
			continue
		}
		if sum, ok := cs.Files[a.Path]; !ok || sum.Size != a.Size || sum.SHA256 != a.SHA256 {
			return fail("checksums.json disagrees with manifest for %s", a.Path)
		}
		archives[a.Path] = true
	}
	if len(archives) != len(cs.Files) {
		return fail("checksums.json lists %d archives, the manifest %d", len(cs.Files), len(archives))
	}
	// The backup writes "complete" into the manifest before it commits the set. Without
	// complete.json that never happened.
	m.Complete = false
	return Loaded{Manifest: &m, Checksums: &cs}
}

// Sum returns the hex SHA-256 of b.
func Sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// LatestHint returns the set latest.json points to, or "". The set must still be validated.
func (r *Repo) LatestHint(ctx context.Context) string {
	var l model.Latest
	if b, err := r.RC.GetBytes(ctx, LatestName); err != nil || json.Unmarshal(b, &l) != nil {
		return ""
	}
	return l.SetID
}

// ResolveLatest returns the newest valid, complete, full set. latest.json is only a hint: it is
// re-validated; when invalid the newest valid set found by scanning is used (with a warning).
func (r *Repo) ResolveLatest(ctx context.Context) (m *model.Manifest, cs *Checksums, warn string, err error) {
	return r.resolveLatest(ctx, false)
}

// ResolveLatestAvailable also checks archive presence and sizes before choosing a set.
// Restore still verifies each archive's SHA-256 before using its contents.
func (r *Repo) ResolveLatestAvailable(ctx context.Context) (m *model.Manifest, cs *Checksums, warn string, err error) {
	return r.resolveLatest(ctx, true)
}

func (r *Repo) resolveLatest(ctx context.Context, checkArchives bool) (m *model.Manifest, cs *Checksums, warn string, err error) {
	load := func(id string) (*model.Manifest, *Checksums, error) {
		m, cs, err := r.LoadManifest(ctx, id)
		if err != nil {
			return nil, nil, err
		}
		if m.Partial {
			return nil, nil, fmt.Errorf("set %s: partial backup", id)
		}
		if checkArchives {
			sizes, err := r.ArchiveSizes(ctx, id, false)
			if err != nil {
				return nil, nil, err
			}
			if err := checkArchiveSizes(m, cs, sizes); err != nil {
				return nil, nil, err
			}
		}
		return m, cs, nil
	}

	hint := r.LatestHint(ctx)
	if hint != "" {
		m, cs, err := load(hint)
		if err == nil {
			return m, cs, "", nil
		}
		warn = "latest.json points to an invalid set (" + err.Error() + "); scanning for the newest valid set"
	}
	sets, err := r.ListSets(ctx)
	if err != nil {
		return nil, nil, warn, err
	}
	for i := len(sets) - 1; i >= 0; i-- {
		if !sets[i].Complete || !sets[i].Marker || sets[i].ID == hint {
			continue
		}
		if m, cs, err := load(sets[i].ID); err == nil {
			return m, cs, warn, nil
		}
	}
	return nil, nil, warn, errors.New("no complete and valid backup set found")
}

// ArchiveSizes returns the size of every object of a set, by its path in the repository.
func (r *Repo) ArchiveSizes(ctx context.Context, id string, partial bool) (map[string]int64, error) {
	base := SetPathFor(id, partial)
	ents, err := r.RC.List(ctx, base, true)
	if err != nil {
		return nil, fmt.Errorf("set %s: listing archives: %w", id, err)
	}
	for i := range ents {
		ents[i].Path = base + "/" + ents[i].Path
	}
	return Sizes(ents), nil
}

// CheckArchive compares one archive record with the checksum index and the remote listing.
func CheckArchive(m *model.Manifest, cs *Checksums, sizes map[string]int64, a *model.ArchiveRecord) error {
	if sum, ok := cs.Files[a.Path]; !ok || sum.Size != a.Size || sum.SHA256 != a.SHA256 {
		return fmt.Errorf("checksums.json disagrees with manifest for %s", a.Path)
	}
	size, ok := sizes[SetPathFor(m.SetID, m.Partial)+"/"+a.Path]
	if !ok {
		return fmt.Errorf("archive %s missing in remote", a.Path)
	}
	if size != a.Size {
		return fmt.Errorf("archive %s has wrong size (%d != %d)", a.Path, size, a.Size)
	}
	return nil
}

func checkArchiveSizes(m *model.Manifest, cs *Checksums, sizes map[string]int64) error {
	for _, result := range m.Results {
		if result.Archive == nil {
			continue
		}
		if err := CheckArchive(m, cs, sizes, result.Archive); err != nil {
			return fmt.Errorf("set %s: %w", m.SetID, err)
		}
	}
	return nil
}

// VerifyRemote checks size and SHA-256 of an uploaded archive. It prefers the backend hash;
// otherwise it re-reads the object through `rclone cat` (no second local copy). A read that breaks
// off is repeated on its own, because the uploaded archive is probably fine.
func (r *Repo) VerifyRemote(ctx context.Context, rel string, size int64, want string) (mode string, err error) {
	got, ok, err := r.RC.Sha256(ctx, rel)
	switch {
	case errors.Is(err, rclone.ErrNotFound):
		return "", fmt.Errorf("%w: remote object missing: %w", ErrVerification, err)
	case err == nil && ok:
		if got != want {
			return "", fmt.Errorf("%w: sha256 mismatch (backend hash)", ErrVerification)
		}
		return "backend-sha256", nil
	}
	var h hashCounter
	err = r.RC.Retry(ctx, func() error {
		h = hashCounter{Hash: sha256.New()}
		return r.RC.Cat(ctx, rel, &h)
	})
	switch {
	case errors.Is(err, rclone.ErrNotFound):
		return "", fmt.Errorf("%w: remote object missing: %w", ErrVerification, err)
	case err != nil:
		return "", fmt.Errorf("%w: %w", ErrVerification, err)
	case h.n != size:
		return "", fmt.Errorf("%w: size mismatch: remote %d, expected %d", ErrVerification, h.n, size)
	case hex.EncodeToString(h.Sum(nil)) != want:
		return "", fmt.Errorf("%w: sha256 mismatch (re-read)", ErrVerification)
	}
	return "reread-sha256", nil
}

type hashCounter struct {
	hash.Hash
	n int64
}

func (h *hashCounter) Write(p []byte) (int, error) {
	h.n += int64(len(p))
	return h.Hash.Write(p)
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
	sets, sizes, err := r.listSetsIn(ctx, false, true)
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
	keep := map[string]bool{}
	for _, id := range append(slices.Clone(plan.Keep), plan.PartialKeep...) {
		keep[id] = true
	}
	var kept []SetInfo
	for _, s := range append(slices.Clone(sets), partials...) {
		if keep[s.ID] && s.Marker && s.Complete {
			kept = append(kept, s)
		}
	}
	err = r.LoadSets(ctx, kept, func(s SetInfo, l Loaded) error {
		err := l.Err
		if err == nil && !s.Partial {
			if l.Manifest.Partial {
				err = errors.New("it is a partial backup")
			} else {
				err = checkArchiveSizes(l.Manifest, l.Checksums, sizes)
			}
		}
		if err != nil {
			return fmt.Errorf("retention blocked by kept set %s: %w", s.ID, err)
		}
		return nil
	})
	if err != nil {
		return plan, err
	}
	var expired []SetInfo
	for _, s := range append(slices.Clone(sets), partials...) {
		if slices.Contains(plan.Delete, s.ID) || slices.Contains(plan.PartialDelete, s.ID) {
			expired = append(expired, s)
		}
	}
	_, err = r.purge(ctx, expired, plan.Reason, dry, logf)
	return plan, err
}

// purge deletes sets after confirming that all of them may be deleted. One that cannot be deleted
// does not keep the others alive. It returns how many deletions succeeded.
func (r *Repo) purge(ctx context.Context, sets []SetInfo, reason map[string]string, dry bool, logf func(string, ...any)) (int, error) {
	if err := r.checkDeletable(ctx, sets); err != nil {
		return 0, fmt.Errorf("retention cannot confirm what it would delete: %w", err)
	}
	verb := "deleting"
	if dry {
		verb = "would delete"
	}
	deleted := 0
	var failures []error
	for _, s := range sets {
		base := SetPathFor(s.ID, s.Partial)
		if logf != nil {
			logf("retention: %s %s (%s)", verb, base, reason[s.ID])
		}
		if !dry {
			if err := r.RC.Purge(ctx, base); err != nil {
				failures = append(failures, fmt.Errorf("delete %s: %w", base, err))
				continue
			}
		}
		deleted++
	}
	return deleted, errors.Join(failures...)
}

// PruneIncomplete deletes only stale incomplete full sets (never touching any complete set) so
// repeated failed runs cannot accumulate unbounded incomplete sets on the remote.
func (r *Repo) PruneIncomplete(ctx context.Context, ret config.Retention, dry bool, logf func(string, ...any)) (int, error) {
	sets, err := r.ListSets(ctx)
	if err != nil {
		return 0, err
	}
	var newestComplete time.Time
	var incomplete []SetInfo
	for _, s := range sets { // oldest first
		if s.Marker && s.Complete {
			newestComplete = s.Time
		} else if s.Marker {
			incomplete = append(incomplete, s)
		}
	}
	reasons := incompletePruneReasons(incomplete, ret, time.Now().UTC(), newestComplete, "set")
	stale := slices.DeleteFunc(incomplete, func(s SetInfo) bool { return reasons[s.ID] == "" })
	if len(stale) == 0 {
		return 0, nil
	}
	return r.purge(ctx, stale, reasons, dry, logf)
}
