-- Messages about updated apps. They are sent once and kept for a while, as the
-- overview shows the ones that went wrong.
CREATE TABLE news (
  id INTEGER PRIMARY KEY, at INTEGER NOT NULL, about TEXT NOT NULL, bad INTEGER NOT NULL,
  title TEXT NOT NULL, text TEXT NOT NULL, link TEXT NOT NULL, told INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX news_about ON news(about, id);
-- App Platform deploys that are over and were looked at. An app without any
-- has one row with an empty deployment.
CREATE TABLE do_deploys (
  app_id TEXT NOT NULL, deployment TEXT NOT NULL, PRIMARY KEY (app_id, deployment)
) STRICT, WITHOUT ROWID;
