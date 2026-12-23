package discover

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"gokupper/internal/sqlite"
)

func mkdb(t *testing.T, p string) {
	t.Helper()
	b := make([]byte, 4096)
	copy(b, sqlite.Magic)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestScanSQLite(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "app/data"), 0o755)
	os.MkdirAll(filepath.Join(root, "app/node_modules/x"), 0o755)
	mkdb(t, filepath.Join(root, "app/data/main.db"))
	mkdb(t, filepath.Join(root, "app/data/noext"))          // no extension
	mkdb(t, filepath.Join(root, "app/data/old.db.bak"))     // old backup copy
	mkdb(t, filepath.Join(root, "app/node_modules/x/n.db")) // skipped dir
	os.WriteFile(filepath.Join(root, "app/data/main.db-wal"), make([]byte, 600), 0o600)
	os.WriteFile(filepath.Join(root, "app/data/main.db-shm"), make([]byte, 600), 0o600)
	os.WriteFile(filepath.Join(root, "app/data/main.db-journal"), make([]byte, 600), 0o600)
	os.WriteFile(filepath.Join(root, "app/data/fake.db"), bytes.Repeat([]byte("x"), 2048), 0o600) // sqlite-like, other format
	os.WriteFile(filepath.Join(root, "app/data/notes.txt"), []byte("SQLite format 3"), 0o600)     // too small / text
	os.Link(filepath.Join(root, "app/data/main.db"), filepath.Join(root, "app/data/hard.db"))     // same inode
	os.Symlink(root, filepath.Join(root, "app/loop"))                                             // directory loop
	os.Symlink(filepath.Join(root, "app/data/main.db"), filepath.Join(root, "app/link.db"))       // file symlink
	syscall.Mkfifo(filepath.Join(root, "app/data/pipe.db"), 0o600)                                // special file: must not block

	found, notes := ScanSQLite(context.Background(), ScanOpts{Roots: []string{root, filepath.Join(root, "app")}, SkipDirs: []string{"node_modules"}})
	got := map[string]string{}
	for _, f := range found {
		got[filepath.Base(f.Path)] = f.Class
	}
	mains := 0
	for n, c := range got {
		if c == ClassMain {
			mains++
			t.Logf("main: %s", n)
		}
	}
	if mains != 2 { // main.db(+hard link, one inode) and noext
		t.Fatalf("want 2 main DBs (dedup by inode), got %d: %v", mains, got)
	}
	if got["noext"] != ClassMain {
		t.Fatal("extensionless sqlite file not detected")
	}
	if got["old.db.bak"] != ClassOldBackup {
		t.Fatalf("old backup class: %v", got["old.db.bak"])
	}
	if got["main.db-wal"] != ClassWAL || got["main.db-shm"] != ClassSHM || got["main.db-journal"] != ClassJournal {
		t.Fatalf("sidecar classes wrong: %v", got)
	}
	if got["fake.db"] != ClassLookalike || len(notes) == 0 {
		t.Fatal("lookalike must be reported")
	}
	if _, ok := got["n.db"]; ok {
		t.Fatal("skip dir was scanned")
	}
	if _, ok := got["notes.txt"]; ok {
		t.Fatal("text file mis-detected")
	}
	if _, ok := got["pipe.db"]; ok {
		t.Fatal("fifo opened")
	}
}

func TestSQLiteBackupWALConsistent(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 missing")
	}
	dir := t.TempDir()
	db := filepath.Join(dir, "w.db")
	out, err := exec.Command("sqlite3", db, "PRAGMA journal_mode=WAL; create table t(a); insert into t values(1),(2),(3);").CombinedOutput()
	if err != nil {
		t.Fatal(err, string(out))
	}
	// keep a connection open so committed data lives in the -wal file only
	hold := exec.Command("sqlite3", db)
	in, _ := hold.StdinPipe()
	hold.Start()
	in.Write([]byte("PRAGMA wal_autocheckpoint=0; insert into t values(4);\n.shell sleep 3\n"))
	defer func() { in.Close(); hold.Process.Kill(); hold.Wait() }()
	bk := filepath.Join(dir, "b.db")
	if out, err := exec.Command("sqlite3", db, ".backup main '"+bk+"'").CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	out, _ = exec.Command("sqlite3", "-readonly", bk, "select count(*) from t; pragma integrity_check;").CombinedOutput()
	if string(out) != "4\nok\n" && string(out) != "3\nok\n" {
		t.Fatalf("unexpected backup content %q", out)
	}
}
