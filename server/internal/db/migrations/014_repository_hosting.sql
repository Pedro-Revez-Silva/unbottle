-- Repository hosting (phase 2): repository description, branch protection for repositories
-- hosted by Unbottle, and native merge intents.
--
-- branch_protections apply to every write path of a native repository (Git push, bundle
-- import, branch API, native merge). native_merges records a merge before its ref update,
-- so a crash between moving the base branch and marking the PR merged is completed (or
-- abandoned) on the next start instead of leaving the PR open on landed code.
ALTER TABLE repos ADD COLUMN description TEXT NOT NULL DEFAULT '';

CREATE TABLE branch_protections (
  id                          INTEGER PRIMARY KEY,
  tenant_id                   INTEGER NOT NULL REFERENCES tenants(id),
  repo_id                     INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
  pattern                     TEXT NOT NULL,
  require_pull_request        INTEGER NOT NULL DEFAULT 1,
  required_approvals          INTEGER NOT NULL DEFAULT 0,
  block_on_changes_requested  INTEGER NOT NULL DEFAULT 1,
  require_resolved_threads    INTEGER NOT NULL DEFAULT 0,
  allow_force_push            INTEGER NOT NULL DEFAULT 0,
  allow_deletion              INTEGER NOT NULL DEFAULT 0,
  created_by                  INTEGER NOT NULL DEFAULT 0,
  updated_by                  INTEGER NOT NULL DEFAULT 0,
  created_at                  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
  updated_at                  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
  UNIQUE (repo_id, pattern)
);

CREATE TABLE native_merges (
  id          INTEGER PRIMARY KEY,
  tenant_id   INTEGER NOT NULL REFERENCES tenants(id),
  repo_id     INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
  pr_id       INTEGER NOT NULL REFERENCES prs(id) ON DELETE CASCADE,
  actor_id    INTEGER NOT NULL DEFAULT 0,
  method      TEXT NOT NULL,
  base_ref    TEXT NOT NULL,           -- refs/heads/<base>
  old_base    TEXT NOT NULL,           -- base tip the merge was computed on
  head_sha    TEXT NOT NULL,           -- PR head that was merged
  new_sha     TEXT NOT NULL,           -- base tip after the merge
  state       TEXT NOT NULL DEFAULT 'pending', -- pending | done | abandoned
  created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
  finished_at TEXT NOT NULL DEFAULT ''
);
CREATE INDEX native_merges_pending ON native_merges(state) WHERE state = 'pending';
