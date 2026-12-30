-- The part of what was downloaded and requested that was data packs, which can
-- be in a storage class with its own prices. 0 for what was counted before.
ALTER TABLE storage_traffic ADD COLUMN pack_down   INTEGER NOT NULL DEFAULT 0;
ALTER TABLE storage_traffic ADD COLUMN pack_writes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE storage_traffic ADD COLUMN pack_reads  INTEGER NOT NULL DEFAULT 0;
