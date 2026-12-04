// Package discover builds the server inventory: Docker, volumes, bind mounts, projects, SQLite files.
package discover

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// SQLite file classes.
const (
	ClassMain      = "main"
	ClassWAL       = "wal"
	ClassSHM       = "shm"
	ClassJournal   = "journal"
	ClassOldBackup = "old-backup"
	ClassLookalike = "sqlite-like-unverified" // db extension but no SQLite signature (encrypted/other format)
)

var sqliteMagic = []byte("SQLite format 3\x00")

// SQLiteFile is one discovered file.
type SQLiteFile struct {
	Path  string
	Size  int64
	Class string
	Dev   uint64
	Ino   uint64
}

// Media / archive extensions that are never opened (avoids reading big media; SQLite files with
// these extensions are not a realistic case). Extension-less and unknown files are always probed.
var skipExt = map[string]bool{
	".mp4": true, ".mkv": true, ".avi": true, ".mov": true, ".webm": true, ".mp3": true, ".flac": true, ".wav": true,
	".jpg": true, ".jpeg": true, ".png": true, ".gif": true, ".webp": true, ".iso": true, ".zip": true, ".gz": true,
	".tar": true, ".xz": true, ".zst": true, ".7z": true, ".rar": true, ".pdf": true, ".ts": true, ".m4v": true,
	".js": true, ".css": true, ".html": true, ".go": true, ".py": true, ".rs": true, ".so": true, ".o": true,
}

var dbLikeExt = map[string]bool{".db": true, ".sqlite": true, ".sqlite3": true, ".db3": true, ".sdb": true, ".s3db": true}

// ScanOpts configures the SQLite scan.
type ScanOpts struct {
	Roots        []string
	SkipDirs     []string // directory base names never entered
	ExcludePaths []string // absolute paths never entered
}

// ScanSQLite walks roots WITHOUT following symlinks, de-duplicates by (dev,inode), never opens
// non-regular files, and identifies databases by the first 16 bytes.
func ScanSQLite(ctx context.Context, o ScanOpts) ([]SQLiteFile, []string) {
	skip := map[string]bool{}
	for _, d := range o.SkipDirs {
		skip[d] = true
	}
	excl := map[string]bool{}
	for _, p := range o.ExcludePaths {
		excl[filepath.Clean(p)] = true
	}
	seenInode := map[[2]uint64]bool{}
	seenDir := map[[2]uint64]bool{}
	var out []SQLiteFile
	var notes []string
	for _, root := range o.Roots {
		root = filepath.Clean(root)
		if st, err := os.Lstat(root); err != nil || !st.IsDir() {
			continue
		}
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if excl[p] || (p != root && skip[d.Name()]) {
					return filepath.SkipDir
				}
				if st, err := d.Info(); err == nil {
					if s, ok := st.Sys().(*syscall.Stat_t); ok {
						k := [2]uint64{uint64(s.Dev), s.Ino}
						if seenDir[k] { // same directory reachable twice (bind mounts, overlapping roots)
							return filepath.SkipDir
						}
						seenDir[k] = true
					}
				}
				return nil
			}
			if !d.Type().IsRegular() || excl[p] { // symlinks, sockets, pipes, devices are skipped
				return nil
			}
			f := classify(p, d)
			if f == nil {
				return nil
			}
			k := [2]uint64{f.Dev, f.Ino}
			if seenInode[k] {
				return nil
			}
			seenInode[k] = true
			out = append(out, *f)
			return nil
		})
	}
	for _, f := range out {
		if f.Class == ClassLookalike {
			notes = append(notes, "SQLITE_LIKE_UNVERIFIED: "+f.Path+" has a database extension but no SQLite signature (encrypted or other format; not auto-backed-up)")
		}
	}
	return out, notes
}

func classify(p string, d fs.DirEntry) *SQLiteFile {
	info, err := d.Info()
	if err != nil {
		return nil
	}
	f := &SQLiteFile{Path: p, Size: info.Size()}
	if s, ok := info.Sys().(*syscall.Stat_t); ok {
		f.Dev, f.Ino = uint64(s.Dev), s.Ino
	}
	name := d.Name()
	lower := strings.ToLower(name)
	ext := filepath.Ext(lower)
	// Sidecars are recognised separately and are never databases of their own.
	switch {
	case strings.HasSuffix(lower, "-wal"):
		f.Class = ClassWAL
		return f
	case strings.HasSuffix(lower, "-shm"):
		f.Class = ClassSHM
		return f
	case strings.HasSuffix(lower, "-journal"):
		f.Class = ClassJournal
		return f
	}
	if skipExt[ext] || info.Size() < 512 {
		return nil
	}
	fh, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil
	}
	defer fh.Close()
	hdr := make([]byte, 16)
	if n, _ := fh.Read(hdr); n == 16 && bytes.Equal(hdr, sqliteMagic) {
		f.Class = ClassMain
		if looksLikeOldBackup(lower, p) {
			f.Class = ClassOldBackup
		}
		return f
	}
	if dbLikeExt[ext] {
		f.Class = ClassLookalike
		return f
	}
	return nil
}

func looksLikeOldBackup(lower, p string) bool {
	for _, s := range []string{".bak", ".backup", ".old", ".orig", "-backup", "_backup", ".back"} {
		if strings.Contains(lower, s) {
			return true
		}
	}
	return false
}

// Sidecars returns the existing -wal/-shm/-journal files next to a database.
func Sidecars(dbPath string) []string {
	var r []string
	for _, s := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(dbPath + s); err == nil {
			r = append(r, dbPath+s)
		}
	}
	return r
}
