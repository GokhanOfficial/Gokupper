package discover

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gokupper/internal/config"
	"gokupper/internal/model"
)

// Archives are created with tar --one-file-system, so a filesystem mounted below a source is
// left out. Discovery reports each of them that no other source archives.

// mountInfoPath and deviceOf are variables so tests can describe mounts without creating them.
var (
	mountInfoPath = "/proc/self/mountinfo"
	deviceOf      = func(p string) (uint64, bool) { dev, _, ok := devIno(p); return dev, ok }
)

// kernelFS lists filesystem types that hold no data, wherever they are mounted (a chroot below
// a project has its own /proc).
var kernelFS = map[string]bool{
	"autofs": true, "binfmt_misc": true, "bpf": true, "cgroup": true, "cgroup2": true, "configfs": true,
	"debugfs": true, "devpts": true, "devtmpfs": true, "efivarfs": true, "fusectl": true, "hugetlbfs": true,
	"mqueue": true, "nsfs": true, "proc": true, "pstore": true, "rpc_pipefs": true, "securityfs": true,
	"sysfs": true, "tracefs": true,
}

// pseudoMount lists host directories that are never part of a backup.
func pseudoMount(p string) bool {
	for _, dir := range []string{"/proc", "/sys", "/dev", "/run"} {
		if within(dir, p) {
			return true
		}
	}
	return false
}

func unescapeMountPoint(s string) string {
	return strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace(s)
}

// readMounts returns the mount points that can hold data, parents first.
func readMounts() ([]string, error) {
	b, err := os.ReadFile(mountInfoPath)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		// "36 35 98:0 /root /mount/point opts [optional...] - fstype source superopts"
		left, right, ok := strings.Cut(line, " - ")
		f, fs := strings.Fields(left), strings.Fields(right)
		if !ok || len(f) < 5 || len(fs) == 0 {
			continue
		}
		mp := unescapeMountPoint(f[4])
		if seen[mp] || kernelFS[fs[0]] || pseudoMount(mp) {
			continue
		}
		seen[mp] = true
		out = append(out, mp)
	}
	sort.Strings(out)
	return out, nil
}

// skippedMounts returns the topmost mount points below root that tar does not enter. They are
// spelled relative to root as given, even when root is reached through a symlink. A mount of the
// same filesystem (mount --bind) is entered and therefore not listed.
func skippedMounts(root string, mounts []string) []string {
	real := canon(root)
	dev, ok := deviceOf(root)
	if !ok {
		return nil // the source itself is gone; archiving it reports that
	}
	var out []string
	below := func(mp string) bool { // below a mount that is already listed
		for _, o := range out {
			if within(o, mp) {
				return true
			}
		}
		return false
	}
	for _, mp := range mounts {
		if mp == real || !within(real, mp) || below(mp) {
			continue
		}
		// An unreadable mount point (stale NFS, FUSE of another user) is not archived either.
		if d, ok := deviceOf(mp); ok && d == dev {
			continue
		}
		out = append(out, mp)
	}
	for i, mp := range out {
		rel, _ := filepath.Rel(real, mp)
		out[i] = filepath.Join(root, rel)
	}
	return out
}

// NestedMounts returns the mount points below s that its archive misses and that no exclusion
// asks for.
func NestedMounts(s *model.Source, cfg *config.Config) ([]string, error) {
	mounts, err := readMounts()
	if err != nil {
		return nil, err
	}
	return nestedMounts(s, cfg, mounts), nil
}

func nestedMounts(s *model.Source, cfg *config.Config, mounts []string) []string {
	var out []string
	for _, mp := range skippedMounts(s.Path, mounts) {
		excluded := false
		for _, e := range append(append([]string{}, s.Excludes...), cfg.Exclude.Paths...) {
			if e != "" && within(e, mp) {
				excluded = true
			}
		}
		// Volumes are archived without the global directory name exclusions.
		if s.Kind != model.KindVolume {
			rel, _ := filepath.Rel(s.Path, mp)
			for _, part := range strings.Split(rel, "/") {
				for _, name := range cfg.Exclude.Dirnames {
					if part == name {
						excluded = true
					}
				}
			}
		}
		if !excluded {
			out = append(out, mp)
		}
	}
	return out
}

// checkNestedMounts returns one source in state requires_configuration for every nested mount
// that would otherwise be lost silently, and records all known ones in inv.NestedMounts.
func checkNestedMounts(inv *Inventory, cfg *config.Config, mounts []string) []*model.Source {
	sameDir := func(a, b string) bool {
		d1, i1, ok1 := devIno(a)
		d2, i2, ok2 := devIno(b)
		return filepath.Clean(a) == filepath.Clean(b) || (ok1 && ok2 && d1 == d2 && i1 == i2)
	}
	// owner names whatever is responsible for the content of a mount: a source rooted there
	// (whose own state then decides about completeness), or a per-child host directory.
	owner := func(mp string) string {
		for _, s := range inv.Sources {
			switch s.Kind {
			case model.KindProject, model.KindBind, model.KindVolume:
				if sameDir(s.Path, mp) {
					return s.ID
				}
			}
		}
		for _, h := range cfg.HostDirs {
			if sameDir(h.Path, mp) {
				return "host_dirs " + h.Path
			}
		}
		return ""
	}
	inv.NestedMounts = map[string]bool{}
	reported := map[string]bool{}
	var gaps []*model.Source
	for _, s := range inv.Sources {
		if s.State != model.StateDetected {
			continue
		}
		switch s.Kind {
		case model.KindProject, model.KindBind, model.KindVolume:
		default:
			continue
		}
		for _, mp := range nestedMounts(s, cfg, mounts) {
			inv.NestedMounts[mp] = true
			if o := owner(mp); o != "" {
				s.Note("nested mount " + mp + " is archived separately (" + o + ")")
				continue
			}
			s.Note("nested mount " + mp + " is NOT part of this archive")
			if reported[mp] {
				continue
			}
			reported[mp] = true
			gaps = append(gaps, &model.Source{Kind: model.KindBind, Name: filepath.Base(mp), Path: mp, Group: s.Group,
				State: model.StateRequiresConfig, Meta: map[string]string{"nested_in": s.ID},
				Reason: fmt.Sprintf("NESTED_MOUNT: %s is a separate filesystem below %s and is not archived with it; add it to host_dirs to back it up, or to exclude.paths to leave it out", mp, s.Path)})
		}
	}
	return gaps
}
