package repo

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gokupper/internal/config"
	"gokupper/internal/model"
	"gokupper/internal/rclone"
)

func set(day int, complete bool) SetInfo {
	t := time.Date(2026, 11, day, 3, 0, 0, 0, time.UTC)
	return SetInfo{ID: t.Format(SetIDLayout), Time: t, Marker: true, Complete: complete}
}

// setAt builds a full-set entry at an exact time.
func setAt(t time.Time, complete bool) SetInfo {
	return SetInfo{ID: t.UTC().Format(SetIDLayout), Time: t.UTC(), Marker: true, Complete: complete}
}

func TestSetIDUniquenessAndLegacyCompatibility(t *testing.T) {
	stamp := time.Date(2026, 11, 9, 3, 0, 0, 123, time.FixedZone("example", 3*3600))
	forLegacy := stamp.UTC().Truncate(time.Second)
	if parsed, ok := ParseSetID(forLegacy.Format(SetIDLayout)); !ok || !parsed.Equal(forLegacy) {
		t.Fatalf("legacy ID should parse to %s, got %s", forLegacy, parsed)
	}
	ids := map[string]bool{}
	for range 100 {
		id, err := NewSetID(stamp)
		if err != nil {
			t.Fatal(err)
		}
		if ids[id] {
			t.Fatalf("repeated ID for a shared timestamp: %s", id)
		}
		ids[id] = true
		if parsed, ok := ParseSetID(id); !ok || !parsed.Equal(stamp) {
			t.Fatalf("%s should parse to %s, got %s", id, stamp, parsed)
		}
	}
	for _, id := range []string{"2026-11-09T000000Z-unrecognized", "2026-11-09T000000.000000123Z-" + strings.Repeat("g", 32)} {
		if _, ok := ParseSetID(id); ok {
			t.Fatalf("unexpectedly accepted malformed set ID %s", id)
		}
	}
}

func TestRetentionKeepsLatestAndOldGoodSets(t *testing.T) {
	var sets []SetInfo
	for d := 1; d <= 20; d++ {
		sets = append(sets, set(d, true))
	}
	sets = append(sets, set(21, false)) // failed newest run
	p := PlanRetention(sets, config.Retention{Daily: 3, Weekly: 2, Monthly: 1}, time.Now())
	keep := map[string]bool{}
	for _, k := range p.Keep {
		keep[k] = true
	}
	if !keep[set(20, true).ID] {
		t.Fatal("latest complete set must be kept even though a newer incomplete one exists")
	}
	if !keep[set(19, true).ID] || !keep[set(18, true).ID] {
		t.Fatal("daily sets missing")
	}
	if !keep[set(21, false).ID] {
		t.Fatal("incomplete newer-than-latest set (may be running) must not be deleted")
	}
	if len(p.Delete) == 0 {
		t.Fatal("expected expiry of old sets")
	}
	for _, d := range p.Delete {
		if d == set(20, true).ID {
			t.Fatal("deleted latest")
		}
	}
}

func TestRetentionNeverTouchesForeignOrFailedOnly(t *testing.T) {
	foreign := SetInfo{ID: "2026-11-01T030000Z", Time: time.Date(2026, 11, 1, 3, 0, 0, 0, time.UTC), Marker: false, Complete: true}
	onlyFailed := []SetInfo{set(5, false), set(6, false)}
	p := PlanRetention(append([]SetInfo{foreign}, onlyFailed...), config.Retention{Daily: 1}, time.Now())
	if len(p.Delete) != 0 {
		t.Fatalf("nothing may be deleted when no complete set exists / dir not ours: %v", p.Delete)
	}
}

const fixtureArchive = "projects/test.tar.gz"

func localRepo(t *testing.T) (*Repo, string) {
	t.Helper()
	if _, err := exec.LookPath("rclone"); err != nil {
		t.Skip("rclone missing")
	}
	root := t.TempDir()
	rc := rclone.New(":local:", root, filepath.Join(root, "rclone.conf"), nil)
	rc.Retries = 0
	return &Repo{RC: rc}, root
}

