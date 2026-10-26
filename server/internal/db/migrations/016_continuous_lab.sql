-- Experimental Continuous Lab (proof of concept). One lab per Unbottle-hosted repository
-- with local authority; it reuses the repository's tenant, membership and local grants and
-- never touches the repository's Git refs. File content lives in the lab object store
-- (UNBOTTLE_CONTINUOUS_DIR, content-addressed per tenant and repository); these tables hold
-- the metadata. Revisions, candidates, validations and releases are immutable once
-- written; only a lab's channel pointer, a change's workspace head and a candidate's
-- release link move, each under an expected-version check.
--
-- These tables are created even while UNBOTTLE_CONTINUOUS_POC is off; they stay empty.

CREATE TABLE IF NOT EXISTS lab_labs (
  id                 INTEGER PRIMARY KEY,
  tenant_id          INTEGER NOT NULL REFERENCES tenants(id),
  repo_id            INTEGER NOT NULL UNIQUE REFERENCES repos(id) ON DELETE CASCADE,
  created_by         INTEGER NOT NULL,
  created_at         TEXT NOT NULL,
  channel_version    INTEGER NOT NULL,
  channel_revision   TEXT NOT NULL,
  channel_updated_at TEXT NOT NULL,
  policy_version     INTEGER NOT NULL DEFAULT 0
);

