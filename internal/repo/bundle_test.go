package repo

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"

	"gokupper/internal/model"
)

func TestReadBundleRejectsChangedOrUnexpectedMembers(t *testing.T) {
	type entry struct{ name, data string }
	a, b := entry{"sqlite-a.sqlite", "first"}, entry{"sqlite-b.sqlite", "other"}
	var group []model.SourceResult
	for i, id := range []string{"sqlite-a", "sqlite-b"} {
		data := []string{a.data, b.data}[i]
		group = append(group, model.SourceResult{Source: model.Source{ID: id}, Archive: &model.ArchiveRecord{
			Member: &model.SQLiteMember{SHA256: Sum([]byte(data)), Size: int64(len(data))},
		}})
	}
	for name, entries := range map[string][]entry{
		"valid":                      {a, b},
		"tampered unselected member": {a, {b.name, "wrong"}},
		"duplicate":                  {a, a, b},
		"missing":                    {a},
		"traversal":                  {a, b, {"../outside", "extra"}},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			tw := tar.NewWriter(gz)
			for _, e := range entries {
				if err := tw.WriteHeader(&tar.Header{Name: e.name, Mode: 0600, Size: int64(len(e.data)), Typeflag: tar.TypeReg}); err != nil {
					t.Fatal(err)
				}
				if _, err := tw.Write([]byte(e.data)); err != nil {
					t.Fatal(err)
				}
			}
			if err := tw.Close(); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			err := readMembers(&buf, group, dir, map[string]bool{"sqlite-a": true})
			if name != "valid" {
				if err == nil {
					t.Fatal("invalid bundle accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(filepath.Join(dir, a.name)); err != nil || string(got) != a.data {
				t.Fatalf("selected member: %q, %v", got, err)
			}
			if _, err := os.Stat(filepath.Join(dir, b.name)); !os.IsNotExist(err) {
				t.Fatal("staged unselected member")
			}
		})
	}
}
