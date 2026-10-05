package db

import (
	"database/sql"
	_ "embed"
	"fmt"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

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
}

func Open(path string) (*sql.DB, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)", path)
	d, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// WAL lets readers proceed during a write; busy_timeout serialises concurrent writers.
	d.SetMaxOpenConns(8)
	if err := migrate(d); err != nil {
		d.Close()
		return nil, err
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
	for i := v; i < len(migrations); i++ {
		tx, err := d.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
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
