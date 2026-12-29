package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"gokupper/internal/backup"
	"gokupper/internal/config"
	"gokupper/internal/discover"
	"gokupper/internal/dockerx"
	"gokupper/internal/model"
	"gokupper/internal/rclone"
	"gokupper/internal/repo"
	"gokupper/internal/restore"
	"gokupper/internal/status"
	"gokupper/internal/sysutil"
	"gokupper/internal/update"
)

// version is the release version of this build; -ldflags "-X main.version=1.2.3" overrides it.
var version = "dev"

// updateRepo is the compiled-in release source for the self updater. Precedence at runtime is
// --repo, then update.repo in config.json, then this value.
var updateRepo = "GokhanOfficial/Gokupper"

const usage = `gokupper - automated Linux backup & disaster recovery

Usage: gokupper <command> [options]

Commands:
  backup [--dry-run] [--source ID] [--ignore-journal]
                                     create a full backup set (a single --source never updates latest.json)
  discover [--json] [--no-probe] [--suggest-excludes]
                                     show what would be protected, without backing up
  restore [options]                  disaster recovery from the latest complete set
      --latest --set ID --source ID --dry-run --resume --remote R --path P --yes
      --install-deps --files-only --overwrite --rclone-config FILE
      --root DIR (rehearsal: files only, requires --files-only)
      --allow-incomplete (with --set: accept a set whose backup did not complete)
      exit code 3: nothing failed, but the set has no archive of some sources
  list                               list backup sets, full sets first, then partial ones
  status                             print status.json
  verify [--latest] [--set ID] [--quick]   verify a set against its checksums
  retention [--dry-run]              apply the GFS retention policy
  doctor                             check tools, Docker, rclone, disk and backupability
  apply-config                       apply schedule.on_calendar to the systemd timers
  update [options]                   install a release over this binary
      --check --dry-run --version TAG --force --yes --repo OWNER/REPO
      --channel stable|prerelease --prefix DIR --wait DURATION
  version | help
`

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	var err error
	switch cmd {
	case "backup":
		err = cmdBackup(ctx, args)
	case "discover":
		err = cmdDiscover(ctx, args)
	case "restore":
		err = cmdRestore(ctx, args)
	case "list":
		err = cmdList(ctx, args)
	case "status":
		err = cmdStatus()
	case "verify":
		err = cmdVerify(ctx, args)
	case "retention":
		err = cmdRetention(ctx, args)
	case "doctor":
		err = cmdDoctor(ctx)
	case "apply-config":
		err = cmdApply(ctx)
	case "update":
		err = cmdUpdate(ctx, args)
	case "version", "--version":
		fmt.Println("gokupper", version)
	case "help", "--help", "-h":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", sysutil.Redact(err.Error()))
		os.Exit(1)
	}
}

type env struct {
	cfg  *config.Config
	home string
	rc   *rclone.Client
	log  *sysutil.Logger
	tmp  *sysutil.Tmp
	st   *status.Tracker
}

// close releases the log file an *env may own; every command that builds one defers it.
func (e *env) close() {
	if e != nil && e.log != nil {
		_ = e.log.Close()
	}
}

func setupEnvironment(readOnly bool) (*env, error) {
	home := config.Home()
	loadConfig := config.Load
	if readOnly {
		loadConfig = config.LoadReadOnly
	}
	cfg, _, err := loadConfig(config.Path())
	if err != nil {
		return nil, err
	}
	rc := rclone.New(cfg.Rclone.Remote, cfg.Rclone.Path, cfg.Rclone.ConfigFile, cfg.Rclone.ExtraFlags)
	rc.Retries = cfg.Timeouts.Retries
	rc.Backoff = time.Duration(cfg.Timeouts.BackoffSeconds) * time.Second
	e := &env{cfg: cfg, home: home, rc: rc}
	if readOnly {
		return e, nil
	}
	for _, d := range []string{"state", "logs", "tmp"} {
		if err := os.MkdirAll(filepath.Join(home, d), 0o700); err != nil {
			return nil, err
		}
	}
	tmp, err := sysutil.NewTmp(filepath.Join(home, "tmp"))
	if err != nil {
		return nil, err
	}
	e.tmp = tmp
	e.log = sysutil.NewLogger(filepath.Join(home, "logs"), 5<<20, os.Stderr)
	e.st = status.Load(filepath.Join(home, "status.json"), version, cfg.StatusHistory)
	return e, nil
}

