-- How an app under PM2 or systemd that the panel didn't set up is updated.
CREATE TABLE run_apps (
  server_id TEXT NOT NULL REFERENCES servers(id) ON DELETE CASCADE, runner TEXT NOT NULL, home TEXT NOT NULL, name TEXT NOT NULL,
  spec TEXT NOT NULL, PRIMARY KEY (server_id, runner, home, name)
) STRICT;
