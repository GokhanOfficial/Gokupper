// Package model holds the data types shared between discovery, backup and restore.
package model

import (
	"fmt"
	"strings"
	"time"
)

// Source states.
const (
	StateDetected       = "detected"
	StateProtected      = "protected"
	StateExcluded       = "excluded"
	StateUnsupported    = "unsupported"
	StateFailed         = "failed"
	StateRequiresConfig = "requires_configuration"
)

// Source kinds.
const (
	KindConfig          = "config"
	KindDockerInventory = "docker-inventory"
	KindSystemConfig    = "system-config"
	KindPostgres        = "postgres"
	KindPostgresGlobals = "postgres-globals"
	KindMongo           = "mongodb"
	KindMySQL           = "mysql"
	KindMySQLUsers      = "mysql-users"
	KindRedis           = "redis"
	KindSQLite          = "sqlite"
	KindVolume          = "volume"
	KindProject         = "project"
	KindBind            = "bind"
	KindFiles           = "files"
	KindImage           = "image"
)

// IsDatabase reports whether kind is the dump of a database server (SQLite files are not).
func IsDatabase(kind string) bool {
	switch kind {
	case KindPostgres, KindPostgresGlobals, KindMongo, KindMySQL, KindMySQLUsers, KindRedis:
		return true
	}
	return false
}

// Source is one logical unit of backup and restore.
type Source struct {
	ID          string            `json:"id"`
	Kind        string            `json:"kind"`
	Name        string            `json:"name"`
	State       string            `json:"state"`
	Reason      string            `json:"reason,omitempty"`
	Path        string            `json:"path,omitempty"`
	Container   string            `json:"container,omitempty"`
	Volume      string            `json:"volume,omitempty"`
	Project     string            `json:"compose_project,omitempty"`
	Group       string            `json:"group,omitempty"`
	DBType      string            `json:"db_type,omitempty"`
	DBName      string            `json:"db_name,omitempty"`
	DBVersion   string            `json:"db_version,omitempty"`
	Image       string            `json:"image,omitempty"`
	Excludes    []string          `json:"excludes,omitempty"`
	Files       []string          `json:"files,omitempty"`
	Notes       []string          `json:"notes,omitempty"`
	Meta        map[string]string `json:"meta,omitempty"`
	RestoreRank int               `json:"restore_rank"`
}

// Note appends a human-readable note (consistency limitation, etc).
func (s *Source) Note(n string) { s.Notes = append(s.Notes, n) }

const coldDatabaseNote = "cold copy of stopped database container "

// NoteColdDatabase marks a volume that holds the raw data files of a stopped database.
func (s *Source) NoteColdDatabase(container string) { s.Note(coldDatabaseNote + container) }

// ColdDatabase returns the container recorded by NoteColdDatabase, or "".
func (s *Source) ColdDatabase() string {
	for _, n := range s.Notes {
		if c, ok := strings.CutPrefix(n, coldDatabaseNote); ok {
			return c
		}
	}
	return ""
}

// Required reports whether a failure of this source makes the set incomplete.
func (s *Source) Required() bool {
	return s.State == StateDetected || s.State == StateFailed || s.State == StateRequiresConfig
}

// A bundle contains only regular files named <source_id>.sqlite. These are
// limits on the actual snapshots, including any pages copied from the WAL.
const (
	SQLiteMemberLimit = 8 << 20
	SQLiteBundleLimit = 64 << 20
	SQLiteBundleCount = 256
)

type SQLiteMetadata struct {
	Integrity string   `json:"integrity,omitempty"`
	Sidecars  []string `json:"sidecars_seen,omitempty"`
	Mode      uint32   `json:"mode,omitempty"`
	Uid       int      `json:"uid,omitempty"`
	Gid       int      `json:"gid,omitempty"`
	HasOwner  bool     `json:"has_owner,omitempty"`
}

type SQLiteMember struct {
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	SQLiteMetadata
}

