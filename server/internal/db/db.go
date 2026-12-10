package db

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"strings"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

//go:embed migrations/010_tenancy.sql
var migration10 string

//go:embed migrations/011_identity_ordering.sql
var migration11 string

//go:embed migrations/012_local_identity_authority.sql
var migration12 string

//go:embed migrations/013_audit_retention.sql
var migration13 string

//go:embed migrations/014_repository_hosting.sql
var migration14 string

//go:embed migrations/015_merge_intent_claim.sql
var migration15 string

//go:embed migrations/016_continuous_lab.sql
var migration16 string

//go:embed migrations/017_lab_integration.sql
var migration17 string

//go:embed migrations/018_changes.sql
var migration18 string

//go:embed migrations/019_repository_visibility.sql
var migration19 string

//go:embed migrations/020_change_reviews.sql
var migration20 string

//go:embed migrations/021_checks.sql
var migration21 string

//go:embed migrations/022_secret_files.sql
var migration22 string

//go:embed migrations/023_pr_text_revision.sql
var migration23 string

//go:embed migrations/024_required_checks.sql
var migration24 string

//go:embed migrations/025_media_placements.sql
var migration25 string

//go:embed migrations/026_section_ids_never_reused.sql
var migration26 string

//go:embed migrations/027_section_placements.sql
var migration27 string

//go:embed migrations/028_production_indexes.sql
var migration28 string

//go:embed migrations/029_pr_diff_stats.sql
var migration29 string

