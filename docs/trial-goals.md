# Trial-phase goals

Feature scope for using Unbottle as a PR interface during a trial.
“Implemented” means the feature exists in the code. Acceptance additionally needs
the relevant Go integration tests against `ghfake`, browser coverage where there
is UI, and a live GitHub/deployment pilot. The current browser baseline is listed
in [testing.md](testing.md); remaining acceptance work is in [backlog.md](backlog.md).

| # | Goal | Status |
|---|---|---|
| 1 | WorkOS identity and GitHub account linking | implemented; real provider pilot pending |
| 2 | Tenant isolation and per-user repository authorization | implemented; real provider pilot pending |
| 3 | PR metadata: reviewers, assignees, labels, draft | implemented |
| 4 | Inbox | implemented |
| 5 | Full comment sync and suggested changes | implemented |
| 6 | Auto-merge | implemented |
| 7 | Viewed-file sync with GitHub | implemented |
| 8 | Stacked PRs | implemented |
| 9 | Moved-code detection | implemented |
| 10 | Agent interface: MCP server and walkthrough proposals | implemented; MCP file upload pending |
| 11 | Media from CI and transcripts | implemented |
| 12 | Self-hosting: Docker image, backups, health checks | implemented |
| 13 | Durable reviews and GitHub outage recovery | implemented; live GitHub pilot pending |

## 1. WorkOS identity and GitHub account linking

- Hosted users sign in with WorkOS AuthKit, in an explicitly approved
  organization. Accounts can exist without GitHub. Linking GitHub is a separate
  authenticated operation using the verified numeric GitHub identity.
- Email addresses and mutable GitHub logins never automatically merge accounts.
- The default GitHub transport uses the originating linked user. Repository admins
  may choose attributed bot copies, which never cast GitHub approval verdicts.
- Sessions are stored server-side; the cookie holds only a random ID. User tokens
  are encrypted at rest. Expiring GitHub App tokens are refreshed automatically.
- Background reads use a configured GitHub App/service account, or the member who
  explicitly connected the repository in OAuth-only mode, with access rechecked.
- CLI and agents use `unbottle auth login` (browser hand-off to a loopback
  port) or a tenant-bound, expiring API token created in the UI for CI.
- Cookie-authenticated writes require CSRF protection. OAuth state is bound to
  the initiating browser and consumed once; WorkOS uses PKCE.
- Development mode is a separate loopback-only mode. Missing WorkOS settings
  must never downgrade a hosted deployment to development access.

## 2. Tenant isolation and per-user repository authorization

- Require active membership, the correct repository tenant, and the user's own
  repository permission. A tenant administrator or service bot grants no
  automatic access to code or discussions.
- Enforce the boundary across REST, CLI, MCP, direct media downloads, live events,
  and background delivery. Pending drafts remain private to their author.
- Persist scoped grants with an explicit outage lease. Definitive denial and
  local revocation override cached access; unknown or expired grants fail closed.
- Existing data remains quarantined until an operator assigns its owner.
- A two-tenant negative test matrix and real WorkOS/GitHub offboarding pilot are
  prerequisites for company testing. See the [security contract](architecture.md#identity-tenants-and-repository-authorization).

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

- Reading state uses stable Unbottle account IDs. Under user transport, marking
  all hunks viewed synchronizes personal GitHub state; bot transport keeps it local.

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

- An MCP server exposes PR context, comments, reviews, walkthrough proposals,
  diagrams and video chapters, using the same service layer and auth as the REST API.
- Recording/image uploads currently use REST or the CLI. MCP file upload is a
  remaining scope item tracked in [backlog.md](backlog.md#mcp-file-uploads).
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

## 13. Durable reviews and GitHub outage recovery

- Unbottle owns the review record. A successful save commits locally, together
  with any required outgoing synchronization work.
- Previously imported code and discussion remain reviewable during a GitHub
  outage, including after an Unbottle restart, subject to the documented access
  revalidation policy.
- Comments, replies, reviews and review metadata synchronize in the background
  as the originating actor or explicitly configured attributed bot. Queued work survives restart; retries preserve
  ordering and avoid duplicate remote records.
- Periodic incoming reconciliation complements webhooks and preserves pending
  local work. Humans and agents can distinguish local durability from remote
  delivery and see blocked synchronization.
- GitHub-backed merges, suggestion commits and branch updates continue to need
  live head and permission checks at this stage.

The longer-term scope is an independent development platform, including
repository hosting and additional versioning backends. See
[architecture.md](architecture.md) for the stages and [backlog.md](backlog.md) for
acceptance work.

Implemented platform foundations now include native repository grants, bundle-fed
hosted repositories, authenticated Git smart HTTP, protected native merges,
attributed bot transport, audit export/retention and encrypted
backup tooling. Their limits and live acceptance gates are documented in
[repository-permissions.md](repository-permissions.md),
[audit-operations.md](audit-operations.md) and [recovery-operations.md](recovery-operations.md).
