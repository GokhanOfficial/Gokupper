package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultHasNoPersonalPaths(t *testing.T) {
	c := Default()
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, pfx := range []string{"/root" + "/", "/home" + "/"} {
		if strings.Contains(s, pfx) {
			t.Errorf("Default() must not ship personal home paths (%q): %s", pfx, s)
		}
	}
	if len(c.Exclude.Paths) != 1 || c.Exclude.Paths[0] != "/opt/gokupper/tmp" {
		t.Errorf("Default().Exclude.Paths = %v, want [/opt/gokupper/tmp]", c.Exclude.Paths)
	}
}

func TestDefaultValues(t *testing.T) {
	c := Default()
	if c.SchemaVersion != 1 {
		t.Errorf("schema_version = %d, want 1", c.SchemaVersion)
	}
	if c.Rclone.Remote != "" || c.Rclone.Path != "gokupper" {
		t.Errorf("rclone defaults = %+v", c.Rclone)
	}
	if c.Rclone.ExtraFlags == nil || len(c.Rclone.ExtraFlags) != 0 {
		t.Errorf("extra_flags must be an empty slice, got %#v", c.Rclone.ExtraFlags)
	}
	if len(c.HostDirs) != 0 {
		t.Errorf("host_dirs must be empty by default, got %+v", c.HostDirs)
	}
	if len(c.Volumes.Exclude) != 0 {
		t.Errorf("volumes.exclude must be empty, got %+v", c.Volumes.Exclude)
	}
	if len(c.SQLite.Roots) != 0 {
		t.Errorf("sqlite.roots must be empty, got %+v", c.SQLite.Roots)
	}
	if c.Timeouts.SQLiteBusySeconds != 300 {
		t.Errorf("sqlite_busy_seconds = %d, want 300", c.Timeouts.SQLiteBusySeconds)
	}
	r := c.Retention
	if r.PartialDaily != 7 || r.IncompleteKeepMax != 3 || r.IncompleteMaxAgeDays != 7 {
		t.Errorf("retention defaults = %+v", r)
	}
	u := c.Update
	if u.Enabled || u.Channel != "stable" || u.OnCalendar != "*-*-* 04:30:00" {
		t.Errorf("update defaults = %+v", u)
	}
}

func TestExampleConfigParity(t *testing.T) {
	// The example file must parse with the strict decoder and stay sanitized.
	b, err := os.ReadFile("../../config.example.json")
	if err != nil {
		t.Skipf("config.example.json not readable: %v", err)
	}
	s := string(b)
	for _, pfx := range []string{"/root" + "/", "/home" + "/"} {
		if strings.Contains(s, pfx) {
			t.Errorf("config.example.json must not contain personal home path %q", pfx)
		}
	}
	c := Default()
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	if err := dec.Decode(c); err != nil {
		t.Fatalf("config.example.json does not decode: %v", err)
	}
	if err := c.Validate(); err != nil {
		t.Fatalf("config.example.json does not validate: %v", err)
	}
}

func TestLoadMissingFileReturnsDefault(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	c, ok, err := Load(p)
	if err != nil || ok {
		t.Fatalf("Load(missing) = %v, %v, %v", c, ok, err)
	}
	if c.Rclone.Path != "gokupper" {
		t.Fatalf("missing file must yield defaults, got %+v", c.Rclone)
	}
}