-- kind: channel (a channel state: the initial empty one), workspace (a change's initial
-- private head), save, adopt, candidate. change_id is '' for channel and candidate
-- revisions. parents and deps are JSON; manifest is the JSON entry list (bounded).
CREATE TABLE IF NOT EXISTS lab_revisions (
  id            TEXT PRIMARY KEY,
  lab_id        INTEGER NOT NULL REFERENCES lab_labs(id) ON DELETE CASCADE,
  kind          TEXT NOT NULL,
  change_id     TEXT NOT NULL DEFAULT '',
  parents       TEXT NOT NULL DEFAULT '[]',
  base_version  INTEGER NOT NULL DEFAULT 0,
  base_revision TEXT NOT NULL DEFAULT '',
  deps          TEXT NOT NULL DEFAULT '[]',
  manifest      TEXT NOT NULL,
  manifest_hash TEXT NOT NULL,
  file_count    INTEGER NOT NULL,
  total_bytes   INTEGER NOT NULL,
  message       TEXT NOT NULL DEFAULT '',
  created_by    INTEGER NOT NULL,
  created_at    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS lab_revisions_change ON lab_revisions(change_id, created_at) WHERE change_id <> '';

CREATE TABLE IF NOT EXISTS lab_changes (
  id            TEXT PRIMARY KEY,
  lab_id        INTEGER NOT NULL REFERENCES lab_labs(id) ON DELETE CASCADE,
  owner_id      INTEGER NOT NULL,
  title         TEXT NOT NULL,
  description   TEXT NOT NULL DEFAULT '',
  base_version  INTEGER NOT NULL,
  base_revision TEXT NOT NULL,
  head          TEXT NOT NULL,
  head_saved_at TEXT NOT NULL,
  created_at    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS lab_changes_lab ON lab_changes(lab_id, created_at);

-- An explicit share of one exact revision, with the change's title and description as they
-- were when shared.
CREATE TABLE IF NOT EXISTS lab_shares (
  revision_id TEXT PRIMARY KEY REFERENCES lab_revisions(id),
  lab_id      INTEGER NOT NULL REFERENCES lab_labs(id) ON DELETE CASCADE,
  change_id   TEXT NOT NULL REFERENCES lab_changes(id),
  title       TEXT NOT NULL,
  description TEXT NOT NULL DEFAULT '',
  shared_by   INTEGER NOT NULL,
  shared_at   TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS lab_shares_change ON lab_shares(change_id, shared_at);

-- Saved responses of idempotent writes, per lab, caller and client key.
CREATE TABLE IF NOT EXISTS lab_idempotency (
  lab_id       INTEGER NOT NULL REFERENCES lab_labs(id) ON DELETE CASCADE,
  user_id      INTEGER NOT NULL,
  key          TEXT NOT NULL,
  request_hash TEXT NOT NULL,
  status       INTEGER NOT NULL,
  response     TEXT NOT NULL,
  created_at   TEXT NOT NULL,
  PRIMARY KEY (lab_id, user_id, key)
);

CREATE TABLE IF NOT EXISTS lab_policies (
  lab_id     INTEGER NOT NULL REFERENCES lab_labs(id) ON DELETE CASCADE,
  version    INTEGER NOT NULL,
  rules      TEXT NOT NULL,
  hash       TEXT NOT NULL,
  created_by INTEGER NOT NULL,
  created_at TEXT NOT NULL,
  PRIMARY KEY (lab_id, version)
);

CREATE TABLE IF NOT EXISTS lab_candidates (
  id             TEXT PRIMARY KEY,
  lab_id         INTEGER NOT NULL REFERENCES lab_labs(id) ON DELETE CASCADE,
  revision_id    TEXT NOT NULL REFERENCES lab_revisions(id),
  base_version   INTEGER NOT NULL,
  base_revision  TEXT NOT NULL,
  manifest_hash  TEXT NOT NULL,
  policy_version INTEGER NOT NULL,
  policy_hash    TEXT NOT NULL,
  created_by     INTEGER NOT NULL,
  created_at     TEXT NOT NULL,
  release_id     TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS lab_candidates_lab ON lab_candidates(lab_id, created_at);

CREATE TABLE IF NOT EXISTS lab_candidate_inputs (
  candidate_id TEXT NOT NULL REFERENCES lab_candidates(id),
  position     INTEGER NOT NULL,
  change_id    TEXT NOT NULL,
  revision_id  TEXT NOT NULL REFERENCES lab_revisions(id),
  title        TEXT NOT NULL,
  PRIMARY KEY (candidate_id, position)
);
CREATE INDEX IF NOT EXISTS lab_candidate_inputs_revision ON lab_candidate_inputs(revision_id);

CREATE TABLE IF NOT EXISTS lab_validations (
  id             TEXT PRIMARY KEY,
  lab_id         INTEGER NOT NULL REFERENCES lab_labs(id) ON DELETE CASCADE,
  candidate_id   TEXT NOT NULL REFERENCES lab_candidates(id),
  manifest_hash  TEXT NOT NULL,
  policy_version INTEGER NOT NULL,
  policy_hash    TEXT NOT NULL,
  status         TEXT NOT NULL,
  results        TEXT NOT NULL,
  receipt        TEXT NOT NULL,
  run_by         INTEGER NOT NULL,
  started_at     TEXT NOT NULL,
  completed_at   TEXT NOT NULL,
  seq            INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS lab_validations_candidate ON lab_validations(candidate_id, seq);

CREATE TABLE IF NOT EXISTS lab_releases (
  id               TEXT PRIMARY KEY,
  lab_id           INTEGER NOT NULL REFERENCES lab_labs(id) ON DELETE CASCADE,
  number           INTEGER NOT NULL,
  candidate_id     TEXT NOT NULL UNIQUE REFERENCES lab_candidates(id),
  revision_id      TEXT NOT NULL REFERENCES lab_revisions(id),
  channel_version  INTEGER NOT NULL,
  manifest_hash    TEXT NOT NULL,
  validation_id    TEXT NOT NULL REFERENCES lab_validations(id),
  policy_version   INTEGER NOT NULL,
  policy_hash      TEXT NOT NULL,
  artifact_sha256  TEXT NOT NULL,
  artifact_size    INTEGER NOT NULL,
  previous_release TEXT NOT NULL DEFAULT '',
  promoted_by      INTEGER NOT NULL,
  promoted_at      TEXT NOT NULL,
  UNIQUE (lab_id, number)
);

CREATE TABLE IF NOT EXISTS lab_channel_history (
  lab_id      INTEGER NOT NULL REFERENCES lab_labs(id) ON DELETE CASCADE,
  version     INTEGER NOT NULL,
  revision_id TEXT NOT NULL REFERENCES lab_revisions(id),
  release_id  TEXT NOT NULL DEFAULT '',
  at          TEXT NOT NULL,
  PRIMARY KEY (lab_id, version)
);

-- visible_to: 0 = every reader of the repository; otherwise only that user (private
-- workspace activity of the change owner).
CREATE TABLE IF NOT EXISTS lab_events (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  lab_id         INTEGER NOT NULL REFERENCES lab_labs(id) ON DELETE CASCADE,
  type           TEXT NOT NULL,
  visible_to     INTEGER NOT NULL DEFAULT 0,
  actor_id       INTEGER NOT NULL DEFAULT 0,
  change_id      TEXT NOT NULL DEFAULT '',
  revision_id    TEXT NOT NULL DEFAULT '',
  candidate_id   TEXT NOT NULL DEFAULT '',
  release_id     TEXT NOT NULL DEFAULT '',
  validation_id  TEXT NOT NULL DEFAULT '',
  policy_version INTEGER NOT NULL DEFAULT 0,
  at             TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS lab_events_lab ON lab_events(lab_id, id);