// ArchiveRecord describes one uploaded archive in the manifest.
type ArchiveRecord struct {
	Member      *SQLiteMember `json:"sqlite_member,omitempty"`
	SourceID    string        `json:"source_id"`
	Kind        string        `json:"kind"`
	Path        string        `json:"path"` // relative to the set directory
	Size        int64         `json:"size"`
	RawSize     int64         `json:"raw_size"`
	SHA256      string        `json:"sha256"`
	DurationMS  int64         `json:"duration_ms"`
	Verified    bool          `json:"verified"`
	VerifyMode  string        `json:"verify_mode,omitempty"`
	Warnings    []string      `json:"warnings,omitempty"`
	CompletedAt time.Time     `json:"completed_at"`
}

// SourceResult is the per-source outcome recorded in the manifest.
type SourceResult struct {
	Source  Source         `json:"source"`
	Archive *ArchiveRecord `json:"archive,omitempty"`
	Error   string         `json:"error,omitempty"`
	Code    string         `json:"code,omitempty"`
}

// Old readers accept every integer format_version without checking it.
// A named format makes those readers reject the manifest at decode time.
type Format int

const (
	LegacyFormat Format = 1
	BundleFormat Format = 2
)

func (f Format) MarshalJSON() ([]byte, error) {
	switch f {
	case 0:
		return []byte("0"), nil
	case LegacyFormat:
		return []byte("1"), nil
	case BundleFormat:
		return []byte(`"sqlite-bundles-v2"`), nil
	}
	return nil, fmt.Errorf("unknown manifest format %d", f)
}

func (f *Format) UnmarshalJSON(b []byte) error {
	switch string(b) {
	case "0", "1":
		*f = LegacyFormat
	case `"sqlite-bundles-v2"`:
		*f = BundleFormat
	default:
		return fmt.Errorf("unsupported manifest format_version %s, update gokupper", b)
	}
	return nil
}

// Manifest is the recovery manifest of one backup set.
type Manifest struct {
	SchemaVersion   int            `json:"schema_version"`
	FormatVersion   Format         `json:"format_version"`
	GokupperVersion string         `json:"gokupper_version"`
	SetID           string         `json:"set_id"`
	Hostname        string         `json:"hostname"`
	OS              string         `json:"os"`
	Arch            string         `json:"arch"`
	CreatedAt       time.Time      `json:"created_at"`
	FinishedAt      time.Time      `json:"finished_at"`
	Complete        bool           `json:"complete"`
	Partial         bool           `json:"partial,omitempty"` // single-source run
	Compression     int            `json:"gzip_level"`
	Results         []SourceResult `json:"results"`
	DockerVersion   string         `json:"docker_version,omitempty"`
	RestoreOrder    []string       `json:"restore_order"`
	RequiredTools   []string       `json:"required_tools"`
	Consistency     []string       `json:"consistency_notes,omitempty"`
	ConfigSHA256    string         `json:"config_sha256,omitempty"`
}

// Complete marker contents.
type Complete struct {
	SetID          string    `json:"set_id"`
	CompletedAt    time.Time `json:"completed_at"`
	ManifestSHA256 string    `json:"manifest_sha256"`
	ChecksumsSHA   string    `json:"checksums_sha256"`
	ArchiveCount   int       `json:"archive_count"`
	TotalSize      int64     `json:"total_size"`
}

// Latest pointer.
type Latest struct {
	SetID     string    `json:"set_id"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Archives groups backed-up sources by physical object in order of first appearance.
func Archives(results []SourceResult) [][]SourceResult {
	var groups [][]SourceResult
	index := make(map[string]int)
	for _, r := range results {
		if r.Archive == nil {
			continue
		}
		path := r.Archive.Path
		i, ok := index[path]
		if !ok {
			i = len(groups)
			index[path] = i
			groups = append(groups, nil)
		}
		groups[i] = append(groups[i], r)
	}
	return groups
}
