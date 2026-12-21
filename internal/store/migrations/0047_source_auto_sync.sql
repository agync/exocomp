-- Per-source pre-run auto-sync posture for git sources. Defaults on (1) for
-- git sources and off (0) for path sources; existing git rows inherit on and
-- existing path rows are normalized to 0.
ALTER TABLE source ADD COLUMN auto_sync INTEGER NOT NULL DEFAULT 1;
UPDATE source SET auto_sync = 0 WHERE kind != 'git';
