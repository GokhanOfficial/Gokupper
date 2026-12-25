package restore

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"gokupper/internal/dbs"
	"gokupper/internal/dockerx"
	"gokupper/internal/model"
	"gokupper/internal/rclone"
	"gokupper/internal/repo"
	"gokupper/internal/sysutil"
)

var inventoryRules = Rules{Exact: []string{"inventory.json", "containers.json", "volumes.json", "networks.json", "images.json"}}

// loadSetInventory loads the Docker inventory of the selected set.
func (e *Engine) loadSetInventory(ctx context.Context) error {
	for _, r := range e.man.Results {
		if r.Source.Kind == model.KindDockerInventory && r.Archive != nil {
			return e.loadInventory(ctx, r.Archive)
		}
	}
	return errors.New("the set has none")
}

func (e *Engine) restoreInventory(ctx context.Context, r model.SourceResult) error {
	stage := filepath.Join(e.Home, "state", "restored-docker-inventory")
	if err := e.extractVerified(ctx, r, inventoryRules, stage); err != nil {
		return err
	}
	e.pf("restored Docker inventory: %s\n", stage)
	return nil
}

// loadInventory reads the backed-up container and dependency metadata.
func (e *Engine) loadInventory(ctx context.Context, rec *model.ArchiveRecord) error {
	f, err := e.fetch(ctx, rec)
	if err != nil {
		return err
	}
	defer f.Remove()
	if _, err := ValidateArchive(f.Name(), inventoryRules); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(e.Tmp.Dir, "inv")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	files, err := ExtractEntries(f.Name(), dir, "inventory.json", "containers.json", "volumes.json")
	if err != nil {
		return err
	}
	var doc invDoc
	b, err := os.ReadFile(files["inventory.json"])
	if err != nil {
		return fmt.Errorf("read inventory.json: %w", err)
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return fmt.Errorf("parse inventory.json: %w", err)
	}
	b, err = os.ReadFile(files["containers.json"])
	if err != nil {
		return fmt.Errorf("read containers.json: %w", err)
	}
	e.conts, err = dockerx.ParseContainers(ctx, b, nil)
	if err != nil {
		return fmt.Errorf("parse containers.json: %w", err)
	}
	e.vols = map[string]dockerx.Volume{}
	if p := files["volumes.json"]; p != "" {
		if b, err = os.ReadFile(p); err != nil {
			return fmt.Errorf("read volumes.json: %w", err)
		}
		vols, err := dockerx.ParseVolumes(b)
		if err != nil {
			return fmt.Errorf("parse volumes.json: %w", err)
		}
		for _, v := range vols {
			e.vols[v.Name] = v
		}
	}
	e.inv = &doc
	return nil
}

// composeCommand renders the equivalent shell command for a container's project, so the
// operator can repeat it verbatim.
func (e *Engine) composeCommand(name string) string {
	for _, c := range e.conts {
		if c.Name != name || c.ComposeProject == "" {
			continue
		}
		args := []string{"docker", "compose", "-p", c.ComposeProject, "--project-directory", c.ComposeDir}
		for _, f := range c.ComposeFiles {
			args = append(args, "-f", f)
		}
		args = append(args, "up", "-d")
		if c.ComposeService != "" {
			args = append(args, c.ComposeService)
		}
		return strings.Join(args, " ")
	}
	return "docker start " + name
}

