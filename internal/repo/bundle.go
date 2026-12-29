package repo

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gokupper/internal/model"
)

// Validate the whole mapping even for --source and incomplete restores.
// A physical path cannot mean two different archives or mix formats.
func checkBundles(m *model.Manifest) error {
	seen := map[string]bool{}
	for _, group := range model.Archives(m.Results) {
		first := group[0].Archive
		if len(group) == 1 && first.Member == nil && !strings.HasPrefix(first.Path, "sqlite/bundle-") {
			continue
		}
		if m.FormatVersion != model.BundleFormat || len(group) < 2 || len(group) > model.SQLiteBundleCount ||
			!strings.HasPrefix(first.Path, "sqlite/bundle-") || !filepath.IsLocal(first.Path) || filepath.Dir(first.Path) != "sqlite" {
			return fmt.Errorf("invalid SQLite bundle %q", first.Path)
		}
		var total int64
		for _, r := range group {
			a, id := r.Archive, r.Source.ID
			if a.Member == nil || !a.Verified || a.Kind != model.KindSQLite || r.Source.Kind != model.KindSQLite ||
				id != a.SourceID || !strings.HasPrefix(id, "sqlite-") || strings.ContainsAny(id, "/\\\x00") || seen[id] ||
				a.Size != first.Size || a.SHA256 != first.SHA256 || a.RawSize != first.RawSize {
				return fmt.Errorf("inconsistent SQLite bundle %q for %q", first.Path, id)
			}
			seen[id] = true
			digest, err := hex.DecodeString(a.Member.SHA256)
			if err != nil || len(digest) != sha256.Size || a.Member.Size <= 0 || a.Member.Size > model.SQLiteMemberLimit {
				return fmt.Errorf("invalid SQLite member for %q", id)
			}
			total += a.Member.Size
		}
		if total > model.SQLiteBundleLimit {
			return fmt.Errorf("oversized SQLite bundle %q", first.Path)
		}
	}
	return nil
}

// ReadBundle checks the compressed object and every member in one read.
// For restore, stage only selected IDs in a private temporary directory.
// Nothing in that directory may be used until the entire read succeeds.
func (r *Repo) ReadBundle(ctx context.Context, base string, group []model.SourceResult, dir string, selected map[string]bool) error {
	a := group[0].Archive
	err := r.RC.Retry(ctx, func() error {
		reader, writer := io.Pipe()
		h := hashCounter{Hash: sha256.New()}
		done := make(chan error, 1)
		go func() {
			err := r.RC.Cat(ctx, base+"/"+a.Path, io.MultiWriter(&h, writer))
			writer.CloseWithError(err)
			done <- err
		}()
		err := readMembers(reader, group, dir, selected)
		reader.Close()
		remoteErr := <-done
		if err != nil {
			return err
		}
		if remoteErr != nil {
			return remoteErr
		}
		if h.n != a.Size || hex.EncodeToString(h.Sum(nil)) != a.SHA256 {
			return fmt.Errorf("size or sha256 mismatch for %s", a.Path)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("%w: %s: %w", ErrVerification, a.Path, err)
	}
	return nil
}

func readMembers(src io.Reader, group []model.SourceResult, dir string, selected map[string]bool) error {
	want := make(map[string]model.SourceResult, len(group))
	for _, r := range group {
		want[r.Source.ID+".sqlite"] = r
	}
	gz, err := gzip.NewReader(src)
	if err != nil {
		return err
	}
	defer gz.Close()
	// Bound tar metadata and padding as well as payloads.
	raw := &io.LimitedReader{R: gz, N: model.SQLiteBundleLimit + (1 << 20)}
	tr := tar.NewReader(raw)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		r, ok := want[hdr.Name]
		if !ok || hdr.Typeflag != tar.TypeReg || hdr.Size != r.Archive.Member.Size || hdr.Mode != 0600 || len(hdr.PAXRecords) != 0 {
			return fmt.Errorf("unexpected SQLite bundle entry %q", hdr.Name)
		}
		delete(want, hdr.Name)
		h := sha256.New()
		var dst io.Writer = h
		var f *os.File
		if selected[r.Source.ID] {
			f, err = os.OpenFile(filepath.Join(dir, r.Source.ID+".sqlite"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			dst = io.MultiWriter(h, f)
		}
		n, err := io.Copy(dst, tr)
		if f != nil {
			err = errors.Join(err, f.Close())
		}
		if err != nil {
			return err
		}
		if n != hdr.Size || hex.EncodeToString(h.Sum(nil)) != r.Archive.Member.SHA256 {
			return fmt.Errorf("sha256 mismatch for SQLite member %s", r.Source.ID)
		}
	}
	if len(want) != 0 {
		return fmt.Errorf("SQLite bundle missing %d member(s)", len(want))
	}
	// Read through the gzip trailer, including its CRC, and reject appended data.
	n, err := io.Copy(io.Discard, raw)
	if err != nil {
		return err
	}
	if n != 0 || raw.N == 0 {
		return errors.New("unexpected data after SQLite bundle")
	}
	return nil
}
