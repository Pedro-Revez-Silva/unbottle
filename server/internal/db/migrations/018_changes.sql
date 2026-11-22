CREATE TABLE IF NOT EXISTS change_stores (
  repo_id    INTEGER PRIMARY KEY REFERENCES repos(id) ON DELETE CASCADE,
  path       TEXT NOT NULL UNIQUE,
  created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS changes (
  id            TEXT PRIMARY KEY,
  tenant_id     INTEGER NOT NULL REFERENCES tenants(id),
  repo_id       INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
  target        TEXT NOT NULL,
  owner_id      INTEGER NOT NULL,
  title         TEXT NOT NULL,
  description   TEXT NOT NULL DEFAULT '',
  state         TEXT NOT NULL DEFAULT 'open',
  base          TEXT NOT NULL,
  head          TEXT NOT NULL,
  saves         INTEGER NOT NULL DEFAULT 0,
  landing       TEXT NOT NULL DEFAULT '',
  landing_by    INTEGER NOT NULL DEFAULT 0,
  landed_commit TEXT NOT NULL DEFAULT '',
  created_at    TEXT NOT NULL,
  updated_at    TEXT NOT NULL,
  closed_at     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS changes_repo ON changes(repo_id, state, created_at);
CREATE INDEX IF NOT EXISTS changes_landing ON changes(landing) WHERE landing <> '';

CREATE TABLE IF NOT EXISTS change_paths (
  change_id TEXT NOT NULL REFERENCES changes(id) ON DELETE CASCADE,
  repo_id   INTEGER NOT NULL,
  target    TEXT NOT NULL,
  path      TEXT NOT NULL,
  PRIMARY KEY (change_id, path)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS change_paths_target ON change_paths(repo_id, target, path);

CREATE TABLE IF NOT EXISTS change_idempotency (
  repo_id      INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
  user_id      INTEGER NOT NULL,
  key          TEXT NOT NULL,
  request_hash TEXT NOT NULL,
  status       INTEGER NOT NULL,
  response     TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  PRIMARY KEY (repo_id, user_id, key)
);

CREATE TABLE IF NOT EXISTS change_refreshes (
  repo_id INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
  target  TEXT NOT NULL,
  PRIMARY KEY (repo_id, target)
) WITHOUT ROWID;