// createDocker recreates compose projects (create, not start) so networks and named volumes get
// the right names. The volumes with an archive exist and are filled already, except anonymous ones.
func (e *Engine) createDocker(ctx context.Context) error {
	if e.inv == nil || e.opts.SourceID != "" {
		return nil
	}
	type proj struct {
		dir   string
		files []string
	}
	projects := map[string]*proj{}
	for _, c := range e.conts {
		if c.ComposeProject == "" {
			e.manual = append(e.manual, fmt.Sprintf("container %s (image %s) was not created by Docker Compose; recreate it manually (inventory is in the set's recovery/docker-inventory archive)", c.Name, c.Image))
			continue
		}
		if err := validProjectName(c.ComposeProject); err != nil {
			e.manual = append(e.manual, fmt.Sprintf("container %s was not created: %v", c.Name, err))
			continue
		}
		if projects[c.ComposeProject] == nil {
			projects[c.ComposeProject] = &proj{dir: c.ComposeDir, files: c.ComposeFiles}
		}
	}
	names := make([]string, 0, len(projects))
	for n := range projects {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return nil
	}
	recreated := map[string]bool{}
	for _, n := range names {
		recreated[n] = true
	}
	if err := e.createExternalVolumes(ctx, recreated); err != nil {
		return err
	}
	before, err := e.observeVolumes(ctx)
	if err != nil {
		return err
	}
	after := context.WithoutCancel(ctx) // Ctrl+C must not hide what compose has created
	var failures []error
	for _, n := range names {
		p := projects[n]
		// Values are attached with "=" so a leading dash can never be read as
		// another docker flag.
		args := []string{"compose", "-p=" + n, "--project-directory=" + p.dir}
		for _, f := range p.files {
			args = append(args, "-f="+f)
		}
		e.pf("[docker] compose create %s\n", n)
		// Without a terminal, compose never recreates a volume that differs from its file.
		_, err := e.D.Run(ctx, append(slices.Clone(args), "create", "--no-recreate")...)
		// Also after a failure: later nobody can tell image files from user data.
		if rerr := e.recordNewVolumes(after, before); rerr != nil {
			failures = append(failures, rerr)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("compose project %s could not be created: %w", n, err))
			e.manual = append(e.manual, fmt.Sprintf("compose project %s: run `docker compose -p %s --project-directory %s create` after fixing the error above", n, n, p.dir))
			continue
		}
		e.reportComposeDifferences(ctx, n, args, before)
	}
	if err := e.checkVolumes(after, before); err != nil {
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

// validProjectName rejects project names docker would misparse or that could
// smuggle a second argv entry into the command line.
func validProjectName(name string) error {
	switch {
	case name == "":
		return errors.New("empty compose project name")
	case strings.HasPrefix(name, "-"):
		return fmt.Errorf("compose project name %q starts with a dash", name)
	case strings.ContainsAny(name, "\r\n"):
		return fmt.Errorf("compose project name %q contains a line break", name)
	}
	return nil
}

func (e *Engine) health(ctx context.Context, name string) error {
	deadline := time.Now().Add(time.Duration(e.Cfg.Restore.HealthTimeoutSeconds) * time.Second)
	for time.Now().Before(deadline) {
		out, err := e.D.Run(ctx, "inspect", "-f", "{{.State.Running}}|{{if .State.Health}}{{.State.Health.Status}}{{end}}", name)
		if err == nil {
			p := strings.Split(strings.TrimSpace(string(out)), "|")
			if p[0] == "true" && (len(p) < 2 || p[1] == "" || p[1] == "healthy") {
				return nil
			}
		}
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return fmt.Errorf("container %s not running/healthy within %ds", name, e.Cfg.Restore.HealthTimeoutSeconds)
}

// startDatabases starts DB containers after any Redis datasets have been restored.
func (e *Engine) startDatabases(ctx context.Context, rs []model.SourceResult) error {
	seen := map[string]bool{}
	var failures []error
	for _, r := range rs {
		c := r.Source.Container
		if seen[c] || c == "" {
			continue
		}
		seen[c] = true
		if _, err := e.D.Run(ctx, "start", c); err != nil {
			failures = append(failures, fmt.Errorf("cannot start database container %s: %w", c, err))
			e.manual = append(e.manual, fmt.Sprintf("database container %s did not start; start it with `%s`, then re-run the database restore", c, e.composeCommand(c)))
			continue
		}
		if err := e.health(ctx, c); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (e *Engine) instanceFor(ctx context.Context, r model.SourceResult) (*dbs.Instance, error) {
	out, err := e.D.Run(ctx, "inspect", r.Source.Container)
	if err != nil {
		return nil, fmt.Errorf("container %s does not exist on this host: %w", r.Source.Container, err)
	}
	cs, err := dockerx.ParseContainers(ctx, out, nil)
	if err != nil || len(cs) != 1 {
		return nil, errors.New("cannot inspect container")
	}
	c := &cs[0]
	return &dbs.Instance{C: c, Kind: r.Source.DBType, DataDirs: dbs.DataDirsFor(c, r.Source.DBType)}, nil
}

// entrypointRe matches the init script of the official database images in `docker top` output.
// While it runs, the server that answers is a temporary one about to be stopped, and the
// databases it lists are incomplete. Afterwards the script has exec'd the real server.
var entrypointRe = regexp.MustCompile(`sh \S*docker-entrypoint\.sh`)

// readyInstance waits until the database server of r answers. Redis is restored before its
// container starts, so it is returned as is.
func (e *Engine) readyInstance(ctx context.Context, r model.SourceResult) (*dbs.Instance, error) {
	in, err := e.instanceFor(ctx, r)
	if err != nil || in.Kind == dbs.Redis || in.Kind == dbs.Valkey {
		return in, err
	}
	a := dbs.AdapterFor(in.Kind)
	env := &dbs.Env{D: e.D, Cfg: e.Cfg}
	deadline := time.Now().Add(time.Duration(e.Cfg.Restore.HealthTimeoutSeconds) * time.Second)
	for {
		expired := time.Now().After(deadline)
		// A probe that succeeds after the script is gone has reached the real server. Without
		// `docker top`, or with an image whose script never exits, the probe alone decides.
		if !e.initialized[r.Source.Container] {
			top, _ := e.D.Run(ctx, "top", r.Source.Container)
			e.initialized[r.Source.Container] = expired || !entrypointRe.Match(top)
		}
		if e.initialized[r.Source.Container] {
			if in2, _ := e.instanceFor(ctx, r); in2 != nil {
				in = in2
			}
			if err = a.Probe(ctx, env, in); err == nil {
				return in, nil
			}
		}
		if expired {
			return nil, fmt.Errorf("database not ready/accessible: %w", err)
		}
		select {
		case <-time.After(3 * time.Second):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// checkImportedDatabases looks at the dumps that an earlier run has imported. A database that is gone
// is imported again. One without content proves nothing and is reported. Accounts are never applied
// again: that would undo every password that was changed since.
func (e *Engine) checkImportedDatabases(ctx context.Context, rs []model.SourceResult) error {
	env := &dbs.Env{D: e.D, Cfg: e.Cfg}
	lost := map[string]bool{}
	for _, r := range rs {
		s := r.Source
		if !e.done[s.ID] || isAccounts(s) {
			continue
		}
		in, err := e.readyInstance(ctx, r)
		if err != nil {
			return err
		}
		var found string
		exists := slices.ContainsFunc(in.DBs, func(db dbs.DBInfo) bool { return db.Name == s.DBName })
		if s.Kind == model.KindRedis && in.C.Running {
			exists = true
			found, err = dbs.RedisKeyspace(ctx, env, in)
		} else if exists || s.Kind == model.KindRedis {
			found, err = dbs.AdapterFor(in.Kind).Occupied(ctx, env, in, dbs.DBInfo{Name: s.DBName})
			exists = exists || found != "" || err != nil
		}
		switch {
		case !exists:
			e.pf("  the restored database %s/%s is gone; restoring it again\n", s.Container, s.DBName)
			delete(e.done, s.ID)
			lost[s.Container] = true
		case err != nil:
			e.unverified[s.ID] = "not verified: it was imported by an earlier run, but its content cannot be checked: " + err.Error()
		case found == "":
			e.unverified[s.ID] = "not verified: it was imported by an earlier run, but it is empty now"
		}
	}
	for _, r := range rs {
		if s := r.Source; lost[s.Container] && isAccounts(s) && e.done[s.ID] {
			e.manualOnce(fmt.Sprintf("the accounts of database container %s were restored by an earlier run and are not applied again, because that would undo password changes; if they are missing, run `gokupper restore --set %s --source %s --overwrite`", s.Container, e.man.SetID, s.ID))
		}
	}
	return nil
}

func isAccounts(s model.Source) bool {
	return s.Kind == model.KindPostgresGlobals || s.Kind == model.KindMySQLUsers
}

const needsOverwrite = "inspect it, then pass --overwrite to replace its data (existing files are replaced too)"

// checkDatabaseTargets refuses to import into databases that already hold data unless
// --overwrite was given: every import starts by dropping what is there.
func (e *Engine) checkDatabaseTargets(ctx context.Context, rs []model.SourceResult) error {
	if e.opts.Overwrite {
		return nil
	}
	// Databases this restore already imported are not somebody else's data.
	ours := map[[2]string]bool{}
	for _, r := range e.man.Results {
		if e.done[r.Source.ID] {
			ours[[2]string{r.Source.Container, r.Source.DBName}] = true
		}
	}
	env := &dbs.Env{D: e.D, Cfg: e.Cfg}
	ready := map[string]*dbs.Instance{}
	reported := map[string]bool{}
	var failures []error
	for _, r := range rs {
		if e.done[r.Source.ID] {
			continue
		}
		c := r.Source.Container
		in := ready[c]
		if in == nil {
			var err error
			if in, err = e.readyInstance(ctx, r); err != nil {
				return fmt.Errorf("%s: %w", c, err)
			}
			ready[c] = in
		}
		targets := []dbs.DBInfo{{Name: r.Source.DBName}}
		if r.Source.Kind == model.KindPostgresGlobals || r.Source.Kind == model.KindMySQLUsers {
			// Accounts are shared by the whole server and replaying them resets passwords.
			targets = in.DBs
		}
		for _, db := range targets {
			name := c + "/" + db.Name
			if ours[[2]string{c, db.Name}] || reported[name] {
				continue
			}
			found, err := dbs.AdapterFor(in.Kind).Occupied(ctx, env, in, db)
			if err != nil {
				found = "unknown content, check failed: " + err.Error()
			}
			if found != "" {
				reported[name] = true
				failures = append(failures, fmt.Errorf("database %s is not empty (%s)", name, found))
			}
		}
	}
	if len(failures) > 0 {
		failures = append(failures, errors.New(needsOverwrite))
	}
	return errors.Join(failures...)
}

func (e *Engine) restoreDB(ctx context.Context, r model.SourceResult) error {
	in, err := e.readyInstance(ctx, r)
	if err != nil {
		return err
	}
	a := dbs.AdapterFor(in.Kind)
	env := &dbs.Env{D: e.D, Cfg: e.Cfg}
	if in.Kind == dbs.Postgres {
		if err := dbs.CheckPGVersion(r.Source.Meta["major"], in.Major); err != nil {
			return err
		}
	}
	f, err := e.fetch(ctx, r.Archive)
	if err != nil {
		return err
	}
	defer f.Remove()
	entry := a.DumpEntry()
	if r.Source.Kind == model.KindPostgresGlobals || r.Source.Kind == model.KindMySQLUsers {
		entry = a.GlobalsEntry()
	}
	if _, err := ValidateArchive(f.Name(), Rules{Exact: []string{"meta.json", entry}}); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(e.Tmp.Dir, "db")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	files, err := ExtractEntries(f.Name(), dir, entry)
	if err != nil || files[entry] == "" {
		return fmt.Errorf("dump entry missing: %v", err)
	}
	rd, err := os.Open(files[entry])
	if err != nil {
		return err
	}
	defer rd.Close()
	// Loading a dump into a live server is not atomic: journal the destructive
	// phase first so an interrupted run is never reported as a clean one.
	alreadyMarked, err := e.recordExtraction(r.Source.ID, true)
	if err != nil {
		return err
	}
	switch r.Source.Kind {
	case model.KindPostgresGlobals, model.KindMySQLUsers:
		if err := a.RestoreGlobals(ctx, env, in, rd); err != nil {
			return err
		}
	default:
		if err := a.RestoreDB(ctx, env, in, dbs.DBInfo{Name: r.Source.DBName, Owner: r.Source.Meta["owner"]}, rd); err != nil {
			return err
		}
	}
	if !alreadyMarked {
		_, _ = e.recordExtraction(r.Source.ID, false)
	}
	return nil
}

// startApps starts the remaining containers (running at backup time) in dependency order.
func (e *Engine) startApps(ctx context.Context, databases []model.SourceResult) error {
	if e.inv == nil || e.opts.SourceID != "" {
		return nil
	}
	dbNames := map[string]bool{}
	for _, r := range databases {
		dbNames[r.Source.Container] = true
	}
	var want []string
	for _, c := range e.conts {
		if c.Running && c.ComposeProject != "" && !dbNames[c.Name] && !e.absent[c.Name] {
			want = append(want, c.Name)
		}
	}
	deps := map[string][]string{}
	for _, d := range e.inv.Deps {
		deps[d.From] = append(deps[d.From], d.To)
	}
	for _, n := range topo(want, deps) {
		if _, err := e.D.Run(ctx, "start", n); err != nil {
			e.manual = append(e.manual, fmt.Sprintf("application container %s did not start; start it with `%s`", n, e.composeCommand(n)))
			return fmt.Errorf("cannot start %s: %w", n, err)
		}
		if err := e.health(ctx, n); err != nil {
			return err
		}
		e.pf("[start] %s healthy\n", n)
	}
	return nil
}

// topo orders names so that dependencies come first (cycles are broken deterministically).
func topo(names []string, deps map[string][]string) []string {
	sort.Strings(names)
	in := map[string]bool{}
	for _, n := range names {
		in[n] = true
	}
	var out []string
	state := map[string]int{}
	var visit func(string)
	visit = func(n string) {
		if state[n] != 0 {
			return
		}
		state[n] = 1
		ds := append([]string{}, deps[n]...)
		sort.Strings(ds)
		for _, d := range ds {
			if in[d] {
				visit(d)
			}
		}
		state[n] = 2
		out = append(out, n)
	}
	for _, n := range names {
		visit(n)
	}
	return out
}

// restoreConfig stages Gokupper's settings and systemd units without replacing the active config.
func (e *Engine) restoreConfig(ctx context.Context, r model.SourceResult) error {
	f, err := e.fetch(ctx, r.Archive)
	if err != nil {
		return err
	}
	defer f.Remove()
	members, err := ValidateArchive(f.Name(), Rules{Exact: []string{"config.json"}, Prefixes: []string{"systemd"}})
	if err != nil {
		return fmt.Errorf("config archive rejected: %w", err)
	}
	dir, err := os.MkdirTemp(e.Tmp.Dir, "cfg")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	files, err := ExtractEntries(f.Name(), dir, "config.json")
	if err != nil {
		return err
	}
	p := files["config.json"]
	if p == "" {
		return errors.New("config.json missing from config archive")
	}
	if members > 1 {
		if err := os.MkdirAll(filepath.Join(e.Home, "state"), 0o700); err != nil {
			return err
		}
		stage, err := unusedName(filepath.Join(e.Home, "state", "restored-systemd"))
		if err != nil {
			return err
		}
		if err := os.Mkdir(stage, 0o700); err != nil {
			return err
		}
		if err := e.tarExtract(ctx, r.Source.ID, f.Name(), stage, "--exclude=config.json"); err != nil {
			return err
		}
		e.manual = append(e.manual, "systemd units were extracted to "+stage+"; install with install.sh (re-run) then `gokupper apply-config`")
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	active := filepath.Join(e.Home, "config.json")
	dst := active
	if _, err := os.Lstat(active); err == nil {
		if dst, err = unusedName(active + ".restored"); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := sysutil.WriteFileAtomic(dst, data, 0o600); err != nil {
		return err
	}
	e.pf("restored config: %s\n", dst)
	if dst != active {
		e.manual = append(e.manual, "a config.json already exists; the backed-up one was written to "+dst)
	}
	return nil
}

// unusedName returns path, or path.2, path.3, ... when files of an earlier recovery are there.
func unusedName(path string) (string, error) {
	for n := 2; ; n++ {
		name := path
		if n > 2 {
			name = fmt.Sprintf("%s.%d", path, n-1)
		}
		if _, err := os.Lstat(name); errors.Is(err, os.ErrNotExist) {
			return name, nil
		} else if err != nil {
			return "", err
		}
	}
}

// ---- repository discovery without local config ----

// Discover finds the Gokupper repository. If several candidates exist the user must choose
// (interactive prompt) or pass --remote; the wrong target is never picked automatically.
func Discover(ctx context.Context, base *rclone.Client, remote, path string, in io.Reader, interactive bool, out io.Writer) (*rclone.Client, error) {
	var remotes []string
	if remote != "" {
		remotes = []string{rclone.NormalizeRemote(remote)}
	} else {
		var err error
		if remotes, err = base.ListRemotes(ctx); err != nil {
			return nil, fmt.Errorf("cannot list rclone remotes (is rclone configured?): %w", err)
		}
	}
	paths := []string{"gokupper"}
	if path != "" {
		paths = []string{path}
	}
	type cand struct{ remote, path string }
	var cands []cand
	for _, rm := range remotes {
		for _, p := range paths {
			c := base.At(rm, p)
			probe := []string{p}
			if path == "" {
				if ents, err := c.List(ctx, "", false); err == nil {
					for _, en := range ents {
						if en.IsDir && en.Name != "sets" && en.Name != "partial" {
							probe = append(probe, p+"/"+en.Name)
						}
					}
				}
			}
			for _, pp := range probe {
				cc := base.At(rm, pp)
				if _, err := cc.Stat(ctx, repo.LatestName); err == nil {
					cands = append(cands, cand{rm, pp})
				} else if _, err := cc.List(ctx, repo.SetsDir, false); err == nil {
					cands = append(cands, cand{rm, pp})
				}
			}
		}
	}
	switch len(cands) {
	case 0:
		return nil, errors.New("no Gokupper repository found; check the rclone config or pass --remote/--path")
	case 1:
	default:
		if !interactive {
			var l []string
			for _, c := range cands {
				l = append(l, c.remote+c.path)
			}
			return nil, fmt.Errorf("multiple Gokupper repositories found (%s); choose one with --remote (and --path)", strings.Join(l, ", "))
		}
		for i, c := range cands {
			fmt.Fprintf(out, "  %d) %s%s\n", i+1, c.remote, c.path)
		}
		fmt.Fprint(out, "choose repository number: ")
		line, _ := bufio.NewReader(in).ReadString('\n')
		var n int
		if _, err := fmt.Sscanf(strings.TrimSpace(line), "%d", &n); err != nil || n < 1 || n > len(cands) {
			return nil, errors.New("invalid selection")
		}
		cands = cands[n-1 : n]
	}
	return base.At(cands[0].remote, cands[0].path), nil
}
