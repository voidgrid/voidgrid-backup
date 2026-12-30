package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/voidgrid/voidgrid-backup/internal/costs"
	"github.com/voidgrid/voidgrid-backup/internal/tidy"
)

// StorageAccount is what a provider bills as one.
type StorageAccount struct {
	ID, Name     string
	Prices       costs.Prices
	Limits       costs.Limits
	Warned       costs.Warned
	CreatedAt    time.Time
	Repositories []string // their IDs
}

// SaveStorageAccount adds an account or replaces its name, prices and limits.
func (c *Catalog) SaveStorageAccount(ctx context.Context, a StorageAccount) error {
	b, err := json.Marshal(a.Prices)
	if err != nil {
		return err
	}
	l, err := json.Marshal(a.Limits)
	if err != nil {
		return err
	}
	_, err = c.db.ExecContext(ctx, `INSERT INTO storage_accounts (id, name, prices, limits, created_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET name = excluded.name, prices = excluded.prices, limits = excluded.limits`,
		a.ID, a.Name, string(b), string(l), formatTime(time.Now()))
	return err
}

// DeleteStorageAccount forgets an account. Its repositories stay, without one.
func (c *Catalog) DeleteStorageAccount(ctx context.Context, id string) error {
	_, err := c.db.ExecContext(ctx, `DELETE FROM storage_accounts WHERE id = ?`, id)
	return err
}

// SetRepositoryAccount puts a repository on an account, or on none with "".
func (c *Catalog) SetRepositoryAccount(ctx context.Context, repoID, accountID string) error {
	if accountID == "" {
		_, err := c.db.ExecContext(ctx, `DELETE FROM repository_accounts WHERE repository_id = ?`, repoID)
		return err
	}
	_, err := c.db.ExecContext(ctx, `INSERT INTO repository_accounts (repository_id, account_id) VALUES (?, ?)
		ON CONFLICT (repository_id) DO UPDATE SET account_id = excluded.account_id`, repoID, accountID)
	return err
}

// ListStorageAccounts returns every account by name.
func (c *Catalog) ListStorageAccounts(ctx context.Context) (out []StorageAccount, err error) {
	rows, err := c.db.QueryContext(ctx, `SELECT a.id, a.name, a.prices, a.limits, a.warned, a.created_at, r.repository_id FROM storage_accounts a
		LEFT JOIN repository_accounts r ON r.account_id = a.id ORDER BY a.name, a.id, r.repository_id`)
	if err != nil {
		return nil, err
	}
	defer tidy.CloseWarn("rows", rows)
	for rows.Next() {
		var a StorageAccount
		var prices, limits, warned, created string
		var repo sql.NullString
		if err := rows.Scan(&a.ID, &a.Name, &prices, &limits, &warned, &created, &repo); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].ID != a.ID {
			if err := json.Unmarshal([]byte(prices), &a.Prices); err != nil {
				return nil, fmt.Errorf("prices of %s: %w", a.Name, err)
			}
			if err := errors.Join(json.Unmarshal([]byte(limits), &a.Limits), json.Unmarshal([]byte(warned), &a.Warned)); err != nil {
				return nil, fmt.Errorf("limits of %s: %w", a.Name, err)
			}
			if a.CreatedAt, err = time.Parse(time.RFC3339Nano, created); err != nil {
				return nil, err
			}
			out = append(out, a)
		}
		if repo.Valid {
			out[len(out)-1].Repositories = append(out[len(out)-1].Repositories, repo.String)
		}
	}
	return out, rows.Err()
}

// StorageAccount returns one account, or ErrNotFound.
func (c *Catalog) StorageAccount(ctx context.Context, id string) (StorageAccount, error) {
	all, err := c.ListStorageAccounts(ctx)
	if err != nil {
		return StorageAccount{}, err
	}
	for _, a := range all {
		if a.ID == id {
			return a, nil
		}
	}
	return StorageAccount{}, ErrNotFound
}

// RepositoryAccount returns the account a repository is on, or ErrNotFound.
func (c *Catalog) RepositoryAccount(ctx context.Context, repoID string) (StorageAccount, error) {
	var id string
	err := c.db.QueryRowContext(ctx, `SELECT account_id FROM repository_accounts WHERE repository_id = ?`, repoID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return StorageAccount{}, ErrNotFound
	} else if err != nil {
		return StorageAccount{}, err
	}
	return c.StorageAccount(ctx, id)
}

