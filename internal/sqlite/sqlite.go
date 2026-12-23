// Package sqlite recognizes SQLite database files and the messages of the sqlite3 CLI.
package sqlite

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// Magic starts every SQLite database file.
const Magic = "SQLite format 3\x00"

func readHeader(path string, n int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	h := make([]byte, n)
	_, err = io.ReadFull(f, h)
	return h, err
}

// CheckHeader rejects anything that is not a SQLite database file.
func CheckHeader(path string) error {
	h, err := readHeader(path, len(Magic))
	if err != nil {
		return fmt.Errorf("sqlite file is unreadable: %w", err)
	}
	if string(h) != Magic {
		return errors.New("sqlite file is corrupt: missing SQLite header")
	}
	return nil
}

// IsWAL reports whether the database file uses the WAL journal mode, read from the 100-byte
// SQLite header: write version and read version are both 2 in WAL mode, 1 in rollback-journal
// mode. An unreadable or non-SQLite file is reported as "not WAL".
func IsWAL(path string) bool {
	h, err := readHeader(path, 100)
	return err == nil && string(h[:len(Magic)]) == Magic && h[18] == 2 && h[19] == 2
}

// IsLocked reports whether sqlite3 failed because another process holds a lock.
func IsLocked(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "database is locked") || strings.Contains(m, "database table is locked")
}

// UnsupportedCollation reports whether a check failed only because the sqlite3 CLI lacks the
// application's loadable collation extension (Anki's "unicase"); the file itself may be intact.
func UnsupportedCollation(msg string) bool {
	m := strings.ToLower(msg)
	return strings.Contains(m, "no such collation sequence") || strings.Contains(m, "unknown collation")
}
