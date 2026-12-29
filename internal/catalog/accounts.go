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
	Repositories []string // their IDs
}

// SaveStorageAccount adds an account or replaces its name and prices.
func (c *Catalog) SaveStorageAccount(ctx context.Context, a StorageAccount) error {
	b, err := json.Marshal(a.Prices)
	if err != nil {
		return err
	}
	_, err = c.db.ExecContext(ctx, `INSERT INTO storage_accounts (id, name, prices, created_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET name = excluded.name, prices = excluded.prices`, a.ID, a.Name, string(b), formatTime(time.Now()))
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
	rows, err := c.db.QueryContext(ctx, `SELECT a.id, a.name, a.prices, r.repository_id FROM storage_accounts a
		LEFT JOIN repository_accounts r ON r.account_id = a.id ORDER BY a.name, a.id, r.repository_id`)
	if err != nil {
		return nil, err
	}
	defer tidy.CloseWarn("rows", rows)
	for rows.Next() {
		var a StorageAccount
		var prices string
		var repo sql.NullString
		if err := rows.Scan(&a.ID, &a.Name, &prices, &repo); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].ID != a.ID {
			if err := json.Unmarshal([]byte(prices), &a.Prices); err != nil {
				return nil, fmt.Errorf("prices of %s: %w", a.Name, err)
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
func (c *Catalog) SaveTraffic(ctx context.Context, repoID, month, source, epoch string, u costs.Usage) error {
	_, err := c.db.ExecContext(ctx, `INSERT INTO storage_traffic (repository_id, month, source, epoch, down, writes, reads)
		SELECT id, ?, ?, ?, ?, ?, ? FROM repositories WHERE id = ?
		ON CONFLICT (repository_id, month, source, epoch) DO UPDATE SET down = max(down, excluded.down),
			writes = max(writes, excluded.writes), reads = max(reads, excluded.reads)`,
		month, source, epoch, u.Down, u.Writes, u.Reads, repoID)
	return err
}

// Traffic is what was used of each repository in a month, by its ID.
func (c *Catalog) Traffic(ctx context.Context, month string) (map[string]costs.Usage, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT repository_id, down, writes, reads FROM storage_traffic WHERE month = ?`, month)
	if err != nil {
		return nil, err
	}
	defer tidy.CloseWarn("rows", rows)
	out := map[string]costs.Usage{}
	for rows.Next() {
		var id string
		var u costs.Usage
		if err := rows.Scan(&id, &u.Down, &u.Writes, &u.Reads); err != nil {
			return nil, err
		}
		out[id] = out[id].Add(u)
	}
	return out, rows.Err()
}
