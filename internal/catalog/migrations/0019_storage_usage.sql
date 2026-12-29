-- limits: JSON, see internal/costs. warned: the warnings already sent.
ALTER TABLE storage_accounts ADD COLUMN limits TEXT NOT NULL DEFAULT '{}';
ALTER TABLE storage_accounts ADD COLUMN warned TEXT NOT NULL DEFAULT '{}';

-- One reading of an account a day. total and used are what the storage server
-- or the disk said, 0 when it says nothing. ours is this app's repositories,
-- 0 when that was not known.
CREATE TABLE storage_usage (
  account_id TEXT NOT NULL REFERENCES storage_accounts(id) ON DELETE CASCADE,
  day        TEXT NOT NULL,   -- 2026-12-29, in the server's time zone
  at         TEXT NOT NULL,
  total      INTEGER NOT NULL DEFAULT 0,
  used       INTEGER NOT NULL DEFAULT 0,
  ours       INTEGER NOT NULL DEFAULT 0,
  note       TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (account_id, day)
) STRICT;
