-- Tenancy and identity.
--
-- A tenant is a WorkOS organization, or one of the fixed tenants seeded here. Every
-- repository belongs to exactly one tenant. Repositories that existed before tenancy go to
-- the quarantined "legacy" tenant, which nobody can sign in to, until an operator adopts
-- them (unbottle-server adopt-repo). Users become stable local accounts with a WorkOS user
-- ID and, separately, a verified GitHub account link; neither is ever matched by email or
-- login. Security-relevant authorship is recorded by local user ID. repo_access is replaced
-- by per-tenant grants (the old cache is dropped, so access is re-verified). audit_log is
-- append-only for the application.

CREATE TABLE tenants (
  id            INTEGER PRIMARY KEY,
  slug          TEXT NOT NULL UNIQUE,
  name          TEXT NOT NULL DEFAULT '',
  kind          TEXT NOT NULL,                 -- quarantine | github_compat | dev | workos
  workos_org_id TEXT UNIQUE,
  status        TEXT NOT NULL DEFAULT 'active', -- active | disabled
  created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now'))
);
INSERT INTO tenants(id, slug, name, kind, status) VALUES
  (1, 'legacy', 'Quarantined legacy data', 'quarantine', 'disabled'),
  (2, 'github', 'GitHub compatibility', 'github_compat', 'active'),
  (3, 'local', 'Local development', 'dev', 'active');

CREATE TABLE repos_new (
  id            INTEGER PRIMARY KEY,
  tenant_id     INTEGER NOT NULL REFERENCES tenants(id),
  name          TEXT NOT NULL,
  source        TEXT NOT NULL,
  github_owner  TEXT NOT NULL DEFAULT '',
  github_repo   TEXT NOT NULL DEFAULT '',
  last_fetched  TEXT,
  created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
  authority     TEXT NOT NULL DEFAULT 'github', -- github | local: what decides repository access
  mirror        TEXT NOT NULL DEFAULT '',       -- mirror directory name ('' = name)
  created_by    INTEGER NOT NULL DEFAULT 0,
  UNIQUE (tenant_id, name)
);
INSERT INTO repos_new(id, tenant_id, name, source, github_owner, github_repo, last_fetched, created_at, authority, mirror)
  SELECT id, 1, name, source, github_owner, github_repo, last_fetched, created_at,
         CASE WHEN github_owner <> '' THEN 'github' ELSE 'local' END, name FROM repos;
DROP TABLE repos;
ALTER TABLE repos_new RENAME TO repos;
CREATE INDEX repos_github ON repos(github_owner COLLATE NOCASE, github_repo COLLATE NOCASE) WHERE github_owner <> '';

CREATE TABLE users_new (
  id                 INTEGER PRIMARY KEY,
  workos_user_id     TEXT UNIQUE,
  email              TEXT NOT NULL DEFAULT '',       -- display only; never used to match accounts
  status             TEXT NOT NULL DEFAULT 'active', -- active | deleted
  github_id          INTEGER UNIQUE,                 -- verified GitHub account link (NULL: none)
  login              TEXT NOT NULL DEFAULT '',       -- GitHub login at the last verification
  name               TEXT NOT NULL DEFAULT '',
  avatar_url         TEXT NOT NULL DEFAULT '',
  access_token       BLOB,
  refresh_token      BLOB,
  token_expires_at   TEXT NOT NULL DEFAULT '',
  refresh_expires_at TEXT NOT NULL DEFAULT '',
  github_linked_at   TEXT NOT NULL DEFAULT '',
  created_at         TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
  last_seen_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now'))
);
INSERT INTO users_new(id, github_id, login, name, avatar_url, access_token, refresh_token, token_expires_at, refresh_expires_at, github_linked_at, created_at, last_seen_at)
  SELECT id, github_id, login, name, avatar_url, access_token, refresh_token, token_expires_at, refresh_expires_at, created_at, created_at, last_seen_at FROM users;
DROP TABLE users;
ALTER TABLE users_new RENAME TO users;

CREATE TABLE tenant_members (
  tenant_id            INTEGER NOT NULL REFERENCES tenants(id),
  user_id              INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  role                 TEXT NOT NULL DEFAULT 'member',
  status               TEXT NOT NULL DEFAULT 'active', -- active | inactive | pending | removed
  workos_membership_id TEXT UNIQUE,
  source_updated_at    TEXT NOT NULL DEFAULT '',       -- WorkOS updated_at of the applied state
  verified_at          INTEGER NOT NULL DEFAULT 0,     -- unix ms of the last authoritative check
  PRIMARY KEY (tenant_id, user_id)
);
-- Existing sign-ins were GitHub-compatibility users.
INSERT INTO tenant_members(tenant_id, user_id, role, status, verified_at)
  SELECT 2, id, 'member', 'active', 0 FROM users;

ALTER TABLE sessions ADD COLUMN tenant_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN workos_session_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN upstream BLOB;
ALTER TABLE sessions ADD COLUMN validated_at INTEGER NOT NULL DEFAULT 0;
UPDATE sessions SET tenant_id = 2;
CREATE INDEX sessions_user ON sessions(user_id);
CREATE INDEX sessions_workos ON sessions(workos_session_id) WHERE workos_session_id <> '';

