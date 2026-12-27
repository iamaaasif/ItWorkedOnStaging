-- The env vars of an app as they were when a backup was made, encrypted.
ALTER TABLE snapshots ADD COLUMN env BLOB;
