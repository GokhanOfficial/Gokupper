// Package restore implements disaster recovery: verified downloads, safe extraction and ordered restore.
package restore

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Rules describe where archive members are allowed to live.
type Rules struct {
	// Prefixes: members must equal one of these or be below it (relative, slash separated).
	Prefixes []string
	// Exact: members must equal one of these (used for non-recursive file lists).
	Exact []string
	// Any: every relative name is allowed (volume archives extracted into one directory).
	Any bool
}

func cleanMember(name string) (string, error) {
	if name == "" || strings.ContainsRune(name, 0) {
		return "", errors.New("empty or NUL member name")
	}
	if strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("absolute path in archive: %q", name)
	}
	for _, p := range strings.Split(name, "/") {
		if p == ".." {
			return "", fmt.Errorf("path traversal in archive: %q", name)
		}
	}
	c := path.Clean(name)
	return c, nil
}

func (r Rules) allows(c string) bool {
	if r.Any {
		return true
	}
	for _, e := range r.Exact {
		if c == e {
			return true
		}
	}
	for _, p := range r.Prefixes {
		if c == p || strings.HasPrefix(c, p+"/") {
			return true
		}
		// parent directories of an allowed prefix (tar may store them) are harmless to skip
	}
	return false
}

// ValidateArchive scans a .tar.gz and rejects malicious or misplaced members:
// traversal, absolute names, device nodes, members outside the expected location,
// hardlinks pointing outside, and any member written *through* a symlink created earlier in the archive.
func ValidateArchive(file string, rules Rules) (int, error) {
	f, err := os.Open(file)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return 0, fmt.Errorf("corrupt gzip: %w", err)
	}
	tr := tar.NewReader(gz)
	symlinks := map[string]bool{}
	n := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return n, fmt.Errorf("corrupt tar: %w", err)
		}
		n++
		c, err := cleanMember(h.Name)
		if err != nil {
			return n, err
		}
		if !rules.allows(c) {
			return n, fmt.Errorf("member %q is outside the expected restore location", h.Name)
		}
		for dir := path.Dir(c); dir != "." && dir != "/"; dir = path.Dir(dir) {
			if symlinks[dir] {
				return n, fmt.Errorf("member %q would be written through a symlink", h.Name)
			}
		}
		switch h.Typeflag {
		case tar.TypeReg, tar.TypeDir, tar.TypeFifo, tar.TypeGNUSparse, tar.TypeXGlobalHeader:
		case tar.TypeSymlink:
			symlinks[c] = true
		case tar.TypeLink:
			lc, err := cleanMember(strings.TrimPrefix(h.Linkname, "./"))
			if err != nil || !rules.allows(lc) {
				return n, fmt.Errorf("hardlink %q points outside the restore location", h.Name)
			}
			if symlinks[lc] {
				return n, fmt.Errorf("hardlink %q points at a symlink", h.Name)
			}
		default:
			return n, fmt.Errorf("member %q has forbidden type %q (device/special)", h.Name, string(h.Typeflag))
		}
		if _, err := io.Copy(io.Discard, tr); err != nil { // forces full read: detects truncation
			return n, fmt.Errorf("corrupt tar data: %w", err)
		}
	}
	if err := drain(gz); err != nil {
		return n, err
	}
	return n, nil
}

func drain(r io.Reader) error {
	_, err := io.Copy(io.Discard, r)
	if err != nil {
		return fmt.Errorf("corrupt archive: %w", err)
	}
	return nil
}

// ExtractEntries copies selected regular members to dir (flat, fixed names only) - used for
// DB / SQLite archives where nothing is extracted to arbitrary paths.
func ExtractEntries(file, dir string, names ...string) (map[string]string, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	out := map[string]string{}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg || !want[h.Name] || strings.ContainsAny(h.Name, "/\\") {
			continue
		}
		dst := filepath.Join(dir, "entry-"+h.Name)
		w, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return nil, err
		}
		if _, err := io.Copy(w, tr); err != nil {
			w.Close()
			return nil, err
		}
		if err := w.Close(); err != nil {
			return nil, err
		}
		out[h.Name] = dst
	}
	return out, nil
}
