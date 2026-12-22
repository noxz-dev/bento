-- When a row was written, so that old ones can be pruned. Existing rows count as new.
ALTER TABLE images ADD COLUMN saved_at INTEGER NOT NULL DEFAULT 0;
UPDATE images SET saved_at = unixepoch() * 1000000;
ALTER TABLE builds ADD COLUMN saved_at INTEGER NOT NULL DEFAULT 0;
UPDATE builds SET saved_at = unixepoch() * 1000000;

-- Intake keeps open commands with the comments it has read.
DROP TABLE claimed_commands;
