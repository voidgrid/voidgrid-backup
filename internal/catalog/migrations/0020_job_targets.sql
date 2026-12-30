-- A job can back up to several repositories. Each further one is a job row of
-- its own, with its own schedule, retention, runs and snapshots; copy_of is the
-- job whose source it backs up. '' is a job as before.
ALTER TABLE jobs ADD COLUMN copy_of TEXT NOT NULL DEFAULT '';

CREATE UNIQUE INDEX jobs_copy_repository ON jobs (copy_of, repository_id) WHERE copy_of != '';
