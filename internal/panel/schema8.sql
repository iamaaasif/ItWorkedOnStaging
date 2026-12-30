-- How an app under PM2 or systemd that the panel didn't set up is updated.
CREATE TABLE run_apps (
  server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE, runner TEXT NOT NULL, home TEXT NOT NULL, name TEXT NOT NULL,
  spec TEXT NOT NULL, PRIMARY KEY (server_id, runner, home, name)
) STRICT;

-- Databases that the panel didn't make but backs up. A place is a container,
-- or a database server that runs without Docker, as in db_logins.
CREATE TABLE own_dbs (
  id INTEGER PRIMARY KEY, server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE, place TEXT NOT NULL, name TEXT NOT NULL,
  engine TEXT NOT NULL, created_at INTEGER NOT NULL, UNIQUE (server_id, place, name)
) STRICT;

-- People and invitations that only reach some servers and products.
ALTER TABLE users ADD COLUMN limited INTEGER NOT NULL DEFAULT 0;
ALTER TABLE invites ADD COLUMN limited INTEGER NOT NULL DEFAULT 0;
CREATE TABLE limits (
  id INTEGER PRIMARY KEY,
  user_id INTEGER REFERENCES users(id) ON DELETE CASCADE, invite_id INTEGER REFERENCES invites(id) ON DELETE CASCADE,
  server_id TEXT REFERENCES servers(id) ON DELETE CASCADE, product_id INTEGER REFERENCES products(id) ON DELETE CASCADE,
  CHECK ((user_id IS NULL) <> (invite_id IS NULL)), CHECK ((server_id IS NULL) <> (product_id IS NULL))
) STRICT;
CREATE INDEX limits_user ON limits(user_id);
CREATE INDEX limits_invite ON limits(invite_id);