func writeFixture(t *testing.T, name string, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return b
}

func writeCompleteSet(t *testing.T, root string, s SetInfo) string {
	t.Helper()
	return writeCompleteSetAt(t, root, SetPath(s.ID), s)
}

func writeCompleteSetAt(t *testing.T, root, base string, s SetInfo) string {
	t.Helper()
	dir := filepath.Join(root, base)
	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, fixtureArchive)), 0o700); err != nil {
		t.Fatal(err)
	}
	data := []byte("archive bytes")
	if err := os.WriteFile(filepath.Join(dir, fixtureArchive), data, 0o600); err != nil {
		t.Fatal(err)
	}
	size, hash := int64(len(data)), Sum(data)
	writeFixture(t, filepath.Join(dir, MarkerName), Marker{SetID: s.ID, Created: s.Time, Tool: "gokupper 1.0.0"})
	m := writeFixture(t, filepath.Join(dir, ManifestName), model.Manifest{
		SetID: s.ID, CreatedAt: s.Time, Complete: true,
		Results: []model.SourceResult{{Archive: &model.ArchiveRecord{Path: fixtureArchive, Size: size, SHA256: hash}}},
	})
	c := writeFixture(t, filepath.Join(dir, ChecksumName), Checksums{Files: map[string]FileSum{fixtureArchive: {SHA256: hash, Size: size}}})
	writeFixture(t, filepath.Join(dir, CompleteName), model.Complete{SetID: s.ID, ManifestSHA256: Sum(m), ChecksumsSHA: Sum(c)})
	return dir
}

