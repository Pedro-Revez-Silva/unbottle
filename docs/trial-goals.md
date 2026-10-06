# Trial-phase goals

Everything needed for the team to use Unbottle as its PR interface during a trial.
Each goal is done when its acceptance criteria pass in automated tests
(Go integration tests against `ghfake`, plus Playwright where there is UI).

| # | Goal | Status |
|---|---|---|
| 1 | GitHub authentication | done |
| 2 | Per-user access control | done |
| 3 | PR metadata: reviewers, assignees, labels, draft | done |
| 4 | Inbox | done |
| 5 | Full comment sync and suggested changes | done |
| 6 | Auto-merge | done |
| 7 | Viewed-file sync with GitHub | done |
| 8 | Stacked PRs | done |
| 9 | Moved-code detection | done |
| 10 | Agent interface: MCP server and walkthrough proposals | done |
| 11 | Media from CI and transcripts | done |
| 12 | Self-hosting: Docker image, backups, health checks | done |

## 1. GitHub authentication

- Sign in with GitHub (OAuth web flow, works with a GitHub App's user-to-server
  tokens or an OAuth App). Unbottle actions on GitHub are performed as the signed-in user.
- Sessions are stored server-side; the cookie holds only a random ID. User tokens
  are encrypted at rest. Expiring GitHub App tokens are refreshed automatically.
- Background work (fetching, webhooks, imports) uses a GitHub App installation
  token, or a configured service token.
- CLI and agents sign in with `unbottle auth login` (browser hand-off to a loopback
  port) or a personal Unbottle API token created in the UI for CI.
- Cookie-authenticated writes are protected against CSRF.
- With no OAuth configured, Unbottle runs in single-user dev mode bound to loopback.

## 2. Per-user access control

- Users only see repos and PRs they can read on GitHub; writes require the
  matching GitHub permission (GitHub enforces it, Unbottle surfaces the error).

## 3. PR metadata

- Request and remove reviewers (users and teams), assignees and labels, in Unbottle
  and the CLI, synced both ways with GitHub.
- Convert between draft and ready for review. Change the base branch.

## 4. Inbox

- Home page groups PRs: review requested from me, my PRs (with what they're
  waiting on), recently updated, and PRs I've reviewed that changed since.

## 5. Full comment sync and suggested changes

- Edits and deletions on GitHub flow into Unbottle; edits in Unbottle flow to GitHub.
- Reviewers can write ```suggestion blocks; the author can apply one or several
  as a single commit from Unbottle.

## 6. Auto-merge

- Enable or disable auto-merge with a chosen method; show its state.

## 7. Viewed-file sync

- Marking all hunks of a file viewed marks the file viewed on GitHub and vice versa.

## 8. Stacked PRs

- A PR whose base is another PR's branch is shown as part of a stack, with
  navigation, per-layer diffs, and a warning when a lower layer changed.

## 9. Moved-code detection

- Blocks of lines moved within the PR are detected and shown as moves, not as
  unrelated deletions and additions.
- A move is a run of 3+ deleted lines that reappears as added lines elsewhere (another
  file or the same file), compared ignoring surrounding whitespace and blank lines.
  Blocks that are at least 80% the same still count and are flagged as edited; exact
  and reindented moves are flagged as such. Generated files are skipped.
- The diff manifest lists each hunk's moves (`moves`: id, direction, line range,
  counterpart path, line and hunk); `/hunks` marks moved lines with `m`.
- The diff view styles moved lines in purple with a `»`/`«` gutter marker and a
  "Moved to/from path:line" link to the other side. "Dim moved code" (on by default)
  fades exact moves. Agent context lists moves once and omits the deleted side of
  exact moves.

## 10. Agent interface

- An MCP server exposes PR context, comments, reviews, walkthrough editing and
  media upload, using the same service layer and auth as the REST API.
- Agents can propose a walkthrough; the author accepts or edits it.

## 11. Media from CI and transcripts

- CI uploads recordings and screenshots with an API token (`unbottle media add` or
  a plain `curl`), tied to a commit.
- Videos get a transcript when a speech-to-text command is configured; transcripts
  are searchable and included in agent context.
- Uploads can be grouped (one group per CI run) and two images can be combined into
  a before/after comparison. See [ci-media.md](ci-media.md).

## 12. Self-hosting

- Single Docker image (server, web, CLI, ffmpeg, git) plus compose file with
  MinIO; health and readiness endpoints; SQLite backups with Litestream; a
  documented GitHub App manifest for one-click App creation.
  See [self-hosting.md](self-hosting.md).
