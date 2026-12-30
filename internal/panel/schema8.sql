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

-- How busy each server was. step is how many seconds a row stands for. The
-- sums are divided by n when they are read.
CREATE TABLE usage (
  server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE, step INTEGER NOT NULL, at INTEGER NOT NULL, n INTEGER NOT NULL,
  cpu REAL NOT NULL, cpu_max REAL NOT NULL, mem REAL NOT NULL, mem_total REAL NOT NULL, disk REAL NOT NULL, disk_total REAL NOT NULL,
  net_in REAL NOT NULL, net_out REAL NOT NULL, PRIMARY KEY (server_id, step, at)
) STRICT, WITHOUT ROWID;

-- Sites that the panel asks for now and then.
CREATE TABLE checks (
  id INTEGER PRIMARY KEY, url TEXT NOT NULL UNIQUE, host TEXT NOT NULL, every INTEGER NOT NULL, want TEXT NOT NULL DEFAULT '', paused INTEGER NOT NULL DEFAULT 0,
  created_at INTEGER NOT NULL, next_at INTEGER NOT NULL DEFAULT 0, last_at INTEGER NOT NULL DEFAULT 0, ms INTEGER NOT NULL DEFAULT 0,
  fails INTEGER NOT NULL DEFAULT 0, down_since INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '', cert_until INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE TABLE check_hours (
  check_id INTEGER NOT NULL REFERENCES checks(id) ON DELETE CASCADE, at INTEGER NOT NULL,
  n INTEGER NOT NULL, bad INTEGER NOT NULL, ms INTEGER NOT NULL, ms_max INTEGER NOT NULL, PRIMARY KEY (check_id, at)
) STRICT, WITHOUT ROWID;
CREATE TABLE outages (
  id INTEGER PRIMARY KEY, check_id INTEGER NOT NULL REFERENCES checks(id) ON DELETE CASCADE, since INTEGER NOT NULL, until INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL
) STRICT;
CREATE INDEX outages_check ON outages(check_id, id);
