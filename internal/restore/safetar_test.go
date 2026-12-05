package restore

import (
	"archive/tar"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type ent struct {
	name, link string
	typ        byte
	data       string
	mode       int64
	pax        map[string]string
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
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		tw.WriteHeader(&tar.Header{Name: e.name, Linkname: e.link, Typeflag: e.typ, Size: int64(len(e.data)), Mode: mode, PAXRecords: e.pax})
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
		{"fifo", []ent{{name: "srv/app/pipe", typ: tar.TypeFifo}}, false},
		{"hardlink outside", []ent{{name: "srv/app/h", typ: tar.TypeLink, link: "etc/shadow"}}, false},
		// Hardlinks and symlinks are still allowed where they are safe.
		{"hardlink inside", []ent{{name: "srv/app/a.txt", data: "x"}, {name: "srv/app/h", typ: tar.TypeLink, link: "srv/app/a.txt"}}, true},
		// Benign xattrs, POSIX ACLs and SGID directories are preserved; only privilege-carrying attributes are refused.
		{"user xattr", []ent{{name: "srv/app/a.txt", data: "x", pax: map[string]string{"SCHILY.xattr.user.comment": "hi"}}}, true},
		{"posix acl", []ent{{name: "srv/app/a.txt", data: "x", pax: map[string]string{"SCHILY.acl.access": "user::rwx"}}}, true},
		{"sgid dir", []ent{{name: "srv/app/shared", typ: tar.TypeDir, mode: 0o2775}}, true},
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

// Privilege-carrying modes and attributes are the members a hostile archive uses
// to escalate after extraction, so each one must be refused with a clear reason.
func TestValidateArchiveRejectsPrivilegeCarryingMembers(t *testing.T) {
	rules := Rules{Prefixes: []string{"srv/app"}}
	cases := []struct {
		name string
		ents []ent
		want string
	}{
		{
			name: "setuid",
			ents: []ent{{name: "srv/app/a", data: "x", mode: 0o4755}},
			want: "setuid/setgid",
		},
		{
			name: "setgid",
			ents: []ent{{name: "srv/app/a", data: "x", mode: 0o2755}},
			want: "setuid/setgid",
		},
		{
			name: "setuid dir",
			ents: []ent{{name: "srv/app/d", typ: tar.TypeDir, mode: 0o4755}},
			want: "setuid/setgid",
		},
		{
			name: "security xattr",
			ents: []ent{{name: "srv/app/a", data: "x", pax: map[string]string{"SCHILY.xattr.security.capability": "AAAA"}}},
			want: "forbidden PAX attribute SCHILY.xattr.security.capability",
		},
		{
			name: "fifo",
			ents: []ent{{name: "srv/app/pipe", typ: tar.TypeFifo}},
			want: "forbidden type",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n, err := ValidateArchive(mk(t, c.ents), rules)
			if err == nil {
				t.Fatalf("archive with %s member was accepted", c.name)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error %q does not contain %q", err, c.want)
			}
			if n != 1 {
				t.Errorf("rejected at member %d, want 1", n)
			}
		})
	}
}
