CREATE TABLE sections_new (
  id        INTEGER PRIMARY KEY AUTOINCREMENT,
  pr_id     INTEGER NOT NULL REFERENCES prs(id) ON DELETE CASCADE,
  position  INTEGER NOT NULL,
  title     TEXT NOT NULL,
  body      TEXT NOT NULL DEFAULT ''
);
INSERT INTO sections_new(id, pr_id, position, title, body) SELECT id, pr_id, position, title, body FROM sections;
DROP TABLE sections;
ALTER TABLE sections_new RENAME TO sections;
