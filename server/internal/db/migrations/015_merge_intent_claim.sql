-- Native merge intent ownership. claimed_at is set, under the repository's ref lock and
-- before the base branch is updated, by the one request whose compare-and-swap is about to
-- apply that intent's ref update. A losing request can compute the same merge SHA (a
-- fast-forward, or a byte-identical merge commit), so the SHA alone doesn't say which
-- request moved the branch: recovery completes only claimed intents and never promotes an
-- unclaimed one.
--
-- Intents still pending from before this migration were written by code that didn't
-- claim. They are marked 'legacy' so they keep the earlier recovery (completed when the
-- branch contains their result). For those rows ownership can't be proven: if several
-- were pending for the same PR and SHA, the first by ID becomes the completion.
ALTER TABLE native_merges ADD COLUMN claimed_at TEXT NOT NULL DEFAULT '';
UPDATE native_merges SET claimed_at = 'legacy' WHERE state = 'pending';