func cmdBackup(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("backup", flag.ExitOnError)
	dry := fs.Bool("dry-run", false, "show the plan only")
	ignoreJournal := fs.Bool("ignore-journal", false, "ignore and clear stale recovery journal")
	var srcs multi
	fs.Var(&srcs, "source", "source ID (repeatable); creates a partial set")
	_ = fs.Parse(args)
	e, err := setupEnvironment(*dry)
	if err != nil {
		return err
	}
	defer e.close()
	if !*dry {
		lock, err := sysutil.AcquireLock(filepath.Join(e.home, "state", "gokupper.lock"))
		if err != nil {
			return err
		}
		defer lock.Release()
		// A run that finished while this one was starting has updated the file since setup.
		e.st = status.Load(e.st.Path, version, e.cfg.StatusHistory)
	}
	r := &backup.Runner{Cfg: e.cfg, Home: e.home, Version: version, RC: e.rc, Repo: repoOf(e, e.rc), D: dockerx.New(),
		Log: e.log, Tmp: e.tmp, Status: e.st, Out: os.Stdout}
	res, err := r.Run(ctx, backup.Options{DryRun: *dry, SourceIDs: srcs, IgnoreJournal: *ignoreJournal})
	if err != nil {
		return err
	}
	if *dry {
		return nil
	}
	fmt.Printf("set %s: complete=%v partial=%v\n", res.SetID, res.Complete, res.Partial)
	if !res.Complete {
		for _, x := range res.Manifest.Results {
			if x.Error != "" || x.Source.Required() {
				fmt.Printf("  FAILED %s %s: %s\n", x.Source.ID, x.Source.Name, firstLine(x.Source.Reason+" "+x.Code))
			}
		}
		e.close()
		os.Exit(3)
	}
	return nil
}

