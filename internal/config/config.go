// Package config loads and validates /opt/gokupper/config.json.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gokupper/internal/sysutil"
)

// maxConcurrentLimit bounds parallel archive jobs: a larger value only multiplies
// RAM/IO pressure on the same small server.
const maxConcurrentLimit = 16

type Rclone struct {
	Remote           string   `json:"remote"`
	Path             string   `json:"path"`
	ConfigFile       string   `json:"config_file,omitempty"`
	AllowUnencrypted bool     `json:"allow_unencrypted_remote"`
	ExtraFlags       []string `json:"extra_flags,omitempty"`
}

type Discovery struct {
	Docker           bool `json:"docker"`
	SQLite           bool `json:"sqlite"`
	ProbeDatabases   bool `json:"probe_databases"`
	SaveCustomImages bool `json:"save_custom_images"`
}

type HostDir struct {
	Path string `json:"path"`
	// Mode "per-child" gives each top-level child its own archive; "whole" archives the dir.
	Mode string `json:"mode"`
}

type Exclude struct {
	Dirnames []string            `json:"dirnames"`
	Paths    []string            `json:"paths"`
	Projects map[string][]string `json:"projects,omitempty"` // key: project dir basename, values: paths relative to it
}

type Filter struct {
	Include []string `json:"include,omitempty"`
	Exclude []string `json:"exclude,omitempty"`
}

type SQLite struct {
	Roots    []string `json:"roots,omitempty"`
	SkipDirs []string `json:"skip_dirs"`
	// LockedFallback controls what happens when a SQLite file stays write-locked
	// longer than timeouts.sqlite_busy_seconds: "" or "fail" (default) fails the
	// source, "copy" copies the database file instead when -wal and -journal are empty.
	LockedFallback string `json:"locked_fallback,omitempty"`
}

// DBOverride overrides auto-discovered credentials / behaviour for one container.
type DBOverride struct {
	Container    string `json:"container"`
	Skip         bool   `json:"skip,omitempty"` // e.g. cache-only redis
	User         string `json:"user,omitempty"`
	Password     string `json:"password,omitempty"`
	PasswordFile string `json:"password_file,omitempty"`
	Database     string `json:"database,omitempty"`
	AuthDatabase string `json:"auth_database,omitempty"`
	// Port overrides the TCP port sniffed from the container command line
	// (0 = sniff / engine default).
	Port int `json:"port,omitempty"`
	// Socket overrides the unix socket path the client connects to
	// ("" = TCP on Port).
	Socket string `json:"socket,omitempty"`
	// Force backs up a source that is skipped by default (cache-only Redis with no
	// persistence configured) instead of silently ignoring it.
	Force bool `json:"force,omitempty"`
}

// Strategy defines an application-specific consistency strategy.
type Strategy struct {
	Container string `json:"container"`
	Action    string `json:"action"` // "stop" (stop, backup volumes, start)
	AllowStop bool   `json:"allow_stop"`
}

type Retention struct {
	Daily   int `json:"daily"`
	Weekly  int `json:"weekly"`
	Monthly int `json:"monthly"`
	// PartialDaily keeps the newest N partial (incomplete) daily sets 0..N.
	PartialDaily int `json:"partial_daily,omitempty"`
	// IncompleteKeepMax bounds how many incomplete sets are kept at all.
	IncompleteKeepMax int `json:"incomplete_keep_max,omitempty"`
	// IncompleteMaxAgeDays deletes incomplete sets older than this many days.
	IncompleteMaxAgeDays int `json:"incomplete_max_age_days,omitempty"`
}

type Timeouts struct {
	ArchiveSeconds int `json:"archive_seconds"`
	Retries        int `json:"retries"`
	BackoffSeconds int `json:"backoff_seconds"`
	// SQLiteBusySeconds is how long a locked SQLite database is retried before
	// sqlite.locked_fallback decides the outcome.
	SQLiteBusySeconds int `json:"sqlite_busy_seconds,omitempty"`
}

type Restore struct {
	InstallPackages      bool `json:"install_packages"`
	ApplySystemConfig    bool `json:"apply_system_config"`
	HealthTimeoutSeconds int  `json:"health_timeout_seconds"`
}

type Schedule struct {
	OnCalendar string `json:"on_calendar"`
}

// Update configures the built-in binary updater (systemd timer based).
type Update struct {
	Enabled bool `json:"enabled"`
	// Repo is "owner/name"; empty means "not configured" (updates stay disabled).
	Repo            string `json:"repo,omitempty"`
	Channel         string `json:"channel,omitempty"`     // "", "stable", "prerelease"
	OnCalendar      string `json:"on_calendar,omitempty"` // systemd OnCalendar expression
	AllowPrerelease bool   `json:"allow_prerelease,omitempty"`
}

