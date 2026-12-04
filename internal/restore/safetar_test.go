package restore

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"testing"
)

type ent struct {
	name, link string
	typ        byte
	data       string
}

func mk(t *testing.T, ents []ent) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "a.tar.gz")
	f, _ := os.Create(p)
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, e := range ents {
		if e.typ == 0 {
			e.typ = tar.TypeReg
		}
		tw.WriteHeader(&tar.Header{Name: e.name, Linkname: e.link, Typeflag: e.typ, Size: int64(len(e.data)), Mode: 0o644})
		if e.data != "" {
			tw.Write([]byte(e.data))
		}
	}
	tw.Close()
	gz.Close()
	f.Close()
	return p
}

func TestValidateArchive(t *testing.T) {
	rules := Rules{Prefixes: []string{"srv/app"}}
	cases := []struct {
		name string
		ents []ent
		ok   bool
	}{
		{"good", []ent{{name: "srv/app", typ: tar.TypeDir}, {name: "srv/app/a.txt", data: "x"}, {name: "srv/app/l", typ: tar.TypeSymlink, link: "/etc/passwd"}}, true},
		{"traversal", []ent{{name: "srv/app/../../etc/x", data: "x"}}, false},
		{"absolute", []ent{{name: "/etc/passwd", data: "x"}}, false},
		{"outside prefix", []ent{{name: "etc/passwd", data: "x"}}, false},
		{"through symlink", []ent{{name: "srv/app/l", typ: tar.TypeSymlink, link: "/etc"}, {name: "srv/app/l/shadow", data: "x"}}, false},
		{"device", []ent{{name: "srv/app/dev", typ: tar.TypeChar}}, false},
		{"hardlink outside", []ent{{name: "srv/app/h", typ: tar.TypeLink, link: "etc/shadow"}}, false},
	}
	for _, c := range cases {
		_, err := ValidateArchive(mk(t, c.ents), rules)
		if (err == nil) != c.ok {
			t.Errorf("%s: err=%v want ok=%v", c.name, err, c.ok)
		}
	}
}

func TestValidateCorrupt(t *testing.T) {
	p := mk(t, []ent{{name: "srv/app/a", data: "hello world hello world"}})
	b, _ := os.ReadFile(p)
	os.WriteFile(p, b[:len(b)-12], 0o600) // truncated
	if _, err := ValidateArchive(p, Rules{Prefixes: []string{"srv/app"}}); err == nil {
		t.Fatal("truncated archive accepted")
	}
	os.WriteFile(p, []byte("not a gzip"), 0o600)
	if _, err := ValidateArchive(p, Rules{Any: true}); err == nil {
		t.Fatal("garbage accepted")
	}
}