// migrations run in order after the baseline schema; user_version records how many
// have been applied. Append only, never edit an applied entry.
var migrations = []string{
	// 1: threads, pending (draft review) comments and how a comment was mirrored to GitHub.
	`ALTER TABLE comments ADD COLUMN parent_id INTEGER NOT NULL DEFAULT 0;
	 ALTER TABLE comments ADD COLUMN pending INTEGER NOT NULL DEFAULT 0;
	 ALTER TABLE comments ADD COLUMN github_kind TEXT NOT NULL DEFAULT '';
	 ALTER TABLE comments ADD COLUMN github_thread TEXT NOT NULL DEFAULT '';
	 CREATE INDEX IF NOT EXISTS comments_parent ON comments(parent_id) WHERE parent_id > 0;`,
	// 2: submitted reviews (approve / request changes / comment), local or mirrored from GitHub.
	`CREATE TABLE IF NOT EXISTS pr_reviews (
	   id           INTEGER PRIMARY KEY,
	   pr_id        INTEGER NOT NULL REFERENCES prs(id) ON DELETE CASCADE,
	   author       TEXT NOT NULL,
	   state        TEXT NOT NULL,
	   body         TEXT NOT NULL DEFAULT '',
	   commit_sha   TEXT NOT NULL DEFAULT '',
	   github_id    INTEGER NOT NULL DEFAULT 0,
	   github_url   TEXT NOT NULL DEFAULT '',
	   submitted_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now'))
	 );
	 CREATE UNIQUE INDEX IF NOT EXISTS pr_reviews_github ON pr_reviews(github_id) WHERE github_id > 0;
	 CREATE INDEX IF NOT EXISTS pr_reviews_pr ON pr_reviews(pr_id);
	 ALTER TABLE prs ADD COLUMN draft INTEGER NOT NULL DEFAULT 0;
	 ALTER TABLE prs ADD COLUMN merged_sha TEXT NOT NULL DEFAULT '';`,
	// 3: accounts. GitHub tokens are encrypted; session and API token secrets are stored as hashes.
	`CREATE TABLE IF NOT EXISTS users (
	   id                 INTEGER PRIMARY KEY,
	   github_id          INTEGER NOT NULL UNIQUE,
	   login              TEXT NOT NULL,
	   name               TEXT NOT NULL DEFAULT '',
	   avatar_url         TEXT NOT NULL DEFAULT '',
	   access_token       BLOB,
	   refresh_token      BLOB,
	   token_expires_at   TEXT NOT NULL DEFAULT '',
	   refresh_expires_at TEXT NOT NULL DEFAULT '',
	   created_at         TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
	   last_seen_at       TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now'))
	 );
	 CREATE TABLE IF NOT EXISTS sessions (
	   id_hash     TEXT PRIMARY KEY,
	   user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	   csrf        TEXT NOT NULL,
	   created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
	   expires_at  TEXT NOT NULL
	 );
	 CREATE TABLE IF NOT EXISTS api_tokens (
	   id          INTEGER PRIMARY KEY,
	   user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	   name        TEXT NOT NULL,
	   hash        TEXT NOT NULL UNIQUE,
	   prefix      TEXT NOT NULL,
	   created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
	   last_used_at TEXT NOT NULL DEFAULT ''
	 );
	 CREATE TABLE IF NOT EXISTS oauth_states (
	   state       TEXT PRIMARY KEY,
	   return_to   TEXT NOT NULL DEFAULT '',
	   cli_port    INTEGER NOT NULL DEFAULT 0,
	   cli_nonce   TEXT NOT NULL DEFAULT '',
	   created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now'))
	 );`,
	// 4: reviewers, assignees and labels mirrored from GitHub (JSON), for the inbox and header.
	`ALTER TABLE prs ADD COLUMN meta TEXT NOT NULL DEFAULT '{}';`,
	// 5: edit/delete sync. Deleted comments keep a tombstone so replies stay threaded.
	`ALTER TABLE comments ADD COLUMN edited_at TEXT NOT NULL DEFAULT '';
	 ALTER TABLE comments ADD COLUMN deleted INTEGER NOT NULL DEFAULT 0;
	 ALTER TABLE comments ADD COLUMN applied_sha TEXT NOT NULL DEFAULT '';`,
	// 6: media from CI (groups), before/after comparisons, and video transcripts with
	// full-text search. transcript_status: '' (not attempted) | none | ready | failed.
	`ALTER TABLE media ADD COLUMN group_name TEXT NOT NULL DEFAULT '';
	 ALTER TABLE media ADD COLUMN before_key TEXT NOT NULL DEFAULT '';
	 ALTER TABLE media ADD COLUMN transcript_status TEXT NOT NULL DEFAULT '';
	 ALTER TABLE media ADD COLUMN transcript_error TEXT NOT NULL DEFAULT '';
	 CREATE TABLE IF NOT EXISTS transcript_segments (
	   id        INTEGER PRIMARY KEY,
	   media_id  INTEGER NOT NULL REFERENCES media(id) ON DELETE CASCADE,
	   position  INTEGER NOT NULL,
	   start_sec REAL NOT NULL,
	   end_sec   REAL NOT NULL,
	   text      TEXT NOT NULL
	 );
	 CREATE INDEX IF NOT EXISTS transcript_segments_media ON transcript_segments(media_id, position);
	 CREATE VIRTUAL TABLE IF NOT EXISTS transcript_fts USING fts5(text, content='transcript_segments', content_rowid='id');
	 CREATE TRIGGER IF NOT EXISTS transcript_segments_ai AFTER INSERT ON transcript_segments BEGIN
	   INSERT INTO transcript_fts(rowid, text) VALUES (new.id, new.text);
	 END;
	 CREATE TRIGGER IF NOT EXISTS transcript_segments_ad AFTER DELETE ON transcript_segments BEGIN
	   INSERT INTO transcript_fts(transcript_fts, rowid, text) VALUES ('delete', old.id, old.text);
	 END;
	 CREATE TRIGGER IF NOT EXISTS transcript_segments_au AFTER UPDATE ON transcript_segments BEGIN
	   INSERT INTO transcript_fts(transcript_fts, rowid, text) VALUES ('delete', old.id, old.text);
	   INSERT INTO transcript_fts(rowid, text) VALUES (new.id, new.text);
	 END;`,
	// 7: walkthroughs proposed by agents (or people) for the author to accept or dismiss.
	// sections is JSON: [{"title","body","hunks":[hunk IDs]}].
	`CREATE TABLE IF NOT EXISTS walkthrough_proposals (
	   id          INTEGER PRIMARY KEY,
	   pr_id       INTEGER NOT NULL REFERENCES prs(id) ON DELETE CASCADE,
	   author      TEXT NOT NULL,
	   rationale   TEXT NOT NULL DEFAULT '',
	   sections    TEXT NOT NULL,
	   head_sha    TEXT NOT NULL DEFAULT '',
	   created_at  TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now'))
	 );
	 CREATE INDEX IF NOT EXISTS walkthrough_proposals_pr ON walkthrough_proposals(pr_id);`,
	// 8: Unbottle owns review state; GitHub is updated asynchronously. Each accepted action
	// writes a sync job in the same transaction. Jobs sharing a key run in order; subject
	// keys name what a job changes (for per-entity status and inbound protection).
	// sync_key is the hidden marker tying a GitHub copy back to its Unbottle object.
	// repo_access persists positive permission checks so sessions survive GitHub outages.
	`CREATE TABLE IF NOT EXISTS sync_jobs (
	   id           INTEGER PRIMARY KEY,
	   kind         TEXT NOT NULL,
	   pr_id        INTEGER NOT NULL REFERENCES prs(id) ON DELETE CASCADE,
	   entity       TEXT NOT NULL DEFAULT '',
	   actor        TEXT NOT NULL,
	   payload      TEXT NOT NULL DEFAULT '{}',
	   state        TEXT NOT NULL DEFAULT 'queued', -- queued | running | done | blocked | cancelled
	   phase        TEXT NOT NULL DEFAULT '',       -- sent: a create may have reached GitHub
	   attempts     INTEGER NOT NULL DEFAULT 0,
	   run_after    INTEGER NOT NULL DEFAULT 0,     -- unix ms
	   lease_until  INTEGER NOT NULL DEFAULT 0,     -- unix ms
	   last_error   TEXT NOT NULL DEFAULT '',
	   block_reason TEXT NOT NULL DEFAULT '',       -- auth | denied | rejected | conflict
	   created_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
	   updated_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%SZ','now')),
	   done_at      TEXT NOT NULL DEFAULT ''
	 );
	 CREATE INDEX IF NOT EXISTS sync_jobs_open ON sync_jobs(state, run_after);
	 CREATE INDEX IF NOT EXISTS sync_jobs_pr ON sync_jobs(pr_id, state);
	 CREATE TABLE IF NOT EXISTS sync_job_keys (
	   job_id  INTEGER NOT NULL REFERENCES sync_jobs(id) ON DELETE CASCADE,
	   key     TEXT NOT NULL,
	   subject INTEGER NOT NULL DEFAULT 1,
	   PRIMARY KEY (job_id, key)
	 );
	 CREATE INDEX IF NOT EXISTS sync_job_keys_key ON sync_job_keys(key, job_id);
	 ALTER TABLE comments ADD COLUMN sync_key TEXT NOT NULL DEFAULT '';
	 ALTER TABLE comments ADD COLUMN review_id INTEGER NOT NULL DEFAULT 0;
	 CREATE INDEX IF NOT EXISTS comments_sync_key ON comments(sync_key) WHERE sync_key <> '';
	 ALTER TABLE pr_reviews ADD COLUMN sync_key TEXT NOT NULL DEFAULT '';
	 ALTER TABLE prs ADD COLUMN sync_key TEXT NOT NULL DEFAULT '';
	 CREATE TABLE IF NOT EXISTS pr_sync (
	   pr_id        INTEGER PRIMARY KEY REFERENCES prs(id) ON DELETE CASCADE,
	   pulled_at    TEXT NOT NULL DEFAULT '',
	   attempted_at TEXT NOT NULL DEFAULT '',
	   error        TEXT NOT NULL DEFAULT ''
	 );
	 CREATE TABLE IF NOT EXISTS inbound_tasks (
	   key        TEXT PRIMARY KEY,               -- fetch:<repo id> | pr:<repo id>:<number>
	   repo_id    INTEGER NOT NULL REFERENCES repos(id) ON DELETE CASCADE,
	   number     INTEGER NOT NULL DEFAULT 0,
	   due_at     INTEGER NOT NULL,               -- unix ms
	   attempts   INTEGER NOT NULL DEFAULT 0,
	   last_error TEXT NOT NULL DEFAULT ''
	 );
	 CREATE TABLE IF NOT EXISTS repo_access (
	   user_id     INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	   repo        TEXT NOT NULL,                  -- lower-case owner/name
	   perm        INTEGER NOT NULL,
	   verified_at INTEGER NOT NULL,               -- unix ms of the last positive check
	   PRIMARY KEY (user_id, repo)
	 );`,
	// 9: periodic discovery of a linked repository's open PRs (webhooks can be missed).
	// Retry backoff lives in inbound_tasks; this keeps when GitHub was last listed.
	// sync_jobs.state gains 'held': saved for a linked PR that isn't on GitHub yet, released
	// in order when it is published.
	`CREATE TABLE IF NOT EXISTS repo_sync (
	   repo_id      INTEGER PRIMARY KEY REFERENCES repos(id) ON DELETE CASCADE,
	   listed_at    TEXT NOT NULL DEFAULT '',
	   attempted_at TEXT NOT NULL DEFAULT '',
	   error        TEXT NOT NULL DEFAULT ''
	 );`,
	// 10: tenancy and identity; see migrations/010_tenancy.sql.
	migration10,
	// 11: unique mirror storage, membership versions, numeric GitHub authorship; see
	// migrations/011_identity_ordering.sql.
	migration11,
	// 12: review state by local user ID, repository grant management and the GitHub
	// transport actor; see migrations/012_local_identity_authority.sql.
	migration12,
	// 13: audit archive identity and prune ledger; see migrations/013_audit_retention.sql.
	migration13,
	// 14: repository description, branch protection and native merge intents; see
	// migrations/014_repository_hosting.sql.
	migration14,
	// 15: which request claimed a native merge's ref update; see
	// migrations/015_merge_intent_claim.sql.
	migration15,
	// 16: the experimental Continuous Lab's metadata; see migrations/016_continuous_lab.sql.
	migration16,
	// 17: the Continuous Lab's development integration head; see
	// migrations/017_lab_integration.sql.
	migration17,
	migration18,
	migration19,
	migration20,
	migration21,
	migration22,
	migration23,
	migration24,
	migration25,
	migration26,
	migration27,
	migration28,
	migration29,
}

