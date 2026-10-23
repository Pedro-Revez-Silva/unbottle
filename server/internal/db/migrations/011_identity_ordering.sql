-- Follow-up hardening of tenancy (independent review, 2026-10-23).
--
-- Mirror storage: every repository gets its own mirror directory, never shared with
-- another repository ID. Repositories from before tenancy keep their (globally unique)
-- old name; repositories created since use a random storage ID under "store/", a namespace
-- repository names (no "/") can't reach. Any mirror shared by two rows keeps only the
-- oldest; the others get a fresh directory and fetch again.
UPDATE repos SET mirror = 'store/legacy-' || id
  WHERE mirror = '' OR id NOT IN (SELECT MIN(id) FROM repos GROUP BY mirror);
CREATE UNIQUE INDEX repos_mirror ON repos(mirror) WHERE mirror <> '';

-- Membership ordering: every recorded change bumps version, so a WorkOS read that started
-- before a revocation can't overwrite it (compare-and-swap on version).
ALTER TABLE tenant_members ADD COLUMN version INTEGER NOT NULL DEFAULT 0;

-- Imported GitHub content keeps its author's numeric GitHub account ID (stable across
-- renames). It binds to the local account that linked that verified GitHub ID, now or
-- later; logins and emails are never used for this.
ALTER TABLE comments ADD COLUMN author_github_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE pr_reviews ADD COLUMN author_github_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE prs ADD COLUMN author_github_id INTEGER NOT NULL DEFAULT 0;
UPDATE comments SET author_github_id = COALESCE((SELECT github_id FROM users WHERE users.id = comments.author_id), 0) WHERE author_id > 0;
UPDATE pr_reviews SET author_github_id = COALESCE((SELECT github_id FROM users WHERE users.id = pr_reviews.author_id), 0) WHERE author_id > 0;
UPDATE prs SET author_github_id = COALESCE((SELECT github_id FROM users WHERE users.id = prs.author_id), 0) WHERE author_id > 0;
CREATE INDEX comments_author_github ON comments(author_github_id) WHERE author_github_id > 0 AND author_id = 0;
CREATE INDEX pr_reviews_author_github ON pr_reviews(author_github_id) WHERE author_github_id > 0 AND author_id = 0;
CREATE INDEX prs_author_github ON prs(author_github_id) WHERE author_github_id > 0 AND author_id = 0;

-- GitHub repository identity: the immutable numeric ID verified when the repository was
-- registered. A path that later resolves to a different repository (deleted and re-created,
-- renamed away and reused) is a conflict: access and sync stop until an operator decides
-- (unbottle-server bind-github-repo). Repositories from before this version have no recorded
-- ID and stay inaccessible until an operator binds one; it is never guessed from the path.
ALTER TABLE repos ADD COLUMN github_repo_id INTEGER NOT NULL DEFAULT 0;
ALTER TABLE repos ADD COLUMN identity_conflict TEXT NOT NULL DEFAULT '';
CREATE INDEX repos_github_id ON repos(github_repo_id) WHERE github_repo_id > 0;
