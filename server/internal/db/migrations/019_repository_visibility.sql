ALTER TABLE repos ADD COLUMN visibility TEXT NOT NULL DEFAULT 'private';
ALTER TABLE repos ADD COLUMN published_store TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX repos_published_store ON repos(published_store) WHERE published_store <> '';

CREATE TABLE published_branches (
  repo_id      INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
  name         TEXT NOT NULL,
  tip          TEXT NOT NULL,
  published_by INTEGER NOT NULL DEFAULT 0,
  published_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
  PRIMARY KEY (repo_id, name)
);
