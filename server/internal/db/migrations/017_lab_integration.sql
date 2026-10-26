-- Continuous Lab development integration (POC, API contract v2). Besides the release
-- channel moved only by validated promotion, each lab has an integration head: the shared
-- development state that writers advance by integrating exact saved revisions, in the
-- server's commit order. Integrating isn't validating or releasing.
--
-- Existing labs start at integration version 1 = their channel version-1 (empty)
-- revision. Revisions and changes record which head their base is a snapshot of; v1 data
-- is all channel-based.

-- workflow is fixed when a lab is created: 'checkpoints' (v1: candidates of selected shared
-- revisions) or 'integration' (v2: integrate into the development head; candidates freeze
-- integration snapshots). The two promotion paths never mix in one lab, so a promotion
-- can't replace release content the other path produced. Existing labs are checkpoint labs.
ALTER TABLE lab_labs ADD COLUMN workflow TEXT NOT NULL DEFAULT 'checkpoints';
ALTER TABLE lab_labs ADD COLUMN integration_version INTEGER NOT NULL DEFAULT 1;
ALTER TABLE lab_labs ADD COLUMN integration_revision TEXT NOT NULL DEFAULT '';
ALTER TABLE lab_labs ADD COLUMN integration_updated_at TEXT NOT NULL DEFAULT '';
UPDATE lab_labs SET
  integration_revision = COALESCE((SELECT revision_id FROM lab_channel_history h WHERE h.lab_id = lab_labs.id AND h.version = 1), channel_revision),
  integration_updated_at = created_at;

-- source_revision is the change revision whose delta was integrated ('' for version 1);
-- author_id is that change's owner, integrated_by the actor.
CREATE TABLE IF NOT EXISTS lab_integration_history (
  lab_id          INTEGER NOT NULL REFERENCES lab_labs(id) ON DELETE CASCADE,
  version         INTEGER NOT NULL,
  revision_id     TEXT NOT NULL REFERENCES lab_revisions(id),
  source_revision TEXT NOT NULL DEFAULT '',
  change_id       TEXT NOT NULL DEFAULT '',
  author_id       INTEGER NOT NULL DEFAULT 0,
  integrated_by   INTEGER NOT NULL DEFAULT 0,
  at              TEXT NOT NULL,
  PRIMARY KEY (lab_id, version)
);
CREATE UNIQUE INDEX IF NOT EXISTS lab_integration_source ON lab_integration_history(lab_id, source_revision) WHERE source_revision <> '';
INSERT INTO lab_integration_history(lab_id, version, revision_id, at)
  SELECT id, 1, integration_revision, created_at FROM lab_labs;

ALTER TABLE lab_revisions ADD COLUMN base_kind TEXT NOT NULL DEFAULT 'channel';
ALTER TABLE lab_changes ADD COLUMN base_kind TEXT NOT NULL DEFAULT 'channel';

-- A candidate freezing an integration snapshot (no selected inputs); 0/'' otherwise.
ALTER TABLE lab_candidates ADD COLUMN integration_version INTEGER NOT NULL DEFAULT 0;
ALTER TABLE lab_candidates ADD COLUMN integration_revision TEXT NOT NULL DEFAULT '';
