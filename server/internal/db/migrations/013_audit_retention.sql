-- Audit export and retention (see docs/audit-operations.md).
--
-- audit_database names this database in audit archives, so an archive can't be used to
-- prune a different database (a restored backup keeps the same identity: it holds the same
-- rows). audit_prunes records every prune: which archive (by SHA-256), which scope, which
-- rows were removed and the cutoff. Both are append-only for the application, like
-- audit_log; neither is ever pruned.
--
-- audit_log's own append-only triggers are unchanged. The offline prune command lifts the
-- DELETE trigger only inside its own write transaction, removes exactly the rows it has
-- verified against an archive, and re-creates the identical trigger before committing.
CREATE TABLE audit_database (
  id          INTEGER PRIMARY KEY CHECK (id = 1),
  database_id TEXT NOT NULL,
  created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
);
INSERT INTO audit_database(id, database_id) VALUES (1, lower(hex(randomblob(16))));
CREATE TRIGGER audit_database_no_update BEFORE UPDATE ON audit_database BEGIN SELECT RAISE(ABORT, 'audit database identity is immutable'); END;
CREATE TRIGGER audit_database_no_delete BEFORE DELETE ON audit_database BEGIN SELECT RAISE(ABORT, 'audit database identity is immutable'); END;

CREATE TABLE audit_prunes (
  id             INTEGER PRIMARY KEY,
  at             TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  archive_id     TEXT NOT NULL,
  archive_sha256 TEXT NOT NULL,
  all_tenants    INTEGER NOT NULL DEFAULT 0, -- 1: the archive covered every tenant
  tenant_id      INTEGER NOT NULL DEFAULT 0, -- otherwise, the one tenant it covered
  cutoff         TEXT NOT NULL,              -- rows strictly older than this were eligible
  first_id       INTEGER NOT NULL,           -- lowest and highest audit_log ID removed
  last_id        INTEGER NOT NULL,
  rows           INTEGER NOT NULL,
  audit_id       INTEGER NOT NULL DEFAULT 0  -- the audit_log entry describing this prune
);
CREATE INDEX audit_prunes_range ON audit_prunes(first_id, last_id);
CREATE TRIGGER audit_prunes_no_update BEFORE UPDATE ON audit_prunes BEGIN SELECT RAISE(ABORT, 'audit prune ledger is append-only'); END;
CREATE TRIGGER audit_prunes_no_delete BEFORE DELETE ON audit_prunes BEGIN SELECT RAISE(ABORT, 'audit prune ledger is append-only'); END;
