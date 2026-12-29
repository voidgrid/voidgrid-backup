-- An archived stack job: its schedule is off and its snapshot is pinned.
-- archived_at is '' for a job that is not archived.
ALTER TABLE jobs ADD COLUMN archived_at TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN archive_snapshot TEXT NOT NULL DEFAULT '';
