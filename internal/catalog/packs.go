package catalog

import (
	"context"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/tidy"
)

// PackUploaded is the origin of checksums taken from the bytes sent.
const PackUploaded = "upload"

// PackRecord is what one pack in a repository's storage should be.
type PackRecord struct {
	ID          string
	Size        int64
	SHA256, MD5 []byte
	Origin      string
	RecordedAt  time.Time
}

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
	rows, err := c.db.QueryContext(ctx, `SELECT pack_id, size, sha256, md5, origin, recorded_at
		FROM pack_records WHERE repository_id = ?`, repoID)
	if err != nil {
		return nil, err
	}
	defer tidy.CloseWarn("rows", rows)
	out := map[string]PackRecord{}
	for rows.Next() {
		var p PackRecord
		var at string
		if err := rows.Scan(&p.ID, &p.Size, &p.SHA256, &p.MD5, &p.Origin, &at); err != nil {
			return nil, err
		}
		if p.RecordedAt, err = time.Parse(time.RFC3339Nano, at); err != nil {
			return nil, err
		}
		out[p.ID] = p
	}
	return out, rows.Err()
}

// CountPackRecords is how many packs are recorded for a repository.
func (c *Catalog) CountPackRecords(ctx context.Context, repoID string) (n int, err error) {
	err = c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pack_records WHERE repository_id = ?`, repoID).Scan(&n)
	return n, err
}
