package catalog

import (
	"context"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/tidy"
)

// Where a pack's checksums came from.
const (
	PackUploaded = "upload"   // the bytes sent
	PackRead     = "read"     // the pack, downloaded and decrypted in full
	PackProvider = "provider" // the storage's word: not yet confirmed
)

// PackRecord is what one pack in a repository's storage should be.
type PackRecord struct {
	ID          string
	Size        int64
	SHA256, MD5 []byte // empty when not known
	Origin      string
	RecordedAt  time.Time
	ReadAt      time.Time // when it was last read in full and found good
	ETag        string    // what an S3 provider last reported for it
	Problem     string    // what the last verify found wrong with its contents
}

// Confirmed says whether the pack is known to have been good once, and not
// only to be unchanged since it was first seen.
func (p PackRecord) Confirmed() bool { return p.Origin == PackUploaded || p.Origin == PackRead }

// PackChange is a pack that was written, or one that was deleted.
type PackChange struct {
	PackRecord
	Deleted bool
}

// ApplyPackChanges saves changes in their order, all or none. Saving the same
// ones again changes nothing.
func (c *Catalog) ApplyPackChanges(ctx context.Context, repoID string, changes []PackChange) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tidy.Rollback(tx)
	put, err := tx.PrepareContext(ctx, `INSERT INTO pack_records (repository_id, pack_id, size, sha256, md5, origin, recorded_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (repository_id, pack_id) DO UPDATE SET size = excluded.size, sha256 = excluded.sha256,
			md5 = excluded.md5, origin = excluded.origin, recorded_at = excluded.recorded_at`)
	if err != nil {
		return err
	}
	defer tidy.CloseWarn("statement", put)
	for _, p := range changes {
		if p.Deleted {
			_, err = tx.ExecContext(ctx, `DELETE FROM pack_records WHERE repository_id = ? AND pack_id = ?`, repoID, p.ID)
		} else {
			_, err = put.ExecContext(ctx, repoID, p.ID, p.Size, p.SHA256, p.MD5, p.Origin, formatTime(p.RecordedAt))
		}
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// PackRecords returns every pack recorded for a repository, by ID.
func (c *Catalog) PackRecords(ctx context.Context, repoID string) (map[string]PackRecord, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT pack_id, size, sha256, md5, origin, recorded_at, read_at, etag, problem
		FROM pack_records WHERE repository_id = ?`, repoID)
	if err != nil {
		return nil, err
	}
	defer tidy.CloseWarn("rows", rows)
	out := map[string]PackRecord{}
	for rows.Next() {
		var p PackRecord
		var at, read string
		if err := rows.Scan(&p.ID, &p.Size, &p.SHA256, &p.MD5, &p.Origin, &at, &read, &p.ETag, &p.Problem); err != nil {
			return nil, err
		}
		if p.RecordedAt, err = time.Parse(time.RFC3339Nano, at); err != nil {
			return nil, err
		}
		if p.ReadAt, err = parseMaybe(read); err != nil {
			return nil, err
		}
		out[p.ID] = p
	}
	return out, rows.Err()
}

// PackCheck is what a verify found out about one pack.
type PackCheck struct {
	ID          string
	Size        int64
	SHA256, MD5 []byte
	ETag        string
	Read        bool   // downloaded, decrypted and found good
	Problem     string // what is wrong with its contents
}

// SavePackChecks saves what a verify found. Checksums taken at upload are never
// replaced, and those of the storage only by a full read. A pack without a
// record gets one.
func (c *Catalog) SavePackChecks(ctx context.Context, repoID string, checks []PackCheck, at time.Time) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tidy.Rollback(tx)
	put, err := tx.PrepareContext(ctx, `INSERT INTO pack_records
		(repository_id, pack_id, size, sha256, md5, origin, recorded_at, checked_at, read_at, etag, problem)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (repository_id, pack_id) DO UPDATE SET
			sha256 = CASE WHEN length(sha256) = 0 OR (origin = 'provider' AND excluded.origin = 'read') THEN excluded.sha256 ELSE sha256 END,
			md5 = CASE WHEN length(md5) = 0 OR (origin = 'provider' AND excluded.origin = 'read') THEN excluded.md5 ELSE md5 END,
			origin = CASE WHEN origin = 'provider' THEN excluded.origin ELSE origin END,
			checked_at = excluded.checked_at,
			read_at = CASE WHEN excluded.read_at != '' THEN excluded.read_at ELSE read_at END,
			etag = CASE WHEN excluded.etag != '' THEN excluded.etag ELSE etag END,
			problem = excluded.problem`)
	if err != nil {
		return err
	}
	defer tidy.CloseWarn("statement", put)
	now := formatTime(at)
	for _, p := range checks {
		origin, read := PackProvider, ""
		if p.Read {
			origin, read = PackRead, now
		}
		// The columns hold no NULL, which is what a nil slice would be.
		if _, err := put.ExecContext(ctx, repoID, p.ID, p.Size, append([]byte{}, p.SHA256...), append([]byte{}, p.MD5...),
			origin, now, now, read, p.ETag, p.Problem); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeletePackRecords forgets packs that are gone.
func (c *Catalog) DeletePackRecords(ctx context.Context, repoID string, ids []string) error {
	changes := make([]PackChange, 0, len(ids))
	for _, id := range ids {
		changes = append(changes, PackChange{Deleted: true, PackRecord: PackRecord{ID: id}})
	}
	return c.ApplyPackChanges(ctx, repoID, changes)
}

// PackBytes is the size of all packs recorded for a repository.
func (c *Catalog) PackBytes(ctx context.Context, repoID string) (n int64, err error) {
	err = c.db.QueryRowContext(ctx, `SELECT coalesce(sum(size), 0) FROM pack_records WHERE repository_id = ?`, repoID).Scan(&n)
	return n, err
}

// DataPackBytes is the size of the recorded packs that hold data, not folder
// listings.
func (c *Catalog) DataPackBytes(ctx context.Context, repoID string) (n int64, err error) {
	err = c.db.QueryRowContext(ctx, `SELECT coalesce(sum(size), 0) FROM pack_records WHERE repository_id = ? AND pack_id LIKE 'p%'`, repoID).Scan(&n)
	return n, err
}

// CountPackRecords is how many packs are recorded for a repository.
func (c *Catalog) CountPackRecords(ctx context.Context, repoID string) (n int, err error) {
	err = c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pack_records WHERE repository_id = ?`, repoID).Scan(&n)
	return n, err
}