ALTER TABLE api_tokens ADD COLUMN tenant_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE api_tokens ADD COLUMN expires_at TEXT NOT NULL DEFAULT '';
UPDATE api_tokens SET tenant_id = 2, expires_at = strftime('%Y-%m-%dT%H:%M:%SZ', created_at, '+90 days');

-- Sign-in attempts started before this version weren't bound to a browser.
DELETE FROM oauth_states;
ALTER TABLE oauth_states ADD COLUMN purpose TEXT NOT NULL DEFAULT '';
ALTER TABLE oauth_states ADD COLUMN browser_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE oauth_states ADD COLUMN verifier BLOB;
ALTER TABLE oauth_states ADD COLUMN user_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE oauth_states ADD COLUMN tenant_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE oauth_states ADD COLUMN session_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE oauth_states ADD COLUMN pending BLOB;

DROP TABLE repo_access;
CREATE TABLE repo_grants (
  tenant_id   INTEGER NOT NULL REFERENCES tenants(id),
  user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  repo_id     INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
  perm        INTEGER NOT NULL,
  source      TEXT NOT NULL DEFAULT 'github', -- github (verified with the user's own token) | local
  github_id   INTEGER NOT NULL DEFAULT 0,      -- GitHub account the permission was verified for
  verified_at INTEGER NOT NULL,                -- unix ms
  PRIMARY KEY (tenant_id, user_id, repo_id)
);

ALTER TABLE prs ADD COLUMN author_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE comments ADD COLUMN author_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pr_reviews ADD COLUMN author_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE walkthrough_proposals ADD COLUMN author_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE media ADD COLUMN uploader_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sync_jobs ADD COLUMN actor_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sync_jobs ADD COLUMN actor_github_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE sync_jobs ADD COLUMN tenant_id INTEGER NOT NULL DEFAULT 0;
CREATE INDEX comments_author ON comments(author_id) WHERE author_id > 0;
-- GitHub IDs map to Unbottle objects per PR, never globally: a GitHub object can only be
-- adopted into the PR (and so the tenant) it was read for.
DROP INDEX IF EXISTS comments_github;
CREATE UNIQUE INDEX comments_github ON comments(pr_id, github_id) WHERE github_id > 0;
DROP INDEX IF EXISTS pr_reviews_github;
CREATE UNIQUE INDEX pr_reviews_github ON pr_reviews(pr_id, github_id) WHERE github_id > 0;
CREATE INDEX sync_jobs_actor ON sync_jobs(actor_id, state);

-- Authorship was recorded by GitHub login. Bind it to the account that signed in with that
-- login, only where exactly one account has it; anything else stays unbound (0), which no
-- one can act on as its author.
CREATE TEMP TABLE login_map AS SELECT lower(login) AS login, MIN(id) AS id, MIN(github_id) AS github_id FROM users
  WHERE login <> '' GROUP BY lower(login) HAVING COUNT(*) = 1;
UPDATE prs SET author_id = COALESCE((SELECT id FROM login_map WHERE login_map.login = lower(prs.author)), 0);
UPDATE comments SET author_id = COALESCE((SELECT id FROM login_map WHERE login_map.login = lower(comments.author)), 0);
UPDATE pr_reviews SET author_id = COALESCE((SELECT id FROM login_map WHERE login_map.login = lower(pr_reviews.author)), 0);
UPDATE walkthrough_proposals SET author_id = COALESCE((SELECT id FROM login_map WHERE login_map.login = lower(walkthrough_proposals.author)), 0);
UPDATE sync_jobs SET
  actor_id = COALESCE((SELECT id FROM login_map WHERE login_map.login = lower(sync_jobs.actor)), 0),
  actor_github_id = COALESCE((SELECT github_id FROM login_map WHERE login_map.login = lower(sync_jobs.actor)), 0),
  tenant_id = COALESCE((SELECT r.tenant_id FROM prs p JOIN repos r ON r.id = p.repo_id WHERE p.id = sync_jobs.pr_id), 0);
DROP TABLE login_map;

CREATE TABLE workos_events (
  id          TEXT PRIMARY KEY,
  event       TEXT NOT NULL,
  created_at  TEXT NOT NULL DEFAULT '',
  received_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
  source      TEXT NOT NULL DEFAULT ''
);
CREATE TABLE kv (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL DEFAULT ''
);

CREATE TABLE audit_log (
  id         INTEGER PRIMARY KEY,
  at         TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
  tenant_id  INTEGER NOT NULL DEFAULT 0,
  actor_id   INTEGER NOT NULL DEFAULT 0,
  actor_kind TEXT NOT NULL,              -- user | system | operator | workos
  action     TEXT NOT NULL,
  target     TEXT NOT NULL DEFAULT '',
  detail     TEXT NOT NULL DEFAULT '{}', -- identifiers and outcomes only; never secrets or content
  request_id TEXT NOT NULL DEFAULT ''
);
CREATE INDEX audit_log_tenant ON audit_log(tenant_id, id);
CREATE TRIGGER audit_log_no_update BEFORE UPDATE ON audit_log BEGIN SELECT RAISE(ABORT, 'audit log is append-only'); END;
CREATE TRIGGER audit_log_no_delete BEFORE DELETE ON audit_log BEGIN SELECT RAISE(ABORT, 'audit log is append-only'); END;