func TestRetentionProtectsHistoryWhenAPlannedKeeperIsInvalid(t *testing.T) {
	ctx := context.Background()
	for _, corruptDay := range []int{11, 18} {
		t.Run(set(corruptDay, true).ID, func(t *testing.T) {
			r, root := localRepo(t)
			old := writeCompleteSet(t, root, set(9, true))
			writeCompleteSet(t, root, set(11, true))
			writeCompleteSet(t, root, set(18, true))
			manifest := filepath.Join(root, SetPath(set(corruptDay, true).ID), ManifestName)
			original, err := os.ReadFile(manifest)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(manifest, append(original, '\n'), 0o600); err != nil {
				t.Fatal(err)
			}
			ret := config.Retention{Daily: 1, Weekly: 2, Monthly: 1}
			for _, dry := range []bool{true, false} {
				if _, err := r.ApplyRetention(ctx, ret, dry, nil); err == nil || !strings.Contains(err.Error(), "manifest checksum mismatch") {
					t.Fatalf("retention should reject the corrupt keeper, got %v", err)
				}
				if _, err := os.Stat(old); err != nil {
					t.Fatalf("valid historical set must be preserved: %v", err)
				}
			}
			if err := os.WriteFile(manifest, original, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := r.ApplyRetention(ctx, ret, false, nil); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(old); !os.IsNotExist(err) {
				t.Fatalf("expired set should be removed after keeper is fixed, got %v", err)
			}
		})
	}
}

func TestResolveLatestAvailableFallsBackFromLostArchiveOrMarker(t *testing.T) {
	ctx := context.Background()
	for _, missing := range []string{fixtureArchive, MarkerName} {
		t.Run(filepath.Base(missing), func(t *testing.T) {
			r, root := localRepo(t)
			older, newer := set(9, true), set(11, true)
			writeCompleteSet(t, root, older)
			dir := writeCompleteSet(t, root, newer)
			writeFixture(t, filepath.Join(root, LatestName), model.Latest{SetID: newer.ID})
			if err := os.Remove(filepath.Join(dir, missing)); err != nil {
				t.Fatal(err)
			}
			id, _, warning, err := r.ResolveLatestAvailable(ctx)
			if err != nil || id != older.ID || warning == "" {
				t.Fatalf("want older set %s and warning, got %s, %q, %v", older.ID, id, warning, err)
			}
			_, _, err = r.LoadManifest(ctx, newer.ID)
			if missing == MarkerName && (err == nil || !strings.Contains(err.Error(), "ownership marker")) {
				t.Fatalf("set without marker should not load explicitly, got %v", err)
			}
		})
	}
}

func TestSetPathForSeparatesPartialSets(t *testing.T) {
	id := set(9, true).ID
	if got := SetPathFor(id, false); got != SetsDir+"/"+id {
		t.Fatalf("full set path = %q", got)
	}
	if got := SetPathFor(id, true); got != PartialDir+"/"+id {
		t.Fatalf("partial set path = %q", got)
	}
	if !IsPartialPath(SetPathFor(id, true)) || IsPartialPath(SetPathFor(id, false)) {
		t.Fatal("IsPartialPath does not recognize partial paths")
	}
}

func TestPartialSetsResolveListAndLoad(t *testing.T) {
	ctx := context.Background()
	r, root := localRepo(t)
	full, partial := set(9, true), set(10, true)
	writeCompleteSet(t, root, full)
	writeCompleteSetAt(t, root, SetPathFor(partial.ID, true), partial)

	if base, err := r.SetBase(ctx, full.ID); err != nil || base != SetPath(full.ID) {
		t.Fatalf("full set base = %q, %v", base, err)
	}
	if base, err := r.SetBase(ctx, partial.ID); err != nil || base != SetPathFor(partial.ID, true) {
		t.Fatalf("partial set base = %q, %v", base, err)
	}
	if m, _, err := r.LoadManifest(ctx, partial.ID); err != nil || m.SetID != partial.ID {
		t.Fatalf("partial set manifest = %+v, %v", m, err)
	}
	sets, err := r.ListSets(ctx)
	if err != nil || len(sets) != 1 || sets[0].ID != full.ID || sets[0].Partial {
		t.Fatalf("ListSets must only return full sets: %+v, %v", sets, err)
	}
	psets, err := r.ListPartialSets(ctx)
	if err != nil || len(psets) != 1 || psets[0].ID != partial.ID || !psets[0].Partial || !psets[0].Complete || !psets[0].Marker {
		t.Fatalf("ListPartialSets = %+v, %v", psets, err)
	}
	// A partial set must never become latest.
	if id, _, _, err := r.ResolveLatest(ctx); err != nil || id != full.ID {
		t.Fatalf("ResolveLatest picked %q, %v", id, err)
	}
	if _, err := r.SetBase(ctx, set(11, true).ID); err == nil {
		t.Fatal("unknown set must not resolve")
	}
}

func TestIncompletePruningKeepsNewestCompleteIntact(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	latest := setAt(now.Add(-48*time.Hour), true)
	superseded := setAt(now.Add(-72*time.Hour), false)
	running := setAt(now.Add(-time.Hour), false)
	sets := []SetInfo{superseded, latest, running}
	p := PlanRetention(sets, config.Retention{Daily: 1, IncompleteKeepMax: 3, IncompleteMaxAgeDays: 7}, now)
	keep := map[string]bool{}
	for _, k := range p.Keep {
		keep[k] = true
	}
	if !keep[latest.ID] {
		t.Fatal("newest complete set was not kept")
	}
	if !keep[running.ID] {
		t.Fatal("running incomplete set was deleted")
	}
	if keep[superseded.ID] {
		t.Fatal("incomplete set before the newest complete set must be pruned")
	}
	if len(p.Delete) != 1 || p.Delete[0] != superseded.ID {
		t.Fatalf("unexpected deletions: %v", p.Delete)
	}
}

func TestIncompletePruningBoundsCountAndAge(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	complete := setAt(now.Add(-30*24*time.Hour), true)
	incomplete := []SetInfo{
		setAt(now.Add(-10*24*time.Hour), false),
		setAt(now.Add(-9*24*time.Hour), false),
		setAt(now.Add(-8*24*time.Hour), false),
		setAt(now.Add(-7*24*time.Hour), false),
		setAt(now.Add(-6*24*time.Hour), false),
		setAt(now.Add(-time.Hour), false),
	}
	sets := append([]SetInfo{complete}, incomplete...)
	p := PlanRetention(sets, config.Retention{Daily: 1, IncompleteKeepMax: 3}, now)
	kept := map[string]bool{}
	for _, k := range p.Keep {
		kept[k] = true
	}
	if !kept[complete.ID] {
		t.Fatal("newest complete set was deleted")
	}
	for _, s := range incomplete[:3] { // 10d, 9d, 8d old: beyond incomplete_keep_max
		if kept[s.ID] {
			t.Fatalf("incomplete set %s should be pruned by incomplete_keep_max", s.ID)
		}
	}
	for _, s := range incomplete[3:] { // the three newest survive
		if !kept[s.ID] {
			t.Fatalf("incomplete set %s should be kept", s.ID)
		}
	}

	// Age limit alone: the newest incomplete set stays protected while it is fresh.
	p = PlanRetention(sets, config.Retention{Daily: 1, IncompleteMaxAgeDays: 7}, now)
	kept = map[string]bool{}
	for _, k := range p.Keep {
		kept[k] = true
	}
	for _, s := range incomplete[:3] {
		if kept[s.ID] {
			t.Fatalf("incomplete set %s is older than incomplete_max_age_days", s.ID)
		}
	}
	if !kept[incomplete[len(incomplete)-1].ID] {
		t.Fatal("the newest (possibly active) incomplete set must stay")
	}
}

func TestNoCompleteSetStillBoundsIncompleteSets(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	var sets []SetInfo
	for i := 5; i >= 1; i-- {
		sets = append(sets, setAt(now.Add(-time.Duration(i)*24*time.Hour), false))
	}
	p := PlanRetention(sets, config.Retention{Daily: 1, IncompleteKeepMax: 2}, now)
	if len(p.Delete) != 3 {
		t.Fatalf("expected the three oldest incomplete sets to be pruned, got %v", p.Delete)
	}
	kept := map[string]bool{}
	for _, k := range p.Keep {
		kept[k] = true
	}
	for _, s := range sets[:3] {
		if kept[s.ID] {
			t.Fatalf("incomplete set %s should be pruned", s.ID)
		}
	}
	// An unset cap keeps the historical behaviour: nothing is deleted.
	if p := PlanRetention(sets, config.Retention{Daily: 1}, now); len(p.Delete) != 0 {
		t.Fatalf("no caps configured must not delete anything: %v", p.Delete)
	}
}

func TestApplyRetentionPrunesPartialSets(t *testing.T) {
	ctx := context.Background()
	r, root := localRepo(t)
	full := set(1, true)
	writeCompleteSet(t, root, full)
	var partials []SetInfo
	for day := 2; day <= 4; day++ {
		s := set(day, true)
		s.Partial = true
		partials = append(partials, s)
		writeCompleteSetAt(t, root, SetPathFor(s.ID, true), s)
	}
	ret := config.Retention{Daily: 1, PartialDaily: 1, IncompleteKeepMax: 3, IncompleteMaxAgeDays: 7}
	plan, err := r.ApplyRetention(ctx, ret, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Delete) != 0 {
		t.Fatalf("full sets must be kept: %v", plan.Delete)
	}
	if len(plan.PartialDelete) != 2 || len(plan.PartialKeep) != 1 || plan.PartialKeep[0] != partials[2].ID {
		t.Fatalf("unexpected partial plan: keep %v delete %v", plan.PartialKeep, plan.PartialDelete)
	}
	for _, s := range partials {
		if _, err := os.Stat(filepath.Join(root, SetPathFor(s.ID, true))); err != nil {
			t.Fatalf("dry run removed %s: %v", s.ID, err)
		}
	}
	if _, err := r.ApplyRetention(ctx, ret, false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, SetPathFor(partials[2].ID, true))); err != nil {
		t.Fatalf("kept partial set was removed: %v", err)
	}
	for _, s := range partials[:2] {
		if _, err := os.Stat(filepath.Join(root, SetPathFor(s.ID, true))); !os.IsNotExist(err) {
			t.Fatalf("expired partial set %s was not removed: %v", s.ID, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, SetPath(full.ID))); err != nil {
		t.Fatalf("full set was removed: %v", err)
	}
}

func TestPartialRetentionKeepsNewestWhenDisabled(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	older := setAt(now.Add(-48*time.Hour), true)
	newer := setAt(now.Add(-time.Hour), true)
	incomplete := setAt(now.Add(-time.Minute), false)
	partials := []SetInfo{
		{ID: older.ID, Time: older.Time, Marker: true, Complete: true, Partial: true},
		{ID: newer.ID, Time: newer.Time, Marker: true, Complete: true, Partial: true},
		{ID: incomplete.ID, Time: incomplete.Time, Marker: true, Partial: true},
	}
	p := PlanPartialRetention(partials, config.Retention{PartialDaily: 1, IncompleteKeepMax: 3}, now)
	if len(p.PartialDelete) != 1 || p.PartialDelete[0] != older.ID {
		t.Fatalf("unexpected partial deletions: %v", p.PartialDelete)
	}
	if len(p.PartialKeep) != 2 {
		t.Fatalf("unexpected partial keeps: %v", p.PartialKeep)
	}
	// partial_daily = 0 expires every complete partial set but never a running one.
	p = PlanPartialRetention(partials, config.Retention{PartialDaily: 0}, now)
	if len(p.PartialDelete) != 2 {
		t.Fatalf("expected both complete partial sets to expire: %v", p.PartialDelete)
	}
	for _, id := range p.PartialKeep {
		if id != incomplete.ID {
			t.Fatalf("only the fresh incomplete partial set may be kept: %v", p.PartialKeep)
		}
	}
}

func TestOneFailedPurgeDoesNotKeepOtherExpiredSets(t *testing.T) {
	ctx := context.Background()
	r, root := localRepo(t)
	real, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone missing")
	}
	stub := filepath.Join(t.TempDir(), "rclone")
	script := "#!/bin/sh\ncase \"$*\" in *purge*\"$TEST_STUCK_SET\"*) echo 'permission denied' >&2; exit 1 ;; esac\nexec " + real + " \"$@\"\n"
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	r.RC.Bin = stub
	exists := func(id string) bool {
		_, err := os.Stat(filepath.Join(root, SetPath(id)))
		return err == nil
	}

	stuck, expired, latest := set(1, true), set(2, true), set(3, true)
	for _, s := range []SetInfo{stuck, expired, latest} {
		writeCompleteSet(t, root, s)
	}
	t.Setenv("TEST_STUCK_SET", stuck.ID)
	_, err = r.ApplyRetention(ctx, config.Retention{Daily: 1}, false, nil)
	if err == nil || !strings.Contains(err.Error(), stuck.ID) {
		t.Fatalf("ApplyRetention: err = %v, want one naming %s", err, stuck.ID)
	}
	if !exists(stuck.ID) || exists(expired.ID) || !exists(latest.ID) {
		t.Fatal("ApplyRetention: want the stuck and the latest set left, and nothing else")
	}

	var incomplete []SetInfo
	for day := 1; day <= 2; day++ {
		s := setAt(time.Date(2026, 10, day, 3, 0, 0, 0, time.UTC), false)
		incomplete = append(incomplete, s)
		if err := os.MkdirAll(filepath.Join(root, SetPath(s.ID)), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFixture(t, filepath.Join(root, SetPath(s.ID), MarkerName), Marker{SetID: s.ID, Created: s.Time, Tool: "gokupper test"})
	}
	t.Setenv("TEST_STUCK_SET", incomplete[0].ID)
	n, err := r.PruneIncomplete(ctx, config.Retention{}, false, nil)
	if err == nil || n != 1 || !exists(incomplete[0].ID) || exists(incomplete[1].ID) {
		t.Fatalf("PruneIncomplete = %d, %v", n, err)
	}
}
