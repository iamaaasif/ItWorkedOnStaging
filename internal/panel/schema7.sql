-- Logins of databases that the panel only looks into. A place is a container,
-- or a database server that runs without Docker.
CREATE TABLE db_logins (
  server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE, place TEXT NOT NULL,
  user TEXT NOT NULL, login BLOB NOT NULL, PRIMARY KEY (server_id, place)
) STRICT;
