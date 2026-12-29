-- One row per finished verify of a repository.
CREATE TABLE verify_runs (
  id            INTEGER PRIMARY KEY AUTOINCREMENT,
  repository_id TEXT NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
  agent_id      TEXT NOT NULL,               -- the agent that ran it, or 'server'
  kind          TEXT NOT NULL,               -- 'verify' | 'read' (all data)
  status        TEXT NOT NULL,               -- 'ok' | 'failed'
  started_at    TEXT NOT NULL,
  finished_at   TEXT NOT NULL,
  packs         INTEGER NOT NULL DEFAULT 0,  -- that the repository needs
  bytes         INTEGER NOT NULL DEFAULT 0,  -- their size
  bad           INTEGER NOT NULL DEFAULT 0,
  unconfirmed   INTEGER NOT NULL DEFAULT 0,  -- never read in full, nor recorded at upload
  bytes_read    INTEGER NOT NULL DEFAULT 0,  -- downloaded
  sampled       INTEGER NOT NULL DEFAULT 0,  -- 1: the storage could not compute checksums
  method        TEXT NOT NULL DEFAULT '',
  error         TEXT NOT NULL DEFAULT '',
  acked_at      TEXT NOT NULL DEFAULT ''
) STRICT;

CREATE INDEX verify_runs_repo_started ON verify_runs (repository_id, started_at DESC);

-- etag is what an S3 provider reported for the pack. problem is what the last
-- verify found wrong with its contents, '' when nothing.
-- origin gets two more values: 'provider' (the storage's word, not yet
-- confirmed) and 'read' (the pack was downloaded and all in it decrypted).
ALTER TABLE pack_records ADD COLUMN etag TEXT NOT NULL DEFAULT '';
ALTER TABLE pack_records ADD COLUMN problem TEXT NOT NULL DEFAULT '';