// SaveTraffic records what source has counted for a repository in a month
// since its start epoch. Saving a count again changes nothing, and one of a
// repository that is gone is dropped.
func (c *Catalog) SaveTraffic(ctx context.Context, repoID, month, source, epoch string, u costs.Traffic) error {
	_, err := c.db.ExecContext(ctx, `INSERT INTO storage_traffic (repository_id, month, source, epoch, down, writes, reads, pack_down, pack_writes, pack_reads)
		SELECT id, ?, ?, ?, ?, ?, ?, ?, ?, ? FROM repositories WHERE id = ?
		ON CONFLICT (repository_id, month, source, epoch) DO UPDATE SET down = max(down, excluded.down),
			writes = max(writes, excluded.writes), reads = max(reads, excluded.reads), pack_down = max(pack_down, excluded.pack_down),
			pack_writes = max(pack_writes, excluded.pack_writes), pack_reads = max(pack_reads, excluded.pack_reads)`,
		month, source, epoch, u.Down, u.Writes, u.Reads, u.Packs.Down, u.Packs.Writes, u.Packs.Reads, repoID)
	return err
}

// Traffic is what was used of each repository in a month, by its ID.
func (c *Catalog) Traffic(ctx context.Context, month string) (map[string]costs.Traffic, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT repository_id, down, writes, reads, pack_down, pack_writes, pack_reads FROM storage_traffic WHERE month = ?`, month)
	if err != nil {
		return nil, err
	}
	defer tidy.CloseWarn("rows", rows)
	out := map[string]costs.Traffic{}
	for rows.Next() {
		var id string
		var u costs.Traffic
		if err := rows.Scan(&id, &u.Down, &u.Writes, &u.Reads, &u.Packs.Down, &u.Packs.Writes, &u.Packs.Reads); err != nil {
			return nil, err
		}
		out[id] = out[id].Add(u)
	}
	return out, rows.Err()
}

// SetWarned records what was warned about on an account.
func (c *Catalog) SetWarned(ctx context.Context, accountID string, w costs.Warned) error {
	b, err := json.Marshal(w)
	if err != nil {
		return err
	}
	_, err = c.db.ExecContext(ctx, `UPDATE storage_accounts SET warned = ? WHERE id = ?`, string(b), accountID)
	return err
}

// keepReadings is how many days of readings are kept.
const keepReadings = 400

// AddReading saves an account's reading of a day, replacing an earlier one,
// and drops those too old to keep.
func (c *Catalog) AddReading(ctx context.Context, accountID string, r costs.Reading) error {
	day := func(t time.Time) string { return t.Local().Format("2006-01-02") }
	if _, err := c.db.ExecContext(ctx, `INSERT INTO storage_usage (account_id, day, at, total, used, ours, note)
		SELECT id, ?, ?, ?, ?, ?, ? FROM storage_accounts WHERE id = ?
		ON CONFLICT (account_id, day) DO UPDATE SET at = excluded.at, total = excluded.total, used = excluded.used,
			ours = excluded.ours, note = excluded.note`,
		day(r.At), formatTime(r.At), r.Total, r.Used, r.Ours, r.Note, accountID); err != nil {
		return err
	}
	_, err := c.db.ExecContext(ctx, `DELETE FROM storage_usage WHERE account_id = ? AND day < ?`, accountID, day(r.At.AddDate(0, 0, -keepReadings)))
	return err
}

// ListReadings returns an account's last readings, oldest first.
func (c *Catalog) ListReadings(ctx context.Context, accountID string, days int) ([]costs.Reading, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT at, total, used, ours, note FROM (SELECT * FROM storage_usage
		WHERE account_id = ? ORDER BY day DESC LIMIT ?) ORDER BY day`, accountID, days)
	if err != nil {
		return nil, err
	}
	defer tidy.CloseWarn("rows", rows)
	var out []costs.Reading
	for rows.Next() {
		var r costs.Reading
		var at string
		if err := rows.Scan(&at, &r.Total, &r.Used, &r.Ours, &r.Note); err != nil {
			return nil, err
		}
		if r.At, err = time.Parse(time.RFC3339Nano, at); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
