-- Stable per-user review state, Unbottle-native repository authority and the GitHub
-- transport actor (see docs/repository-permissions.md).
--
-- Viewed hunks and the last reviewed head were keyed by GitHub login: users without a
-- linked GitHub account shared one empty key, and a renamed or re-used login would carry
-- someone else's state. They are now keyed by stable local user ID. Existing rows move only
-- where the current data gives one plausible owner; anything else is dropped (it is
-- convenience state, never authorization):
--   - exactly one account currently records the login (any status, case-insensitive), and
--     it is active with a verified GitHub link (dev mode: the configured dev account, for
--     dev repositories only);
--   - that account belongs to the repository's tenant, or is a pre-WorkOS (GitHub sign-in)
--     account whose ID survives an account claim;
--   - for "last reviewed", the review isn't older than the account's current GitHub link.
-- Unavoidable limitation, as for the authorship binding in migration 10: the schema keeps
-- no history of logins, so a GitHub login renamed away and re-used by another account
-- before this upgrade can't be detected for viewed rows (they have no timestamp). Such
-- state is display-only. From this version on, state is keyed by user ID and never moves
-- with a login rename, re-use or GitHub re-link. Kept and dropped counts are audited.

CREATE TEMP TABLE m12_login_owner AS
  SELECT lower(login) AS login, MIN(id) AS id FROM users WHERE login <> '' GROUP BY lower(login) HAVING COUNT(*) = 1;
DELETE FROM m12_login_owner WHERE id NOT IN (SELECT id FROM users WHERE status = 'active' AND github_id IS NOT NULL);
CREATE TEMP TABLE m12_dev_owner AS
  SELECT u.id, lower(u.login) AS login FROM users u JOIN kv ON kv.key = 'dev_user_id' AND CAST(kv.value AS INTEGER) = u.id
  WHERE u.login <> '' AND u.status = 'active';
CREATE TEMP TABLE m12_pr_tenant AS SELECT p.id AS pr_id, r.tenant_id FROM prs p JOIN repos r ON r.id = p.repo_id;

CREATE TABLE viewed_new (
  pr_id   INTEGER NOT NULL REFERENCES prs(id) ON DELETE CASCADE,
  user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  hunk_id TEXT NOT NULL,
  PRIMARY KEY (pr_id, user_id, hunk_id)
);
INSERT OR IGNORE INTO viewed_new(pr_id, user_id, hunk_id)
  SELECT v.pr_id, o.id, v.hunk_id FROM viewed v
  JOIN m12_pr_tenant t ON t.pr_id = v.pr_id
  JOIN m12_login_owner o ON o.login = lower(v.user)
  WHERE t.tenant_id <> 3 AND EXISTS (SELECT 1 FROM tenant_members m WHERE m.user_id = o.id AND m.tenant_id IN (t.tenant_id, 2));
INSERT OR IGNORE INTO viewed_new(pr_id, user_id, hunk_id)
  SELECT v.pr_id, d.id, v.hunk_id FROM viewed v
  JOIN m12_pr_tenant t ON t.pr_id = v.pr_id
  JOIN m12_dev_owner d ON d.login = lower(v.user)
  WHERE t.tenant_id = 3;

CREATE TABLE reviews_new (
  pr_id    INTEGER NOT NULL REFERENCES prs(id) ON DELETE CASCADE,
  user_id  INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  head_sha TEXT NOT NULL,
  at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
  PRIMARY KEY (pr_id, user_id)
);
INSERT OR IGNORE INTO reviews_new(pr_id, user_id, head_sha, at)
  SELECT v.pr_id, o.id, v.head_sha, v.at FROM reviews v
  JOIN m12_pr_tenant t ON t.pr_id = v.pr_id
  JOIN m12_login_owner o ON o.login = lower(v.user)
  JOIN users u ON u.id = o.id
  WHERE t.tenant_id <> 3 AND EXISTS (SELECT 1 FROM tenant_members m WHERE m.user_id = o.id AND m.tenant_id IN (t.tenant_id, 2))
    AND (u.github_linked_at = '' OR v.at >= u.github_linked_at);
