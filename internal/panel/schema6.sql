CREATE TABLE invites (
  id INTEGER PRIMARY KEY, hash BLOB NOT NULL UNIQUE, email TEXT NOT NULL UNIQUE, role TEXT NOT NULL,
  totp BLOB NOT NULL, by TEXT NOT NULL, created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL
) STRICT;

-- Who may open the panel, besides IWOS_ALLOW. An address goes away with the
-- person or the invitation that it was added for.
CREATE TABLE allowed (
  prefix TEXT PRIMARY KEY, note TEXT NOT NULL, by TEXT NOT NULL, created_at INTEGER NOT NULL,
  user_id INTEGER REFERENCES users(id) ON DELETE CASCADE, invite_id INTEGER REFERENCES invites(id) ON DELETE CASCADE
) STRICT;
