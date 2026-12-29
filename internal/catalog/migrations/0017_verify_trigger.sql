-- Who started a verify: 'manual' or 'schedule'. attempt counts the tries of a
-- scheduled one that could not run. ended says why a verify stopped early:
-- 'cancelled', or 'unable' when the agent or the storage could not be reached.
ALTER TABLE verify_runs ADD COLUMN trigger TEXT NOT NULL DEFAULT 'manual';
ALTER TABLE verify_runs ADD COLUMN attempt INTEGER NOT NULL DEFAULT 0;
ALTER TABLE verify_runs ADD COLUMN ended TEXT NOT NULL DEFAULT '';
