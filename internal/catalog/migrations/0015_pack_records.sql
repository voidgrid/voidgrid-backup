-- What each pack (a data file) in a repository's storage should be. origin says
-- where the checksums came from: 'upload' is from the bytes before they were
-- sent. checked_at and read_at are '' until a verify sets them.
CREATE TABLE pack_records (
  repository_id TEXT NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
  pack_id       TEXT NOT NULL,
  size          INTEGER NOT NULL,
  sha256        BLOB NOT NULL,
  md5           BLOB NOT NULL,
  origin        TEXT NOT NULL,
  recorded_at   TEXT NOT NULL,
  checked_at    TEXT NOT NULL DEFAULT '',
  read_at       TEXT NOT NULL DEFAULT '',
  PRIMARY KEY (repository_id, pack_id)
) STRICT, WITHOUT ROWID;
