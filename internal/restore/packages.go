package restore

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
)

// Tools a restore may need on the host. toolCompose means the Docker Compose v2
// plugin (`docker compose version`), never the standalone v1 binary.
const (
	toolTar     = "tar"
	toolDocker  = "docker"
	toolSQLite3 = "sqlite3"
	toolCompose = "docker-compose"
)

// pkgManager describes how one distribution's package manager installs the
// tools a restore needs. Package lists are ordered candidates: the first one the
// manager can actually provide is used.
type pkgManager struct {
	Name      string              // executable that installs
	Args      []string            // arguments placed before the package list
	Refresh   []string            // arguments that refresh the package lists first, if needed
	ProbeBin  string              // executable that reports package availability
	ProbeArgs []string            // arguments placed before a package name
	Package   map[string][]string // tool -> candidate package names, preferred first
}

// pkgManagers lists the supported package managers in preference order.
func pkgManagers() []pkgManager {
	return []pkgManager{
		{
			Name: "apt-get",
			Args: []string{"install", "-y"},
			// A fresh DR host ships without /var/lib/apt/lists, so apt-cache show
			// and apt-get install both fail until the lists are fetched once.
			Refresh:   []string{"update"},
			ProbeBin:  "apt-cache",
			ProbeArgs: []string{"show"},
			Package: map[string][]string{
				toolTar:     {"tar"},
				toolDocker:  {"docker.io"},
				toolSQLite3: {"sqlite3"},
				// Compose v2 is shipped as a CLI plugin, not by the v1 package.
				toolCompose: {"docker-compose-v2", "docker-compose-plugin"},
			},
		},
		{
			Name:      "dnf",
			Args:      []string{"install", "-y"},
			ProbeBin:  "dnf",
			ProbeArgs: []string{"--quiet", "info"},
			Package: map[string][]string{
				toolTar:     {"tar"},
				toolDocker:  {"docker-ce", "docker"},
				toolSQLite3: {"sqlite"},
				toolCompose: {"docker-compose-plugin"},
			},
		},
		{
			Name:      "yum",
			Args:      []string{"install", "-y"},
			ProbeBin:  "yum",
			ProbeArgs: []string{"--quiet", "info"},
			Package: map[string][]string{
				toolTar:     {"tar"},
				toolDocker:  {"docker-ce", "docker"},
				toolSQLite3: {"sqlite"},
				toolCompose: {"docker-compose-plugin"},
			},
		},
		{
			Name:      "zypper",
			Args:      []string{"install", "-y"},
			ProbeBin:  "zypper",
			ProbeArgs: []string{"--quiet", "info"},
			Package: map[string][]string{
				toolTar:     {"tar"},
				toolDocker:  {"docker"},
				toolSQLite3: {"sqlite3"},
				toolCompose: {"docker-compose"},
			},
		},
		{
			Name: "pacman",
			// -Sy refreshes the package databases in the same step: an image that
			// was never synced cannot resolve a package name at all.
			Args:      []string{"-Sy", "--noconfirm"},
			ProbeBin:  "pacman",
			ProbeArgs: []string{"-Si"},
			Package: map[string][]string{
				toolTar:     {"tar"},
				toolDocker:  {"docker"},
				toolSQLite3: {"sqlite"},
				toolCompose: {"docker-compose"},
			},
		},
	}
}

// detectPkgManager returns the first package manager the host actually has.
// look is injected (exec.LookPath in production) so tests can drive every distro.
func detectPkgManager(look func(string) (string, error)) (pkgManager, bool) {
	for _, pm := range pkgManagers() {
		if look == nil {
			break
		}
		if _, err := look(pm.Name); err == nil {
			return pm, true
		}
	}
	return pkgManager{}, false
}

// planned returns the preferred package name for each tool without probing the
// host; used for dry-run plans where nothing may be executed.
func (pm pkgManager) planned(tools []string) []string {
	sorted := append([]string{}, tools...)
	sort.Strings(sorted)
	var out []string
	for _, t := range sorted {
		if c := pm.Package[t]; len(c) > 0 {
			out = append(out, c[0])
		}
	}
	return out
}

// available reports whether the manager can install pkg. A manager without a
// probe binary is assumed to know every mapped package.
func (pm pkgManager) available(ctx context.Context, pkg string) bool {
	if pm.ProbeBin == "" {
		return true
	}
	args := append(append([]string{}, pm.ProbeArgs...), pkg)
	return exec.CommandContext(ctx, pm.ProbeBin, args...).Run() == nil
}

// resolvePackages picks, for every tool, the first package candidate the manager
// can install. Tools without a usable candidate are reported instead of guessed.
func (pm pkgManager) resolvePackages(ctx context.Context, tools []string) ([]string, error) {
	sorted := append([]string{}, tools...)
	sort.Strings(sorted)
	var pkgs, unresolved []string
	for _, t := range sorted {
		cands := pm.Package[t]
		if len(cands) == 0 {
			unresolved = append(unresolved, t)
			continue
		}
		picked := ""
		for _, c := range cands {
			if len(cands) == 1 || pm.available(ctx, c) {
				picked = c
				break
			}
		}
		if picked == "" {
			unresolved = append(unresolved, t+" (tried "+strings.Join(cands, ", ")+")")
			continue
		}
		pkgs = append(pkgs, picked)
	}
	if len(unresolved) > 0 {
		return nil, fmt.Errorf("%s cannot provide: %s", pm.Name, strings.Join(unresolved, ", "))
	}
	return pkgs, nil
}

// installArgs builds the full command line for installing pkgs.
func (pm pkgManager) installArgs(pkgs []string) []string {
	return append(append([]string{}, pm.Args...), pkgs...)
}

// refreshArgs is the command line that refreshes the package lists, empty when
// the manager needs no separate step before a probe or an install.
func (pm pkgManager) refreshArgs() []string {
	if pm.Name == "" || len(pm.Refresh) == 0 {
		return nil
	}
	return append([]string{pm.Name}, pm.Refresh...)
}

// refresh fetches the package lists once so probes and installs can resolve
// names. It returns the command line it ran (empty when nothing was needed).
func (pm pkgManager) refresh(ctx context.Context) (string, error) {
	argv := pm.refreshArgs()
	if len(argv) == 0 {
		return "", nil
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return strings.Join(argv, " "), fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
	}
	return strings.Join(argv, " "), nil
}

// hostMissing reports the tools of need that are absent, plus the Compose v2
// plugin when needCompose is set. It is used before and after an installation so
// a silently failed install cannot be mistaken for success.
func hostMissing(need map[string]bool, needCompose bool) []string {
	var missing []string
	for t := range need {
		if _, err := exec.LookPath(t); err != nil {
			missing = append(missing, t)
		}
	}
	if needCompose {
		if _, err := exec.LookPath("docker"); err == nil {
			if err := exec.Command("docker", "compose", "version").Run(); err != nil {
				missing = append(missing, toolCompose)
			}
		}
	}
	sort.Strings(missing)
	return missing
}
