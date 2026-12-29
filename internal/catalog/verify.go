package catalog

import (
	"context"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/tidy"
)

// Kinds of verify.
const (
	VerifyChecksums = "verify"
	VerifyReadAll   = "read"
)

// Why a verify stopped early.
const (
	VerifyCancelled = "cancelled"
	VerifyUnable    = "unable" // the agent or the storage could not be reached
)

// VerifyRun is one finished verify of a repository.
type VerifyRun struct {
	ID           int64
	RepositoryID string
	AgentID      string // the agent that ran it, or "server"
	Kind         string
	Status       string // "ok" or "failed"
	StartedAt    time.Time
	FinishedAt   time.Time
	Packs        int   // packs the repository needs
	Bytes        int64 // and their size
	Bad          int
	Unconfirmed  int
	BytesRead    int64
	Sampled      bool // the storage could not compute checksums
	Method       string
	Error        string
	AckedAt      time.Time
	Trigger      string // "manual" or "schedule"
	Attempt      int    // which try of a scheduled verify, from 1
	Ended        string // VerifyCancelled, VerifyUnable or ""
}

// Good is how many of the packs nothing was found wrong with.
func (v VerifyRun) Good() int { return v.Packs - v.Bad }

func (v VerifyRun) Took() time.Duration { return v.FinishedAt.Sub(v.StartedAt) }

func (c *Catalog) AddVerifyRun(ctx context.Context, v VerifyRun) error {
	_, err := c.db.ExecContext(ctx, `INSERT INTO verify_runs (repository_id, agent_id, kind, status, started_at, finished_at,
		packs, bytes, bad, unconfirmed, bytes_read, sampled, method, error, trigger, attempt, ended)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		v.RepositoryID, v.AgentID, v.Kind, v.Status, formatTime(v.StartedAt), formatTime(v.FinishedAt),
		v.Packs, v.Bytes, v.Bad, v.Unconfirmed, v.BytesRead, boolInt(v.Sampled), v.Method, v.Error, v.Trigger, v.Attempt, v.Ended)
	return err
}

// ListVerifyRuns returns the repository's last verifies, newest first.
func (c *Catalog) ListVerifyRuns(ctx context.Context, repoID string, limit int) ([]VerifyRun, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT id, repository_id, agent_id, kind, status, started_at, finished_at,
		packs, bytes, bad, unconfirmed, bytes_read, sampled, method, error, acked_at, trigger, attempt, ended
		FROM verify_runs WHERE repository_id = ? ORDER BY started_at DESC, id DESC LIMIT ?`, repoID, limit)
	if err != nil {
		return nil, err
	}
	defer tidy.CloseWarn("rows", rows)
	var out []VerifyRun
	for rows.Next() {
		var v VerifyRun
		var started, finished, acked string
		if err := rows.Scan(&v.ID, &v.RepositoryID, &v.AgentID, &v.Kind, &v.Status, &started, &finished,
			&v.Packs, &v.Bytes, &v.Bad, &v.Unconfirmed, &v.BytesRead, &v.Sampled, &v.Method, &v.Error, &acked, &v.Trigger, &v.Attempt, &v.Ended); err != nil {
			return nil, err
		}
		if v.StartedAt, err = time.Parse(time.RFC3339Nano, started); err != nil {
			return nil, err
		}
		if v.FinishedAt, err = time.Parse(time.RFC3339Nano, finished); err != nil {
			return nil, err
		}
		if v.AckedAt, err = parseMaybe(acked); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// AckVerifyRun notes that someone has seen a failed verify.
func (c *Catalog) AckVerifyRun(ctx context.Context, repoID string, id int64, at time.Time) error {
	return c.update(ctx, `UPDATE verify_runs SET acked_at = ? WHERE id = ? AND repository_id = ? AND status = 'failed' AND acked_at = ''`,
		formatTime(at), id, repoID)
}

// parseMaybe is the zero time for "".
func parseMaybe(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	return time.Parse(time.RFC3339Nano, s)
}