// How an uploaded archive is verified.
const (
	// VerifyReread downloads every archive again and compares its SHA-256.
	VerifyReread = "reread"
	// VerifySize relies on the checksum rclone compares during the upload and only checks, with
	// one listing before the set is committed, that every archive exists with the right size.
	VerifySize = "size"
)

type Config struct {
	SchemaVersion int          `json:"schema_version"`
	Rclone        Rclone       `json:"rclone"`
	Discovery     Discovery    `json:"discovery"`
	HostDirs      []HostDir    `json:"host_dirs"`
	SystemPaths   []string     `json:"system_paths"`
	Exclude       Exclude      `json:"exclude"`
	Containers    Filter       `json:"containers"`
	Volumes       Filter       `json:"volumes"`
	SQLite        SQLite       `json:"sqlite"`
	Databases     []DBOverride `json:"databases,omitempty"`
	Strategies    []Strategy   `json:"strategies,omitempty"`
	Compression   int          `json:"gzip_level"`
	Retention     Retention    `json:"retention"`
	Timeouts      Timeouts     `json:"timeouts"`
	VerifyUpload  string       `json:"verify_upload"`
	MaxConcurrent int          `json:"max_concurrent"`
	MinFreeDiskMB int64        `json:"min_free_disk_mb"`
	Restore       Restore      `json:"restore"`
	Schedule      Schedule     `json:"schedule"`
	StatusHistory int          `json:"status_history"`
	Update        Update       `json:"update"`
}

// Default returns the baseline configuration.
// It contains no server-, project- or volume-specific names: everything the
// operator cares about is meant to be configured, not shipped.
func Default() *Config {
	return &Config{
		SchemaVersion: 1,
		Rclone:        Rclone{Remote: "", Path: "gokupper", ExtraFlags: []string{}},
		Discovery:     Discovery{Docker: true, SQLite: true, ProbeDatabases: true, SaveCustomImages: true},
		HostDirs:      []HostDir{},
		SystemPaths: []string{
			"/etc/docker", "/etc/systemd/system", "/etc/cron.d", "/etc/crontab", "/var/spool/cron",
			"/etc/nginx", "/etc/caddy", "/etc/letsencrypt", "/etc/ufw", "/etc/nftables.conf",
			"/etc/iptables", "/etc/fstab", "/etc/hosts", "/etc/ssh/sshd_config",
		},
		Exclude: Exclude{
			Dirnames: []string{"node_modules", "__pycache__", ".venv", ".pytest_cache", ".mypy_cache", ".ruff_cache", ".next/cache"},
			Paths:    []string{"/opt/gokupper/tmp"},
		},
		Volumes: Filter{Exclude: []string{}},
		SQLite: SQLite{
			Roots:    []string{},
			SkipDirs: []string{"node_modules", ".git", "__pycache__", ".venv", ".cache", ".npm", ".cargo", "venv"},
		},
		Compression: 1,
		Retention: Retention{
			Daily: 7, Weekly: 4, Monthly: 6,
			PartialDaily: 7, IncompleteKeepMax: 3, IncompleteMaxAgeDays: 7,
		},
		Timeouts:      Timeouts{ArchiveSeconds: 6 * 3600, Retries: 2, BackoffSeconds: 5, SQLiteBusySeconds: 300},
		VerifyUpload:  VerifyReread,
		MaxConcurrent: 1,
		MinFreeDiskMB: 1024,
		Restore:       Restore{HealthTimeoutSeconds: 120},
		Schedule:      Schedule{OnCalendar: "*-*-* 03:00:00"},
		StatusHistory: 20,
		Update:        Update{Enabled: false, Channel: "stable", OnCalendar: "*-*-* 04:30:00"},
	}
}

// Home returns the Gokupper working directory (GOKUPPER_HOME overrides /opt/gokupper, used by tests).
func Home() string {
	if h := os.Getenv("GOKUPPER_HOME"); h != "" {
		return h
	}
	return "/opt/gokupper"
}

func Path() string { return filepath.Join(Home(), "config.json") }

// Load reads config.json; if it does not exist it returns (Default(), false, nil).
func Load(path string) (*Config, bool, error) {
	return load(path, true)
}

// LoadReadOnly reads config.json without changing its permissions.
func LoadReadOnly(path string) (*Config, bool, error) {
	return load(path, false)
}

func load(path string, enforcePermissions bool) (*Config, bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Default(), false, nil
	}
	if err != nil {
		return nil, false, err
	}
	c := Default()
	// Slices present in the user config replace the defaults; absent keys keep them.
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(c); err != nil {
		return nil, false, fmt.Errorf("config.json: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, false, fmt.Errorf("config.json: trailing data after JSON object")
	}
	if err := c.Validate(); err != nil {
		return nil, false, err
	}
	// 0600 enforcement (config may hold DB overrides).
	if enforcePermissions {
		if st, err := os.Stat(path); err == nil && st.Mode().Perm()&0o077 != 0 {
			_ = os.Chmod(path, 0o600)
		}
	}
	return c, true, nil
}

var repoRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

func (c *Config) Validate() error {
	if c.Compression < 1 || c.Compression > 9 {
		return fmt.Errorf("gzip_level must be 1..9")
	}
	if c.MaxConcurrent < 1 {
		c.MaxConcurrent = 1
	}
	if c.MaxConcurrent > maxConcurrentLimit {
		c.MaxConcurrent = maxConcurrentLimit
	}
	if c.Timeouts.Retries < 0 {
		return fmt.Errorf("timeouts.retries must be >= 0")
	}
	if c.Timeouts.ArchiveSeconds <= 0 {
		c.Timeouts.ArchiveSeconds = 6 * 3600
	}
	if c.Timeouts.SQLiteBusySeconds <= 0 {
		c.Timeouts.SQLiteBusySeconds = 300
	}
	if c.StatusHistory < 1 {
		c.StatusHistory = 20
	}
	// Negative retention values are meaningless; keep explicit 0 (= disabled).
	if c.Retention.PartialDaily < 0 {
		c.Retention.PartialDaily = 7
	}
	if c.Retention.IncompleteKeepMax < 0 {
		c.Retention.IncompleteKeepMax = 3
	}
	if c.Retention.IncompleteMaxAgeDays < 0 {
		c.Retention.IncompleteMaxAgeDays = 7
	}
	switch c.VerifyUpload {
	case VerifyReread, VerifySize:
	case "":
		c.VerifyUpload = VerifyReread
	default:
		return fmt.Errorf("verify_upload must be %q or %q", VerifyReread, VerifySize)
	}
	switch c.SQLite.LockedFallback {
	case "", "fail", "copy":
	default:
		return fmt.Errorf(`sqlite.locked_fallback must be "", "fail" or "copy"`)
	}
	for _, h := range c.HostDirs {
		if !filepath.IsAbs(h.Path) {
			return fmt.Errorf("host_dirs: %q must be absolute", h.Path)
		}
		if h.Mode != "per-child" && h.Mode != "whole" {
			return fmt.Errorf("host_dirs: mode for %q must be per-child or whole", h.Path)
		}
	}
	for _, p := range c.Exclude.Paths {
		if !filepath.IsAbs(p) {
			return fmt.Errorf("exclude.paths: %q must be absolute", p)
		}
	}
	for _, name := range c.Exclude.Dirnames {
		switch strings.TrimSuffix(name, "/") {
		case "data", "storage", "config", "media", "models", "build", "dist", "downloads", "logs", "target":
			return fmt.Errorf("exclude.dirnames: %q is too generic and may hide real data; use exclude.paths", name)
		}
	}
	for _, s := range c.Strategies {
		if s.Action != "stop" {
			return fmt.Errorf("strategies: unknown action %q", s.Action)
		}
	}
	for _, o := range c.Databases {
		if o.Port < 0 || o.Port > 65535 {
			return fmt.Errorf("databases: port for %q must be 0..65535 (0 = auto)", o.Container)
		}
		if strings.ContainsAny(o.Socket, "\x00\r\n") {
			return fmt.Errorf("databases: socket for %q must not contain control characters", o.Container)
		}
	}
	if c.Update.Repo != "" && !repoRe.MatchString(c.Update.Repo) {
		return fmt.Errorf("update.repo: %q must look like owner/name", c.Update.Repo)
	}
	switch c.Update.Channel {
	case "", "stable", "prerelease":
	default:
		return fmt.Errorf(`update.channel must be "", "stable" or "prerelease"`)
	}
	if strings.ContainsAny(c.Update.OnCalendar, "\r\n") {
		return fmt.Errorf("update.on_calendar must not contain newlines")
	}
	return nil
}

// Save writes the config atomically with 0600 permissions: the temporary file is
// created O_EXCL, fsynced and renamed, so a crash never leaves a half-written config.
func (c *Config) Save(path string) error {
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return sysutil.WriteFileAtomic(path, append(b, '\n'), 0o600)
}

// Override finds the DB override for a container name.
func (c *Config) Override(container string) *DBOverride {
	for i := range c.Databases {
		if c.Databases[i].Container == container {
			return &c.Databases[i]
		}
	}
	return nil
}

// StopStrategy returns the strategy for a container, if one is configured.
func (c *Config) StopStrategy(container string) *Strategy {
	for i := range c.Strategies {
		if c.Strategies[i].Container == container {
			return &c.Strategies[i]
		}
	}
	return nil
}
