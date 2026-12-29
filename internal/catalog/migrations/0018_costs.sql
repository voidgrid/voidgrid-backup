-- What a storage provider bills as one: a Storage Box, an S3 account, a disk.
CREATE TABLE storage_accounts (
  id         TEXT PRIMARY KEY,
  name       TEXT NOT NULL UNIQUE,
  prices     TEXT NOT NULL,   -- JSON, see internal/costs
  created_at TEXT NOT NULL
) STRICT;

CREATE TABLE repository_accounts (
  repository_id TEXT PRIMARY KEY REFERENCES repositories(id) ON DELETE CASCADE,
  account_id    TEXT NOT NULL REFERENCES storage_accounts(id) ON DELETE CASCADE
) STRICT;

CREATE INDEX repository_accounts_account ON repository_accounts (account_id);

-- What was downloaded, per calendar month (UTC). An agent counts from its
-- start, so epoch names one start of it, and its latest counts replace the
-- earlier ones of the same start.
CREATE TABLE storage_traffic (
  repository_id TEXT NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
  month         TEXT NOT NULL,   -- 2026-12
  source        TEXT NOT NULL,   -- the agent, or 'server'
  epoch         TEXT NOT NULL,
  down          INTEGER NOT NULL DEFAULT 0,
  writes        INTEGER NOT NULL DEFAULT 0,   -- uploads and listings, S3 only
  reads         INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (repository_id, month, source, epoch)
) STRICT;