func firstLine(s string) string { l, _, _ := strings.Cut(strings.TrimSpace(s), "\n"); return l }

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func cmdDiscover(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("discover", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "machine readable output")
	noProbe := fs.Bool("no-probe", false, "do not connect to databases")
	suggestExcludes := fs.Bool("suggest-excludes", false, "show optional exclusions for generated files")
	_ = fs.Parse(args)
	// LoadReadOnly: `discover` is a read-only command and must not chmod config.json.
	cfg, _, err := config.LoadReadOnly(config.Path())
	if err != nil {
		return err
	}
	b := &discover.Builder{Cfg: cfg, D: dockerx.New(), Probe: !*noProbe && cfg.Discovery.ProbeDatabases}
	inv, err := b.Build(ctx)
	if err != nil {
		return err
	}
	suggestions := []string{
		"cache, .cache, tmp: consider exclude.dirnames if these names always contain disposable data",
		"log, logs, node_modules/.cache: consider exact project-relative paths in exclude.projects",
		"*.sock: add exact socket paths to exclude.paths",
	}
	if *asJSON {
		out := map[string]any{"time": inv.Time, "docker_version": inv.DockerVersion, "sources": inv.Sources, "dependencies": inv.Deps, "notes": inv.Notes}
		if *suggestExcludes {
			out["exclude_suggestions"] = suggestions
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	counts := map[string]int{}
	for _, s := range inv.Sources {
		counts[s.State]++
		fmt.Printf("%-22s %-16s %-14s %s", s.State, s.Kind, s.ID, s.Name)
		if s.Reason != "" {
			fmt.Printf("  [%s]", s.Reason)
		}
		fmt.Println()
	}
	fmt.Printf("\n%d containers, %d volumes, %d sqlite files, %d database instances\n", len(inv.Containers), len(inv.Volumes), len(inv.SQLite), len(inv.Instances))
	var ks []string
	for k := range counts {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	for _, k := range ks {
		fmt.Printf("  %-22s %d\n", k, counts[k])
	}
	for _, n := range inv.Notes {
		fmt.Println("note:", n)
	}
	if *suggestExcludes {
		fmt.Println("\nOptional exclusions for disposable data")
		for _, suggestion := range suggestions {
			fmt.Printf("  %s\n", suggestion)
		}
	}
	return nil
}

func cmdRestore(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	var o restore.Options
	latest := fs.Bool("latest", false, "use the latest complete set (default)")
	fs.StringVar(&o.SetID, "set", "", "set ID")
	fs.StringVar(&o.SourceID, "source", "", "restore only this source ID")
	fs.BoolVar(&o.DryRun, "dry-run", false, "show the plan only")
	fs.BoolVar(&o.Resume, "resume", false, "continue an interrupted restore")
	fs.BoolVar(&o.Yes, "yes", false, "do not ask for confirmation")
	fs.BoolVar(&o.InstallDeps, "install-deps", false, "apt-get install missing tools")
	fs.BoolVar(&o.FilesOnly, "files-only", false, "skip all Docker phases")
	fs.StringVar(&o.Root, "root", "/", "extraction root for file archives; requires --files-only")
	fs.BoolVar(&o.Overwrite, "overwrite", false, "replace existing files (default keeps them)")
	fs.BoolVar(&o.AllowIncomplete, "allow-incomplete", false, "restore what the incomplete set given with --set does have")
	remote := fs.String("remote", "", "rclone remote")
	rpath := fs.String("path", "", "repository path inside the remote")
	rcfg := fs.String("rclone-config", "", "rclone config file")
	_ = fs.Parse(args)
	if *latest && o.SetID != "" {
		return fmt.Errorf("cannot combine --latest and --set")
	}
	if o.AllowIncomplete && o.SetID == "" {
		return errors.New("--allow-incomplete requires --set ID: an incomplete set is never chosen automatically")
	}
	// A dry run only reads, so it must not create state/, logs/ or tmp/ (GK-07).
	e, err := setupEnvironment(o.DryRun)
	if err != nil {
		return err
	}
	defer e.close()
	if *rcfg != "" {
		e.rc.ConfigFile = *rcfg
	}
	rc := e.rc
	switch {
	case *remote == "" && e.cfg.Rclone.Remote != "" && *rpath != "":
		// An explicit --path wins over rclone.path in config.json, otherwise a restore from
		// an alternative repository would silently read the configured one instead (GK-13).
		rc.Base = *rpath
	case *remote != "" || e.cfg.Rclone.Remote == "":
		interactive := false
		if st, err := os.Stdin.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			interactive = true
		}
		rc, err = restore.Discover(ctx, e.rc, *remote, *rpath, os.Stdin, interactive, os.Stdout)
		if err != nil {
			return err
		}
	}
	eng := &restore.Engine{Cfg: e.cfg, Home: e.home, Version: version, RC: rc, Repo: repoOf(e, rc), D: dockerx.New(), Log: e.log, Tmp: e.tmp, Status: e.st, Out: os.Stdout}
	err = eng.Run(ctx, o)
	var incomplete *restore.IncompleteError
	if errors.As(err, &incomplete) {
		fmt.Fprintln(os.Stderr, "incomplete:", incomplete)
		e.close()
		os.Exit(3)
	}
	return err
}

func repoOf(e *env, rc *rclone.Client) *repo.Repo {
	r := &repo.Repo{RC: rc}
	if e.tmp != nil {
		r.TmpDir = e.tmp.Dir
	} else if dir := filepath.Join(e.home, "tmp"); sysutil.ResolveTmpDir(e.home) == dir {
		r.TmpDir = dir // read-only commands use it when it exists, but never create it
	}
	return r
}

// describeSet summarizes a listed set: completeness plus archive count and size.
func describeSet(s repo.SetInfo, l repo.Loaded) (state, extra string) {
	switch {
	case !s.Marker || !s.Complete:
		return "INCOMPLETE", ""
	case l.Err != nil:
		return "INVALID", l.Err.Error()
	}
	var tot int64
	n := 0
	for _, group := range model.Archives(l.Manifest.Results) {
		tot += group[0].Archive.Size
		n++
	}
	return "complete", fmt.Sprintf("%d archives, %d MiB", n, tot>>20)
}

func cmdList(ctx context.Context, _ []string) error {
	// `list` only reads the remote, so it must not create local state (GK-07).
	e, err := setupEnvironment(true)
	if err != nil {
		return err
	}
	defer e.close()
	rp := repoOf(e, e.rc)
	sets, err := rp.ListSets(ctx)
	if err != nil {
		return err
	}
	partials, err := rp.ListPartialSets(ctx)
	if err != nil {
		return err
	}
	sets = append(sets, partials...)
	var published []repo.SetInfo
	for _, s := range sets {
		if s.Marker && s.Complete {
			published = append(published, s)
		}
	}
	// The set a restore would pick: latest.json when that set is valid, else the newest valid one.
	hint, latest := rp.LatestHint(ctx), ""
	type description struct{ state, extra string }
	described := map[string]description{}
	err = rp.LoadSets(ctx, published, func(s repo.SetInfo, l repo.Loaded) error {
		state, extra := describeSet(s, l)
		described[s.ID] = description{state, extra}
		if l.Err == nil && !l.Manifest.Partial && (latest == "" || latest != hint) {
			latest = s.ID
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, s := range sets {
		d, ok := described[s.ID]
		if !ok {
			d.state, d.extra = describeSet(s, repo.Loaded{})
		}
		mark := ""
		switch {
		case s.Partial:
			mark = " [partial]" // not in latest.json, but restorable
		case s.ID == latest:
			mark = " <- latest"
		}
		fmt.Printf("%s  %-10s %s%s\n", s.ID, d.state, d.extra, mark)
	}
	return nil
}

func cmdStatus() error {
	b, err := os.ReadFile(filepath.Join(config.Home(), "status.json"))
	if err != nil {
		return fmt.Errorf("no status.json yet: %w", err)
	}
	fmt.Print(string(b))
	return nil
}

func cmdVerify(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	latest := fs.Bool("latest", false, "verify the latest set")
	set := fs.String("set", "", "set ID")
	quick := fs.Bool("quick", false, "size check only")
	_ = fs.Parse(args)
	if *latest && *set != "" {
		return fmt.Errorf("cannot combine --latest and --set")
	}
	// --quick only stats objects, so it stays read-only; a full verify records
	// last_verify_at in status.json and therefore needs local state (GK-07).
	e, err := setupEnvironment(*quick)
	if err != nil {
		return err
	}
	defer e.close()
	rp := repoOf(e, e.rc)
	var m *model.Manifest
	var cs *repo.Checksums
	if *set == "" {
		m, cs, _, err = rp.ResolveLatest(ctx)
	} else {
		m, cs, err = rp.LoadManifest(ctx, *set)
	}
	if err != nil {
		return err
	}
	id := m.SetID
	sizes, err := rp.ArchiveSizes(ctx, id, m.Partial)
	if err != nil {
		return err
	}
	bad := 0
	for _, group := range model.Archives(m.Results) {
		r := group[0]
		verr := repo.CheckArchive(m, cs, sizes, r.Archive)
		if verr == nil && !*quick {
			// Partial sets live under partial/<id>, not sets/<id> (GK-01).
			base := repo.SetPathFor(id, m.Partial)
			if r.Archive.Member != nil {
				verr = rp.ReadBundle(ctx, base, group, "", nil)
			} else {
				_, verr = rp.VerifyRemote(ctx, base+"/"+r.Archive.Path, r.Archive.Size, r.Archive.SHA256)
			}
		}
		if ctx.Err() != nil {
			return ctx.Err() // interrupted: the remaining archives are not damaged
		}
		if verr != nil {
			bad++
			fmt.Printf("BAD  %s %s: %v\n", r.Archive.Path, r.Source.Name, verr)
		}
	}
	if bad > 0 {
		return fmt.Errorf("set %s: %d archive(s) failed verification", id, bad)
	}
	fmt.Printf("set %s verified OK (%d archives)\n", id, len(cs.Files))
	if !*quick {
		if err := e.st.SetVerify(time.Now().UTC()); err != nil {
			fmt.Fprintln(os.Stderr, "warning: could not record the verification in status.json:", err)
		}
	}
	return nil
}
func cmdRetention(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("retention", flag.ExitOnError)
	dry := fs.Bool("dry-run", false, "show what would be deleted")
	_ = fs.Parse(args)
	// A dry run must not create state/, logs/ or tmp/ (GK-07).
	e, err := setupEnvironment(*dry)
	if err != nil {
		return err
	}
	defer e.close()
	if !*dry {
		lock, err := sysutil.AcquireLock(filepath.Join(e.home, "state", "gokupper.lock"))
		if err != nil {
			return err
		}
		defer lock.Release()
	}
	plan, err := repoOf(e, e.rc).ApplyRetention(ctx, e.cfg.Retention, *dry, func(f string, a ...any) { fmt.Printf(f+"\n", a...) })
	if !*dry {
		if serr := e.st.SetRetention(err == nil); serr != nil {
			fmt.Fprintln(os.Stderr, "warning: could not record the retention result in status.json:", serr)
		}
	}
	if err != nil {
		return err
	}
	fmt.Printf("keep %d, delete %d set(s)\n", len(plan.Keep), len(plan.Delete))
	if len(plan.PartialKeep)+len(plan.PartialDelete) > 0 {
		fmt.Printf("partial: keep %d, delete %d\n", len(plan.PartialKeep), len(plan.PartialDelete))
	}
	return nil
}

// stateMark maps a discovery state to a doctor mark and whether it needs attention.
func stateMark(state string) (mark string, problem bool) {
	switch state {
	case model.StateUnsupported:
		return "WARN", true
	case model.StateRequiresConfig, model.StateFailed:
		return "FAIL", true
	default:
		return "ok  ", false
	}
}

func cmdDoctor(ctx context.Context) error {
	// `doctor` diagnoses the system and must not create state/, logs/ or tmp/ (GK-07).
	e, err := setupEnvironment(true)
	if err != nil {
		return err
	}
	defer e.close()
	bad := 0
	for _, c := range backup.PreflightReadOnly(ctx, e.cfg, e.rc, e.home) {
		mark := "ok  "
		if !c.OK {
			mark = "WARN"
			if c.Fatal {
				mark = "FAIL"
				bad++
			}
		}
		fmt.Printf("[%s] %-18s %s\n", mark, c.Name, c.Detail)
	}
	b := &discover.Builder{Cfg: e.cfg, D: dockerx.New(), Probe: e.cfg.Discovery.ProbeDatabases}
	inv, err := b.Build(ctx)
	if err != nil {
		return err
	}
	problems := 0
	for _, s := range inv.Sources {
		mark, problem := stateMark(s.State)
		if !problem {
			continue
		}
		problems++
		fmt.Printf("[%s] %s %s: %s\n", mark, s.Kind, s.Name, s.Reason)
	}
	fmt.Printf("%d sources discovered, %d need attention\n", len(inv.Sources), problems)
	if bad > 0 {
		return fmt.Errorf("%d fatal check(s) failed", bad)
	}
	return nil
}

// cmdApply writes the systemd timer drop-ins from config.json. With GOKUPPER_SYSTEMD_DIR set it
// only writes files, so the schedule logic is testable without touching the live system.
func cmdApply(ctx context.Context) error {
	cfg, _, err := config.Load(config.Path())
	if err != nil {
		return err
	}
	dir := os.Getenv("GOKUPPER_SYSTEMD_DIR")
	real := dir == ""
	if real {
		dir = "/etc/systemd/system"
	}
	if strings.ContainsAny(cfg.Schedule.OnCalendar, "\n\r") {
		return fmt.Errorf("invalid schedule")
	}
	d := filepath.Join(dir, "gokupper.timer.d")
	if err := os.MkdirAll(d, 0o755); err != nil {
		return err
	}
	body := "[Timer]\nOnCalendar=\nOnCalendar=" + cfg.Schedule.OnCalendar + "\n"
	if err := os.WriteFile(filepath.Join(d, "schedule.conf"), []byte(body), 0o644); err != nil {
		return err
	}
	fmt.Println("wrote", filepath.Join(d, "schedule.conf"))

	var updateDropIn string
	if cfg.Update.Enabled {
		cal := cfg.Update.OnCalendar
		if cal == "" {
			cal = "*-*-* 04:30:00"
		}
		if strings.ContainsAny(cal, "\n\r") {
			return fmt.Errorf("invalid update schedule")
		}
		ud := filepath.Join(dir, "gokupper-update.timer.d")
		if err := os.MkdirAll(ud, 0o755); err != nil {
			return err
		}
		ubody := "[Timer]\nOnCalendar=\nOnCalendar=" + cal + "\n"
		updateDropIn = filepath.Join(ud, "schedule.conf")
		if err := os.WriteFile(updateDropIn, []byte(ubody), 0o644); err != nil {
			return err
		}
		fmt.Println("wrote", updateDropIn)
	} else {
		fmt.Println("update.enabled is false: update timer drop-in not written")
	}

	if !real {
		return nil
	}
	for _, a := range [][]string{{"daemon-reload"}, {"enable", "--now", "gokupper.timer"}} {
		if out, err := exec.CommandContext(ctx, "systemctl", a...).CombinedOutput(); err != nil {
			return fmt.Errorf("systemctl %s: %v: %s", a[0], err, out)
		}
	}
	fmt.Println("timer updated")
	unit := filepath.Join(dir, "gokupper-update.timer")
	if cfg.Update.Enabled {
		if _, err := os.Stat(unit); err != nil {
			fmt.Printf("%s is not installed; only the timer drop-in was staged\n", unit)
			return nil
		}
		for _, a := range [][]string{{"daemon-reload"}, {"enable", "--now", "gokupper-update.timer"}} {
			if out, err := exec.CommandContext(ctx, "systemctl", a...).CombinedOutput(); err != nil {
				return fmt.Errorf("systemctl %s: %v: %s", a[0], err, out)
			}
		}
		fmt.Println("update timer enabled")
		return nil
	}
	if _, err := os.Stat(unit); err == nil {
		// Already disabled or inactive is fine: the intent (no update timer) is met either way.
		if out, err := exec.CommandContext(ctx, "systemctl", "disable", "--now", "gokupper-update.timer").CombinedOutput(); err != nil {
			fmt.Printf("note: could not disable gokupper-update.timer: %v: %s\n", err, strings.TrimSpace(string(out)))
		} else {
			fmt.Println("update timer disabled")
		}
	}
	return nil
}

// isLoopbackHost reports whether host is the local machine, the only case where the updater
// may relax its HTTPS requirement for a test HTTP server.
func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.Trim(host, "[]"))
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// cmdUpdate installs a release over the running binary. --check and --dry-run touch nothing:
// they resolve, download and verify, and leave the filesystem and the binary untouched.
func cmdUpdate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	check := fs.Bool("check", false, "check for a newer release without installing")
	dry := fs.Bool("dry-run", false, "download and verify SHA-256 without installing")
	target := fs.String("version", "", "install this tag (may downgrade)")
	force := fs.Bool("force", false, "allow a dev build, an equal version or a downgrade")
	yes := fs.Bool("yes", false, "do not ask for confirmation")
	repoFlag := fs.String("repo", "", "release source OWNER/REPO")
	channel := fs.String("channel", "", "release channel: stable or prerelease")
	prefix := fs.String("prefix", "", "install directory (default: the running executable)")
	wait := fs.Duration("wait", 0, "max time to wait for gokupper.lock")
	_ = fs.Parse(args)

	// LoadReadOnly works without config.json and must not chmod it; `update` may run on a
	// fresh host where nothing has been configured yet.
	cfg, _, err := config.LoadReadOnly(config.Path())
	if err != nil {
		return err
	}
	repoName := *repoFlag
	if repoName == "" {
		repoName = cfg.Update.Repo
	}
	if repoName == "" {
		repoName = updateRepo
	}
	if err := update.ValidateRepo(repoName); err != nil {
		return err
	}
	chanName := *channel
	if chanName == "" {
		chanName = cfg.Update.Channel
	}
	if chanName == "" {
		chanName = "stable"
	}
	if strings.ContainsAny(chanName, "\n\r") {
		return fmt.Errorf("invalid --channel")
	}
	switch chanName {
	case "stable", "prerelease":
	default:
		return fmt.Errorf("invalid --channel %q (want \"stable\" or \"prerelease\")", chanName)
	}

	client := update.NewClient()
	client.UserAgent = "gokupper/" + version
	client.Token = os.Getenv("GITHUB_TOKEN")
	if apiBase := os.Getenv("GOKUPPER_UPDATE_API_BASE"); apiBase != "" {
		u, err := url.Parse(apiBase)
		if err != nil {
			return fmt.Errorf("GOKUPPER_UPDATE_API_BASE: %w", err)
		}
		if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return fmt.Errorf("GOKUPPER_UPDATE_API_BASE: %q is not an absolute http(s) URL", apiBase)
		}
		// The override exists only so end-to-end tests can point the updater at a local
		// httptest server. Restricting it to loopback means a rogue environment variable in
		// production can never redirect `gokupper update` (or leak GITHUB_TOKEN) to an
		// external host.
		if !isLoopbackHost(u.Hostname()) {
			return fmt.Errorf("GOKUPPER_UPDATE_API_BASE: refusing non-loopback host %q (test hook is restricted to localhost)", u.Hostname())
		}
		client.APIBase = strings.TrimRight(apiBase, "/")
		client.AllowedHosts = append(client.AllowedHosts, u.Hostname())
		// Plain HTTP is only ever allowed for a loopback test server; TLS stays mandatory
		// for every real endpoint.
		client.RequireTLS = false
	}

	opts := update.Options{
		Repo:            repoName,
		CurrentVersion:  version,
		Channel:         chanName,
		AllowPrerelease: chanName == "prerelease" || cfg.Update.AllowPrerelease,
		TargetVersion:   *target,
		Force:           *force,
		Home:            config.Home(),
		WaitLock:        *wait,
		Client:          client,
		Out:             os.Stdout,
	}
	if *prefix != "" {
		opts.ExePath = filepath.Join(*prefix, "gokupper")
	}

	if !*check && !*dry && !*yes {
		interactive := false
		if st, err := os.Stdin.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			interactive = true
		}
		if !interactive {
			return fmt.Errorf("refusing unattended update without --yes")
		}
		probe := opts
		probe.CheckOnly = true
		probe.Out = nil
		res, err := update.Run(ctx, probe)
		if err != nil {
			return err
		}
		if !res.UpdateAvailable && !*force {
			fmt.Printf("gokupper %s is already up to date\n", res.CurrentVersion)
			return nil
		}
		if _, perr := update.Parse(res.CurrentVersion); perr != nil && !*force {
			return fmt.Errorf("gokupper %s is a development build; pass --force to replace it with %s", res.CurrentVersion, res.LatestVersion)
		}
		fmt.Printf("Update gokupper %s -> %s? Type 'yes' to continue: ", res.CurrentVersion, res.LatestVersion)
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if strings.TrimSpace(line) != "yes" {
			return fmt.Errorf("update cancelled")
		}
	}

	opts.CheckOnly = *check
	opts.DryRun = *dry
	res, err := update.Run(ctx, opts)
	if err != nil {
		return err
	}
	switch {
	case *check:
		if res.UpdateAvailable {
			fmt.Printf("current %s, latest %s: update available\n", res.CurrentVersion, res.LatestVersion)
			os.Exit(3)
		}
		fmt.Printf("current %s, latest %s: up to date\n", res.CurrentVersion, res.LatestVersion)
		return nil
	case *dry:
		fmt.Printf("would install %s (from %s, sha256 %s)\n", res.LatestVersion, res.CurrentVersion, res.SHA256)
		return nil
	}
	if res.Updated {
		fmt.Printf("updated gokupper %s -> %s (%s)\n", res.CurrentVersion, res.LatestVersion, res.InstalledPath)
		return nil
	}
	fmt.Printf("gokupper %s is already up to date\n", res.CurrentVersion)
	return nil
}
