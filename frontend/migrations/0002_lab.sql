-- Full-stack lab schema (/app/*): exercises D1 from server actions, route
-- handlers, the queue consumer and the cron trigger.

CREATE TABLE IF NOT EXISTS lab_users (
  id            TEXT PRIMARY KEY,
  email         TEXT NOT NULL UNIQUE,
  password_hash TEXT NOT NULL,
  created_at    INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS lab_notes (
  id         TEXT PRIMARY KEY,
  user_id    TEXT NOT NULL REFERENCES lab_users(id) ON DELETE CASCADE,
  body       TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS lab_notes_user ON lab_notes(user_id, created_at DESC);

CREATE TABLE IF NOT EXISTS lab_files (
  id           TEXT PRIMARY KEY,
  user_id      TEXT NOT NULL REFERENCES lab_users(id) ON DELETE CASCADE,
  r2_key       TEXT NOT NULL UNIQUE,
  name         TEXT NOT NULL,
  size         INTEGER NOT NULL,
  content_type TEXT NOT NULL,
  created_at   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS lab_files_user ON lab_files(user_id, created_at DESC);

CREATE TABLE IF NOT EXISTS lab_jobs (
  id           TEXT PRIMARY KEY,
  user_id      TEXT NOT NULL REFERENCES lab_users(id) ON DELETE CASCADE,
  kind         TEXT NOT NULL,
  input        TEXT,
  status       TEXT NOT NULL,            -- queued | done | failed
  result       TEXT,
  attempts     INTEGER NOT NULL DEFAULT 0,
  created_at   INTEGER NOT NULL,
  completed_at INTEGER
);
CREATE INDEX IF NOT EXISTS lab_jobs_user ON lab_jobs(user_id, created_at DESC);

CREATE TABLE IF NOT EXISTS lab_cron_runs (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  cron        TEXT,
  ran_at      INTEGER NOT NULL,
  jobs_pruned INTEGER NOT NULL DEFAULT 0
);