INSERT OR IGNORE INTO reviews_new(pr_id, user_id, head_sha, at)
  SELECT v.pr_id, d.id, v.head_sha, v.at FROM reviews v
  JOIN m12_pr_tenant t ON t.pr_id = v.pr_id
  JOIN m12_dev_owner d ON d.login = lower(v.user)
  WHERE t.tenant_id = 3;

INSERT INTO audit_log(actor_kind, action, target, detail) VALUES ('system', 'review_state.migrated', 'schema:12',
  json_object('viewedKept', (SELECT COUNT(*) FROM viewed_new), 'viewedDropped', (SELECT COUNT(*) FROM viewed) - (SELECT COUNT(*) FROM viewed_new),
              'reviewedKept', (SELECT COUNT(*) FROM reviews_new), 'reviewedDropped', (SELECT COUNT(*) FROM reviews) - (SELECT COUNT(*) FROM reviews_new)));

DROP TABLE viewed;
ALTER TABLE viewed_new RENAME TO viewed;
DROP TABLE reviews;
ALTER TABLE reviews_new RENAME TO reviews;
CREATE INDEX reviews_user ON reviews(user_id, pr_id);
DROP TABLE m12_login_owner;
DROP TABLE m12_dev_owner;
DROP TABLE m12_pr_tenant;

-- Queued per-file viewed changes merge per user; their entity is now the user ID.
UPDATE sync_job_keys SET key = (SELECT 'viewed:' || j.pr_id || ':u' || j.actor_id FROM sync_jobs j WHERE j.id = sync_job_keys.job_id)
  WHERE key LIKE 'viewed:%' AND job_id IN (SELECT id FROM sync_jobs WHERE kind = 'viewed.set' AND actor_id > 0);
UPDATE sync_jobs SET entity = 'viewed:' || pr_id || ':u' || actor_id WHERE kind = 'viewed.set' AND actor_id > 0;
-- A reviewer's verdicts stay ordered under their user ID instead of their login.
UPDATE sync_job_keys SET key = (SELECT 'reviewer:' || j.pr_id || ':u' || j.actor_id FROM sync_jobs j WHERE j.id = sync_job_keys.job_id)
  WHERE key LIKE 'reviewer:%' AND job_id IN (SELECT id FROM sync_jobs WHERE kind = 'review.submit' AND actor_id > 0);

-- Repository authority (already present: github | local) gains management: who granted a
-- local permission. transport decides whose GitHub credentials copy review work to GitHub:
-- 'user' (each person's own linked account; the default and earlier behaviour) or 'bot'
-- (the configured GitHub App / bot, chosen explicitly by a repository administrator). It
-- never decides who may access the repository.
ALTER TABLE repo_grants ADD COLUMN granted_by INTEGER NOT NULL DEFAULT 0;
CREATE INDEX repo_grants_repo ON repo_grants(repo_id, source, perm);
ALTER TABLE repos ADD COLUMN transport TEXT NOT NULL DEFAULT 'user';

-- Each queued change keeps the transport and the destination GitHub repository chosen when
-- it was saved, so a later transport change or repository rebinding never redirects it.
-- Open jobs from before this version take the repository's current verified binding.
ALTER TABLE sync_jobs ADD COLUMN transport TEXT NOT NULL DEFAULT 'user';
ALTER TABLE sync_jobs ADD COLUMN dest_github_repo_id INTEGER NOT NULL DEFAULT 0;
UPDATE sync_jobs SET dest_github_repo_id = COALESCE((SELECT r.github_repo_id FROM prs p JOIN repos r ON r.id = p.repo_id
  WHERE p.id = sync_jobs.pr_id AND r.identity_conflict = ''), 0)
  WHERE state IN ('queued','running','blocked','held');

-- Which credentials own a GitHub copy ('' = the author's own account, 'bot'). Edits,
-- deletions and resolutions of a copy go through the account that owns it.
ALTER TABLE comments ADD COLUMN github_via TEXT NOT NULL DEFAULT '';
ALTER TABLE pr_reviews ADD COLUMN github_via TEXT NOT NULL DEFAULT '';
ALTER TABLE prs ADD COLUMN github_via TEXT NOT NULL DEFAULT '';