func sqliteURIPath(path string) string {
	return strings.NewReplacer("?", "%3F", "#", "%23").Replace(path)
}

func Open(path string) (*sql.DB, error) {
	// Transactions take the write lock when they begin (_txlock=immediate): a transaction
	// that reads and then writes can't fail mid-way because another writer (e.g. a sync
	// worker) committed in between; it waits its turn under busy_timeout instead.
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_txlock=immediate", sqliteURIPath(path))
	d, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// WAL lets readers proceed during a write; busy_timeout serialises concurrent writers.
	// Keep all 8 connections warm in the pool so concurrent queries don't reopen and re-run PRAGMAs.
	d.SetMaxOpenConns(8)
	d.SetMaxIdleConns(8)
	if err := migrate(d); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

func OpenReadOnly(path string, conns int) (*sql.DB, error) {
	dsn := fmt.Sprintf("file:%s?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(250)", sqliteURIPath(path))
	d, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	d.SetMaxOpenConns(conns)
	d.SetMaxIdleConns(conns)
	var mode string
	if err := d.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		d.Close()
		return nil, err
	}
	if mode != "wal" {
		d.Close()
		return nil, fmt.Errorf("a read-only handle needs the database in WAL mode, not %q: open it with Open first", mode)
	}
	return d, nil
}

func migrate(d *sql.DB) error {
	if _, err := d.Exec(schema); err != nil {
		return fmt.Errorf("apply schema: %w", err)
	}
	var v int
	if err := d.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v >= len(migrations) {
		return nil
	}
	// A migration that rebuilds a table must not cascade deletes into its children, so
	// migrations run with foreign key enforcement off on one connection (it can't change
	// inside a transaction), and foreign_key_check must pass before each commits.
	ctx := context.Background()
	conn, err := d.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `PRAGMA foreign_keys=OFF`); err != nil {
		return err
	}
	defer conn.ExecContext(ctx, `PRAGMA foreign_keys=ON`)
	for i := v; i < len(migrations); i++ {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		var table, parent string
		var rowid, fkid sql.NullInt64
		switch err := tx.QueryRow(`PRAGMA foreign_key_check`).Scan(&table, &rowid, &parent, &fkid); {
		case err == nil:
			tx.Rollback()
			return fmt.Errorf("migration %d: foreign key violation in %s row %d (references %s)", i+1, table, rowid.Int64, parent)
		case !errors.Is(err, sql.ErrNoRows):
			tx.Rollback()
			return fmt.Errorf("migration %d: foreign key check: %w", i+1, err)
		}
		if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}
