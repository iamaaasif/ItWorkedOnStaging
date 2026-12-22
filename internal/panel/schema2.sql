-- A server's droplet, and when that was destroyed. Its apps can then be
-- restored from their backups onto another server.
ALTER TABLE servers ADD COLUMN droplet_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE servers ADD COLUMN destroyed_at INTEGER NOT NULL DEFAULT 0;

CREATE TABLE domains (
  id INTEGER PRIMARY KEY, host TEXT NOT NULL UNIQUE, server_id TEXT NOT NULL REFERENCES servers(id),
  kind TEXT NOT NULL, app_id INTEGER NOT NULL DEFAULT 0, port INTEGER NOT NULL DEFAULT 0,
  redirect TEXT NOT NULL DEFAULT '', keep_path INTEGER NOT NULL DEFAULT 0, proxied INTEGER NOT NULL DEFAULT 0,
  auth_user TEXT NOT NULL DEFAULT '', auth_hash TEXT NOT NULL DEFAULT '', no_index INTEGER NOT NULL DEFAULT 0,
  dns TEXT NOT NULL, -- auto: the panel looks after the record; manual: someone else does
  takeover INTEGER NOT NULL DEFAULT 0, -- replacing a record that was there before was confirmed
  record_id TEXT NOT NULL DEFAULT '', status TEXT NOT NULL DEFAULT 'pending', error TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL
) STRICT;

CREATE TABLE certs (
  host TEXT PRIMARY KEY, cert TEXT NOT NULL, key BLOB NOT NULL, issued_at INTEGER NOT NULL, until INTEGER NOT NULL,
  tries INTEGER NOT NULL DEFAULT 0, next_try INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT ''
) STRICT;

CREATE TABLE databases (
  id INTEGER PRIMARY KEY, app_id INTEGER NOT NULL REFERENCES apps(id) ON DELETE CASCADE,
  cluster TEXT NOT NULL DEFAULT '', cluster_name TEXT NOT NULL DEFAULT '', -- empty: MariaDB on the app's own server
  engine TEXT NOT NULL, host TEXT NOT NULL DEFAULT '', port INTEGER NOT NULL DEFAULT 0, name TEXT NOT NULL, user TEXT NOT NULL,
  password BLOB NOT NULL, ca TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL
) STRICT;

CREATE TABLE stores (
  id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE COLLATE NOCASE, kind TEXT NOT NULL, url TEXT NOT NULL, region TEXT NOT NULL DEFAULT '',
  key_id TEXT NOT NULL, secret BLOB NOT NULL, password BLOB NOT NULL, key_saved INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL
) STRICT;

-- kind says what is backed up: an app, a server's mail, or the panel itself.
CREATE TABLE plans (
  id INTEGER PRIMARY KEY, kind TEXT NOT NULL, app_id INTEGER NOT NULL DEFAULT 0, server_id TEXT NOT NULL DEFAULT '',
  store_id INTEGER NOT NULL REFERENCES stores(id), every TEXT NOT NULL, at_hour INTEGER NOT NULL, keep TEXT NOT NULL,
  paused INTEGER NOT NULL DEFAULT 0, next_at INTEGER NOT NULL, last_at INTEGER NOT NULL DEFAULT 0, last_ok INTEGER NOT NULL DEFAULT 0,
  last_error TEXT NOT NULL DEFAULT '', UNIQUE (kind, app_id, server_id, store_id)
) STRICT;

CREATE TABLE snapshots (
  id INTEGER PRIMARY KEY, store_id INTEGER NOT NULL REFERENCES stores(id), snapshot TEXT NOT NULL, kind TEXT NOT NULL,
  app_id INTEGER NOT NULL, server_id TEXT NOT NULL, folder TEXT NOT NULL, name TEXT NOT NULL, detail TEXT NOT NULL,
  why TEXT NOT NULL, at INTEGER NOT NULL, bytes INTEGER NOT NULL, added INTEGER NOT NULL
) STRICT;
CREATE INDEX snapshots_app ON snapshots(kind, app_id, at);

CREATE TABLE mail_servers (
  server_id TEXT PRIMARY KEY REFERENCES servers(id), host TEXT NOT NULL DEFAULT '', relay BLOB,
  status TEXT NOT NULL DEFAULT 'pending', error TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE TABLE mail_domains (
  domain TEXT PRIMARY KEY, server_id TEXT NOT NULL REFERENCES servers(id), dkim TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL
) STRICT;
CREATE TABLE mailboxes (
  address TEXT PRIMARY KEY, server_id TEXT NOT NULL, hash TEXT NOT NULL, quota_mb INTEGER NOT NULL, created_at INTEGER NOT NULL
) STRICT;
CREATE TABLE mail_aliases (
  source TEXT PRIMARY KEY, server_id TEXT NOT NULL, targets TEXT NOT NULL
) STRICT;

CREATE TABLE alerts (key TEXT PRIMARY KEY, title TEXT NOT NULL, text TEXT NOT NULL, since INTEGER NOT NULL, seen INTEGER NOT NULL, told INTEGER NOT NULL DEFAULT 0) STRICT;
