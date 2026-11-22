CREATE TABLE IF NOT EXISTS secret_files (
  repo_id     INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
  tenant_id   INTEGER NOT NULL REFERENCES tenants(id),
  path        TEXT NOT NULL,
  version     INTEGER NOT NULL,
  size        INTEGER NOT NULL,
  deleted     INTEGER NOT NULL DEFAULT 0,
  sealed      BLOB,
  created_by  INTEGER NOT NULL,
  token_id    INTEGER NOT NULL DEFAULT 0,
  created_at  INTEGER NOT NULL,
  PRIMARY KEY (repo_id, path, version),
  CHECK ((deleted = 1 AND sealed IS NULL AND size = 0) OR (deleted = 0 AND sealed IS NOT NULL))
);