func TestLoadRejectsUnknownFields(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(`{"schema_version":1,"nope":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Load(p); err == nil {
		t.Fatal("unknown field must be rejected (DisallowUnknownFields)")
	}
}

// legacyV1 is a deployed pre-update config: no update block, no new retention,
// sqlite or timeout fields, and personal values the operator set themselves.
const legacyV1 = `{
  "schema_version": 1,
  "rclone": { "remote": "gokupper-crypt:", "path": "gokupper/box", "allow_unencrypted_remote": false },
  "discovery": { "docker": true, "sqlite": true, "probe_databases": true, "save_custom_images": true },
  "host_dirs": [ { "path": "/srv/apps", "mode": "per-child" } ],
  "system_paths": ["/etc/docker"],
  "exclude": { "dirnames": ["node_modules"], "paths": ["/srv/apps/tmp"] },
  "containers": { "include": [], "exclude": [] },
  "volumes": { "include": [], "exclude": [] },
  "sqlite": { "roots": ["/srv/apps"], "skip_dirs": [".git"] },
  "databases": [ { "container": "redis-cache", "skip": true } ],
  "strategies": [ { "container": "app", "action": "stop", "allow_stop": true } ],
  "gzip_level": 1,
  "retention": { "daily": 7, "weekly": 4, "monthly": 6 },
  "timeouts": { "archive_seconds": 3600, "retries": 2, "backoff_seconds": 5 },
  "max_concurrent": 1,
  "min_free_disk_mb": 1024,
  "restore": { "install_packages": false, "apply_system_config": false, "health_timeout_seconds": 120 },
  "schedule": { "on_calendar": "*-*-* 03:00:00" },
  "status_history": 20
}`

func TestLoadLegacyV1Config(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(legacyV1), 0o600); err != nil {
		t.Fatal(err)
	}
	c, ok, err := Load(p)
	if err != nil {
		t.Fatalf("legacy config must still load: %v", err)
	}
	if !ok {
		t.Fatal("exists must be true")
	}
	if c.Rclone.Path != "gokupper/box" || len(c.HostDirs) != 1 {
		t.Fatalf("operator values lost: %+v", c)
	}
	// New fields fall back to safe defaults.
	if c.Timeouts.SQLiteBusySeconds != 300 {
		t.Errorf("sqlite_busy_seconds = %d, want default 300", c.Timeouts.SQLiteBusySeconds)
	}
	if c.Retention.PartialDaily != 7 || c.Retention.IncompleteKeepMax != 3 || c.Retention.IncompleteMaxAgeDays != 7 {
		t.Errorf("retention defaults missing on legacy config: %+v", c.Retention)
	}
	if c.SQLite.LockedFallback != "" {
		t.Errorf("locked_fallback default must be empty, got %q", c.SQLite.LockedFallback)
	}
	if c.Update.Enabled || c.Update.Channel != "stable" || c.Update.OnCalendar != "*-*-* 04:30:00" {
		t.Errorf("update defaults missing on legacy config: %+v", c.Update)
	}
	o := c.Override("redis-cache")
	if o == nil || !o.Skip || o.Force {
		t.Fatalf("db override lost: %+v", o)
	}
	if s := c.StopStrategy("app"); s == nil || s.Action != "stop" || !s.AllowStop {
		t.Fatalf("strategy lost: %+v", s)
	}
}

func TestLoadNewFields(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	body := `{
  "schema_version": 1,
  "rclone": { "remote": "r:", "path": "p", "extra_flags": ["--transfers=4", "--fast-list"] },
  "gzip_level": 6,
  "sqlite": { "roots": ["/srv/apps"], "skip_dirs": [".git"], "locked_fallback": "copy" },
  "databases": [ { "container": "cache", "skip": true, "force": true } ],
  "retention": { "daily": 3, "weekly": 2, "monthly": 1, "partial_daily": 0, "incomplete_keep_max": 5, "incomplete_max_age_days": 30 },
  "timeouts": { "archive_seconds": 60, "retries": 1, "backoff_seconds": 1, "sqlite_busy_seconds": 42 },
  "update": { "enabled": true, "repo": "owner/repo", "channel": "prerelease", "on_calendar": "*-*-* 05:00:00", "allow_prerelease": true }
}`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, _, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Rclone.ExtraFlags; len(got) != 2 || got[0] != "--transfers=4" {
		t.Errorf("extra_flags = %v", got)
	}
	if c.SQLite.LockedFallback != "copy" {
		t.Errorf("locked_fallback = %q", c.SQLite.LockedFallback)
	}
	if o := c.Override("cache"); o == nil || !o.Force {
		t.Errorf("force override not parsed: %+v", o)
	}
	if c.Retention.PartialDaily != 0 {
		t.Errorf("explicit partial_daily 0 must be kept, got %d", c.Retention.PartialDaily)
	}
	if c.Retention.IncompleteKeepMax != 5 || c.Retention.IncompleteMaxAgeDays != 30 {
		t.Errorf("retention = %+v", c.Retention)
	}
	if c.Timeouts.SQLiteBusySeconds != 42 {
		t.Errorf("sqlite_busy_seconds = %d", c.Timeouts.SQLiteBusySeconds)
	}
	u := c.Update
	if !u.Enabled || u.Repo != "owner/repo" || u.Channel != "prerelease" || !u.AllowPrerelease || u.OnCalendar != "*-*-* 05:00:00" {
		t.Errorf("update = %+v", u)
	}
}

func TestValidateErrors(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*Config)
		want string
	}{
		{"gzip", func(c *Config) { c.Compression = 0 }, "gzip_level"},
		{"retries", func(c *Config) { c.Timeouts.Retries = -1 }, "retries"},
		{"relative host dir", func(c *Config) { c.HostDirs = []HostDir{{Path: "rel", Mode: "whole"}} }, "must be absolute"},
		{"bad host dir mode", func(c *Config) { c.HostDirs = []HostDir{{Path: "/srv", Mode: "nah"}} }, "per-child or whole"},
		{"relative exclude", func(c *Config) { c.Exclude.Paths = []string{"rel"} }, "must be absolute"},
		{"generic dirname", func(c *Config) { c.Exclude.Dirnames = []string{"data"} }, "too generic"},
		{"bad strategy", func(c *Config) { c.Strategies = []Strategy{{Container: "a", Action: "kill"}} }, "unknown action"},
		{"locked_fallback", func(c *Config) { c.SQLite.LockedFallback = "retry" }, "locked_fallback"},
		{"repo", func(c *Config) { c.Update.Repo = "no-slash" }, "update.repo"},
		{"repo spaces", func(c *Config) { c.Update.Repo = "own er/repo" }, "update.repo"},
		{"channel", func(c *Config) { c.Update.Channel = "nightly" }, "update.channel"},
		{"newline", func(c *Config) { c.Update.OnCalendar = "*-*-* 04:30:00\n*/5" }, "newlines"},
		{"carriage return", func(c *Config) { c.Update.OnCalendar = "*-*-* 04:30:00\r" }, "newlines"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := Default()
			tc.mod(c)
			err := c.Validate()
			if err == nil {
				t.Fatalf("Validate() accepted invalid config (%s)", tc.name)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestValidateFixesZeroValues(t *testing.T) {
	c := Default()
	c.Timeouts.ArchiveSeconds = 0
	c.Timeouts.SQLiteBusySeconds = -5
	c.MaxConcurrent = 0
	c.StatusHistory = 0
	c.Retention.PartialDaily = -1
	c.Retention.IncompleteKeepMax = -2
	c.Retention.IncompleteMaxAgeDays = -3
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	if c.Timeouts.ArchiveSeconds != 6*3600 || c.Timeouts.SQLiteBusySeconds != 300 {
		t.Errorf("timeouts not normalized: %+v", c.Timeouts)
	}
	if c.MaxConcurrent != 1 || c.StatusHistory != 20 {
		t.Errorf("counts not normalized: %d %d", c.MaxConcurrent, c.StatusHistory)
	}
	if c.Retention.PartialDaily != 7 || c.Retention.IncompleteKeepMax != 3 || c.Retention.IncompleteMaxAgeDays != 7 {
		t.Errorf("retention not normalized: %+v", c.Retention)
	}
}

func TestValidateAcceptsAllowedValues(t *testing.T) {
	c := Default()
	c.SQLite.LockedFallback = "copy"
	c.Update = Update{Enabled: true, Repo: "owner/repo", Channel: "prerelease", OnCalendar: "*-*-* 04:30:00"}
	if err := c.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	c.Update.Channel = ""
	c.Update.Repo = ""
	if err := c.Validate(); err != nil {
		t.Fatalf("empty channel/repo must be valid: %v", err)
	}
}

func TestSavePermissions(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	c := Default()
	c.Update.Enabled = true
	c.Update.Repo = "owner/repo"
	c.Databases = []DBOverride{{Container: "db", Password: "hunter2"}}
	if err := c.Save(p); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("config mode = %o, want 600", perm)
	}
	got, ok, err := Load(p)
	if err != nil || !ok {
		t.Fatalf("reload: %v %v", ok, err)
	}
	if !got.Update.Enabled || got.Update.Repo != "owner/repo" {
		t.Fatalf("round trip lost update block: %+v", got.Update)
	}
	if o := got.Override("db"); o == nil || o.Password != "hunter2" {
		t.Fatalf("round trip lost db override: %+v", o)
	}
}

func TestLoadEnforcesPermissions(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(p, []byte(legacyV1), 0o644); err != nil {
		t.Fatal(err)
	}
	// LoadReadOnly must not touch the mode, Load must tighten it.
	if _, _, err := LoadReadOnly(p); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o644 {
		t.Fatalf("LoadReadOnly changed mode to %o", st.Mode().Perm())
	}
	if _, _, err := Load(p); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
		t.Fatalf("Load left mode at %o, want 600", st.Mode().Perm())
	}
}

func TestOverrideAndStopStrategy(t *testing.T) {
	c := Default()
	c.Databases = []DBOverride{{Container: "a"}, {Container: "b", User: "u"}}
	if o := c.Override("b"); o == nil || o.User != "u" {
		t.Fatalf("Override(b) = %+v", o)
	}
	if o := c.Override("missing"); o != nil {
		t.Fatalf("Override(missing) = %+v", o)
	}
	c.Strategies = []Strategy{{Container: "app", Action: "stop", AllowStop: true}}
	if s := c.StopStrategy("app"); s == nil || !s.AllowStop {
		t.Fatalf("StopStrategy(app) = %+v", s)
	}
	if s := c.StopStrategy("other"); s != nil {
		t.Fatalf("StopStrategy(other) = %+v", s)
	}
}

func TestPathUsesHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GOKUPPER_HOME", home)
	if got := Home(); got != home {
		t.Fatalf("Home() = %q", got)
	}
	if got := Path(); got != filepath.Join(home, "config.json") {
		t.Fatalf("Path() = %q", got)
	}
}

func TestValidateDBOverridePort(t *testing.T) {
	cases := []struct {
		name    string
		port    int
		wantErr bool
	}{
		{"zero means auto-detect", 0, false},
		{"non-default port", 5433, false},
		{"lowest usable port", 1, false},
		{"highest usable port", 65535, false},
		{"negative", -1, true},
		{"above the range", 70000, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := Default()
			c.Databases = []DBOverride{{Container: "app-db", Port: tc.port}}
			err := c.Validate()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("port %d was accepted", tc.port)
				}
				if !strings.Contains(err.Error(), "port") {
					t.Fatalf("error %q does not mention the port", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("port %d rejected: %v", tc.port, err)
			}
			if got := c.Override("app-db"); got == nil || got.Port != tc.port {
				t.Fatalf("port lost: %+v", got)
			}
		})
	}
}

func TestValidateDBOverrideSocket(t *testing.T) {
	c := Default()
	c.Databases = []DBOverride{{Container: "app-db", Socket: "/run/postgresql/.s.PGSQL.5432"}}
	if err := c.Validate(); err != nil {
		t.Fatalf("absolute socket rejected: %v", err)
	}
	c.Databases[0].Socket = "/run/db\n.sock"
	if err := c.Validate(); err == nil {
		t.Fatal("socket with a newline must be rejected")
	}
}

func TestDBOverridePortAndSocketJSON(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.json")
	body := `{"schema_version":1,"databases":[{"container":"app-db","port":5433,"socket":"/tmp/.s.PGSQL.5433"}],"gzip_level":1}`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	c, _, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	o := c.Override("app-db")
	if o == nil || o.Port != 5433 || o.Socket != "/tmp/.s.PGSQL.5433" {
		t.Fatalf("override = %+v", o)
	}
	// Omitted fields must not appear in the serialized form (omitempty).
	b, err := json.Marshal(Default().Databases)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "null" {
		t.Fatalf("empty databases serialized as %s", b)
	}
}

func TestValidateClampsMaxConcurrent(t *testing.T) {
	cases := []struct{ in, want int }{
		{0, 1}, {1, 1}, {2, 2}, {16, 16}, {17, 16}, {64, 16}, {10000, 16},
	}
	for _, tc := range cases {
		c := Default()
		c.MaxConcurrent = tc.in
		if err := c.Validate(); err != nil {
			t.Fatalf("max_concurrent %d: %v", tc.in, err)
		}
		if c.MaxConcurrent != tc.want {
			t.Fatalf("max_concurrent %d clamped to %d, want %d", tc.in, c.MaxConcurrent, tc.want)
		}
	}
}

func TestSaveIsAtomicAndPrivate(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "nested")
	p := filepath.Join(sub, "config.json")
	// A pre-existing world-readable file must end up 0600 with the new content.
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("{\"stale\":true}"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := Default()
	c.Databases = []DBOverride{{Container: "app-db", Port: 5433, Password: "hunter2"}}
	if err := c.Save(p); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("mode = %o, want 600", perm)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(b), "\n") || !strings.Contains(string(b), "hunter2") {
		t.Fatalf("unexpected content: %q", b)
	}
	// The atomic writer must not leave a temporary file behind next to the config.
	entries, err := os.ReadDir(sub)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "config.json" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("leftover files next to the config: %v", names)
	}
	got, ok, err := Load(p)
	if err != nil || !ok {
		t.Fatalf("reload: ok=%v err=%v", ok, err)
	}
	if o := got.Override("app-db"); o == nil || o.Port != 5433 || o.Password != "hunter2" {
		t.Fatalf("round trip lost the override: %+v", o)
	}
}

func TestSaveCreatesParentDirectory(t *testing.T) {
	p := filepath.Join(t.TempDir(), "missing", "config.json")
	if err := Default().Save(p); err != nil {
		t.Fatalf("Save must create the parent directory: %v", err)
	}
	if st, err := os.Stat(p); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("stat: %v mode %o", err, st.Mode().Perm())
	}
}

func TestVerifyUpload(t *testing.T) {
	for in, want := range map[string]string{"": VerifyReread, "reread": VerifyReread, "size": VerifySize, "none": "invalid"} {
		c := Default()
		c.VerifyUpload = in
		if err := c.Validate(); (err == nil) != (want != "invalid") || (err == nil && c.VerifyUpload != want) {
			t.Errorf("verify_upload %q: %q, %v", in, c.VerifyUpload, err)
		}
	}
	if Default().VerifyUpload != VerifyReread {
		t.Error("archives must be read back unless the operator opts out")
	}
}
