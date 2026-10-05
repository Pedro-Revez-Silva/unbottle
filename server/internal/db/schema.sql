CREATE TABLE IF NOT EXISTS repos (
  id            INTEGER PRIMARY KEY,
  name          TEXT NOT NULL UNIQUE,
  source        TEXT NOT NULL,
  github_owner  TEXT NOT NULL DEFAULT '',
  github_repo   TEXT NOT NULL DEFAULT '',
  last_fetched  TEXT,
  created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now'))
);

CREATE TABLE IF NOT EXISTS prs (
  id             INTEGER PRIMARY KEY,
  repo_id        INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
  title          TEXT NOT NULL,
  body           TEXT NOT NULL DEFAULT '',
  author         TEXT NOT NULL DEFAULT '',
  base_ref       TEXT NOT NULL,
  head_ref       TEXT NOT NULL,
  base_sha       TEXT NOT NULL DEFAULT '',
  head_sha       TEXT NOT NULL DEFAULT '',
  merge_base     TEXT NOT NULL DEFAULT '',
  state          TEXT NOT NULL DEFAULT 'open',
  github_number  INTEGER NOT NULL DEFAULT 0,
  github_url     TEXT NOT NULL DEFAULT '',
  created_at     TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
  updated_at     TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now'))
);
CREATE UNIQUE INDEX IF NOT EXISTS prs_github ON prs(repo_id, github_number) WHERE github_number > 0;

-- Author-defined walkthrough. When a PR has no sections, the heuristic order is used.
CREATE TABLE IF NOT EXISTS sections (
  id        INTEGER PRIMARY KEY,
  pr_id     INTEGER NOT NULL REFERENCES prs(id) ON DELETE CASCADE,
  position  INTEGER NOT NULL,
  title     TEXT NOT NULL,
  body      TEXT NOT NULL DEFAULT ''
);

-- Hunk IDs are content hashes, so assignments survive pushes that leave a hunk unchanged.
CREATE TABLE IF NOT EXISTS section_hunks (
  pr_id       INTEGER NOT NULL REFERENCES prs(id) ON DELETE CASCADE,
  hunk_id     TEXT NOT NULL,
  section_id  INTEGER NOT NULL REFERENCES sections(id) ON DELETE CASCADE,
  position    INTEGER NOT NULL,
  file_path   TEXT NOT NULL DEFAULT '', -- lets a rewritten hunk stay in its section after a push
  PRIMARY KEY (pr_id, hunk_id)
);

CREATE TABLE IF NOT EXISTS media (
  id            INTEGER PRIMARY KEY,
  pr_id         INTEGER NOT NULL REFERENCES prs(id) ON DELETE CASCADE,
  kind          TEXT NOT NULL,             -- video | image | diagram | html
  title         TEXT NOT NULL DEFAULT '',
  object_key    TEXT NOT NULL DEFAULT '',
  content_type  TEXT NOT NULL DEFAULT '',
  size          INTEGER NOT NULL DEFAULT 0,
  poster_key    TEXT NOT NULL DEFAULT '',
  duration      REAL NOT NULL DEFAULT 0,
  diagram       TEXT NOT NULL DEFAULT '',  -- JSON steps for animated diagrams
  status        TEXT NOT NULL DEFAULT 'ready', -- processing | ready | failed
  error         TEXT NOT NULL DEFAULT '',
  head_sha      TEXT NOT NULL DEFAULT '',  -- PR head when attached; used for staleness
  created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now'))
);

-- Chapters link a moment in a video to a walkthrough section and/or code location.
CREATE TABLE IF NOT EXISTS chapters (
  id          INTEGER PRIMARY KEY,
  media_id    INTEGER NOT NULL REFERENCES media(id) ON DELETE CASCADE,
  position    INTEGER NOT NULL,
  start_sec   REAL NOT NULL,
  title       TEXT NOT NULL,
  section_key TEXT NOT NULL DEFAULT '',
  file_path   TEXT NOT NULL DEFAULT '',
  line        INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS comments (
  id          INTEGER PRIMARY KEY,
  pr_id       INTEGER NOT NULL REFERENCES prs(id) ON DELETE CASCADE,
  author      TEXT NOT NULL DEFAULT '',
  body        TEXT NOT NULL,
  file_path   TEXT NOT NULL DEFAULT '',
  line        INTEGER NOT NULL DEFAULT 0,
  side        TEXT NOT NULL DEFAULT 'RIGHT',
  hunk_id     TEXT NOT NULL DEFAULT '',
  commit_sha  TEXT NOT NULL DEFAULT '',
  resolved    INTEGER NOT NULL DEFAULT 0,
  github_id   INTEGER NOT NULL DEFAULT 0,
  github_url  TEXT NOT NULL DEFAULT '',
  sync_error  TEXT NOT NULL DEFAULT '',
  created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now'))
);
CREATE INDEX IF NOT EXISTS comments_pr ON comments(pr_id);

CREATE TABLE IF NOT EXISTS webhook_deliveries (
  id          TEXT PRIMARY KEY,
  received_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now'))
);

-- Every head the PR has had. Pinned in the mirror, so any two revisions can be diffed after force-pushes.
CREATE TABLE IF NOT EXISTS revisions (
  pr_id      INTEGER NOT NULL REFERENCES prs(id) ON DELETE CASCADE,
  head_sha   TEXT NOT NULL,
  base_sha   TEXT NOT NULL,
  seen_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
  PRIMARY KEY (pr_id, head_sha)
);

-- Viewed state is per hunk (content-hashed), so unchanged hunks stay viewed across pushes.
CREATE TABLE IF NOT EXISTS viewed (
  pr_id    INTEGER NOT NULL REFERENCES prs(id) ON DELETE CASCADE,
  user     TEXT NOT NULL,
  hunk_id  TEXT NOT NULL,
  PRIMARY KEY (pr_id, user, hunk_id)
);

-- Last head each user reviewed, to offer "changes since your last review".
CREATE TABLE IF NOT EXISTS reviews (
  pr_id     INTEGER NOT NULL REFERENCES prs(id) ON DELETE CASCADE,
  user      TEXT NOT NULL,
  head_sha  TEXT NOT NULL,
  at        TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
  PRIMARY KEY (pr_id, user)
);
CREATE UNIQUE INDEX IF NOT EXISTS comments_github ON comments(github_id) WHERE github_id > 0;
