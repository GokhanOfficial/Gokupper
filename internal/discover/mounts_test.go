package discover

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gokupper/internal/config"
	"gokupper/internal/model"
)

// fakeMounts creates the directories and presents each as a mount point. The value is the
// filesystem type; "bind" stands for a bind mount of the same filesystem.
func fakeMounts(t *testing.T, mounts map[string]string) {
	t.Helper()
	info, dev := "", map[string]uint64{}
	for mp, fs := range mounts {
		if err := os.MkdirAll(mp, 0o755); err != nil {
			t.Fatal(err)
		}
		if fs == "bind" {
			fs = "ext4"
		} else {
			dev[mp] = uint64(1000 + len(dev))
		}
		info += fmt.Sprintf("36 35 0:32 / %s rw,relatime shared:1 - %s src rw\n", strings.ReplaceAll(mp, " ", `\040`), fs)
	}
	p := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(p, []byte(info), 0o600); err != nil {
		t.Fatal(err)
	}
	oldInfo, oldDev := mountInfoPath, deviceOf
	t.Cleanup(func() { mountInfoPath, deviceOf = oldInfo, oldDev })
	mountInfoPath = p
	deviceOf = func(p string) (uint64, bool) {
		for d := canon(p); d != "/"; d = filepath.Dir(d) {
			if n, ok := dev[d]; ok {
				return n, true
			}
		}
		return 1, true
	}
}

func gaps(inv *Inventory) []string {
	var out []string
	for _, s := range inv.Sources {
		if s.State == model.StateRequiresConfig && strings.HasPrefix(s.Reason, "NESTED_MOUNT: ") {
			out = append(out, s.Path)
		}
	}
	slices.Sort(out)
	return out
}

func TestNestedMountsRequireADecision(t *testing.T) {
	root := tempRoot(t)
	apps := filepath.Join(root, "apps")
	p := func(rel string) string { return filepath.Join(apps, rel) }
	fakeMounts(t, map[string]string{
		p("one"):                  "ext4", // a project of its own, not nested
		p("one/practice copy"):    "tmpfs",
		p("one/data"):             "ext4",
		p("one/data-2"):           "ext4", // sorts between data and data/deeper
		p("one/data/deeper"):      "ext4", // belongs to whoever archives data
		p("one/chroot/proc"):      "proc",
		p("one/same-fs"):          "bind", // tar enters it
		p("one/lib/node_modules"): "ext4",
	})
	elsewhere := filepath.Join(root, "db") // unrelated container bind mount required by buildInv
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatal(err)
	}
	discover := func(mutate func(*config.Config)) *Inventory {
		return buildInv(t, elsewhere, apps, "ok", func(c *config.Config) {
			c.Exclude.Dirnames = []string{"node_modules"}
			if mutate != nil {
				mutate(c)
			}
		})
	}
	want := []string{p("one/data"), p("one/data-2"), p("one/practice copy")}
	inv := discover(nil)
	if got := gaps(inv); !slices.Equal(got, want) {
		t.Fatalf("reported %v, want %v", got, want)
	}
	parent := sourcesWithPath(inv, model.KindProject, p("one"))
	if len(parent) != 1 || parent[0].State != model.StateDetected {
		t.Fatalf("the project itself must still be archived: %+v", parent)
	}
	for _, s := range inv.Sources {
		if s.State == model.StateRequiresConfig && (!s.Required() || s.Meta["nested_in"] != parent[0].ID) {
			t.Errorf("%s would not make the set incomplete: %+v", s.Path, s)
		}
	}

	// Each way of deciding settles exactly the mounts it names.
	inv = discover(func(c *config.Config) {
		c.Exclude.Paths = []string{p("one/practice copy")}
		c.Exclude.Projects = map[string][]string{"one": {"data-2"}}
		c.HostDirs = append(c.HostDirs, config.HostDir{Path: p("one/data"), Mode: "whole"})
	})
	if got, want := gaps(inv), []string{p("one/data/deeper")}; !slices.Equal(got, want) {
		t.Fatalf("after configuration: reported %v, want %v", got, want)
	}
	inv = discover(func(c *config.Config) {
		c.Exclude.Paths = []string{p("one/practice copy"), p("one/data-2")}
		c.HostDirs = append(c.HostDirs, config.HostDir{Path: p("one/data"), Mode: "per-child"})
	})
	if got := gaps(inv); len(got) != 0 {
		t.Fatalf("a per-child host directory covers the mount and its children: %v", got)
	}
}

// A container's bind mount below a project used to count as covered by that project even when it
// was on another filesystem, which tar skips: the data was in no archive at all.
func TestBindMountOnNestedFilesystemGetsItsOwnSource(t *testing.T) {
	root := tempRoot(t)
	apps := filepath.Join(root, "apps")
	data := filepath.Join(apps, "one", "pgdata")
	fakeMounts(t, map[string]string{data: "ext4"})

	inv := buildInv(t, data, apps, "ok", nil)
	bind := sourcesWithPath(inv, model.KindBind, data)
	if len(bind) != 1 || bind[0].State != model.StateProtected || bind[0].Meta["covered_by"] != "app-db" {
		t.Fatalf("dumped data directory: %+v", bind)
	}
	if got := gaps(inv); len(got) != 0 {
		t.Fatalf("covered by the native dump, yet reported: %v", got)
	}

	// The mount holds more than the data directory: the rest is still missing.
	sub := filepath.Join(data, "cluster")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	inv = buildInv(t, sub, apps, "ok", nil)
	if got := gaps(inv); !slices.Equal(got, []string{data}) {
		t.Fatalf("reported %v, want %v", got, []string{data})
	}
}
