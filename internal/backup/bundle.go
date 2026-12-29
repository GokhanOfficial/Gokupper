package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"time"

	"gokupper/internal/model"
	"gokupper/internal/stream"
)

func bundleCandidate(s *model.Source) bool {
	if s.Kind != model.KindSQLite || s.Meta["stop"] != "" {
		return false
	}
	n, err := strconv.ParseInt(s.Meta["size"], 10, 64)
	return err == nil && n <= model.SQLiteMemberLimit
}

// Hold one batch of checked copies. Discovery sizes are only hints: a WAL
// or a growing database may make the actual snapshot much larger.
func (r *Runner) backupSQLite(ctx context.Context, jobs []*model.Source, base string, final bool) []*model.Source {
	var batch []*sqliteCopy
	var bytes int64
	var deferred []*model.Source
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if r.uploadSQLite(ctx, batch, base, final) {
			for _, c := range batch {
				deferred = append(deferred, c.source)
			}
		}
		for _, c := range batch {
			c.cleanup()
		}
		batch = nil
		bytes = 0
	}
	for _, s := range jobs {
		if ctx.Err() != nil {
			break
		}
		var c *sqliteCopy
		start := time.Now()
		err, _ := r.retryArchive(ctx, s.ID, "", false, func(actx context.Context) error {
			var err error
			c, err = r.snapshotSQLite(actx, s)
			return err
		})
		r.dbDur += time.Since(start)
		if errors.Is(err, ErrLocalDisk) && len(batch) > 0 {
			// Release staged copies before failing a database for lack of space.
			flush()
			actx, cancel := context.WithTimeout(ctx, time.Duration(r.Cfg.Timeouts.ArchiveSeconds)*time.Second)
			c, err = r.snapshotSQLite(actx, s)
			cancel()
		}
		if err != nil {
			r.recordResult(s, &model.SourceResult{Source: *s, Error: err.Error(), Code: classify(err)})
			continue
		}
		if c.size > model.SQLiteMemberLimit || bytes+c.size > model.SQLiteBundleLimit {
			flush()
		}
		batch = append(batch, c)
		bytes += c.size
		if len(batch) == model.SQLiteBundleCount || c.size > model.SQLiteMemberLimit || bytes == model.SQLiteBundleLimit {
			flush()
		}
	}
	flush()
	return deferred
}

// Retry the same snapshots on upload failure. Only a deferred rate-limit
// retry takes fresh snapshots, so it cannot pin temporary disk indefinitely.
func (r *Runner) uploadSQLite(ctx context.Context, batch []*sqliteCopy, base string, final bool) bool {
	first := batch[0].source
	id := first.ID
	var prod stream.Producer
	var entries []stream.Entry
	if len(batch) == 1 {
		prod = batch[0].standalone().prod
	} else {
		id = "bundle-" + id
		for _, c := range batch {
			entries = append(entries, stream.Entry{Name: c.source.ID + ".sqlite", Path: c.path, Digest: sha256.New()})
		}
		prod = stream.FilesProducer(entries)
	}
	rel := base + "/sqlite/" + id + ".tar.gz"
	var rec *model.ArchiveRecord
	err, limited := r.retryArchive(ctx, id, rel, final, func(actx context.Context) error {
		var err error
		rec, err = r.upload(actx, first, base, rel, prod, time.Now())
		return err
	})
	if limited && !final && ctx.Err() == nil {
		r.Log.Printf("deferring rate-limited SQLite archive %s: %v", id, err)
		return true
	}
	if err == nil {
		r.Log.Printf("SQLite archive %s: %d databases, %d bytes", id, len(batch), rec.Size)
	}
	for i, c := range batch {
		res := &model.SourceResult{Source: *c.source}
		if err != nil {
			res.Error, res.Code = err.Error(), classify(err)
		} else {
			a := *rec
			a.SourceID = c.source.ID
			if len(batch) > 1 {
				a.Member = &model.SQLiteMember{Size: c.size, SHA256: hex.EncodeToString(entries[i].Digest.Sum(nil)), SQLiteMetadata: c.meta.SQLiteMetadata}
			}
			res.Archive = &a
		}
		r.recordResult(c.source, res)
	}
	return false
}
