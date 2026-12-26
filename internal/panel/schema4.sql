-- How a Docker app on a server is deployed. The app itself, its .env and its
-- versions stay on the server.
CREATE TABLE docker_apps (
  id INTEGER PRIMARY KEY, server_id TEXT NOT NULL REFERENCES servers(id), project TEXT NOT NULL,
  product_id INTEGER NOT NULL DEFAULT 0, environment TEXT NOT NULL, spec TEXT NOT NULL, created_at INTEGER NOT NULL,
  UNIQUE (server_id, project)
) STRICT;
