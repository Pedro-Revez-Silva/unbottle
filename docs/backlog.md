# Unbottle backlog

This is the current implementation and trial-validation backlog. Feature scope
lives in [trial-goals.md](trial-goals.md); available automated coverage lives in
[testing.md](testing.md). Priorities express a suggested order, not a release date.

## Product phases

1. **Review experience:** the current PR review application, including durable
   discussions and attachments. Built, with live manual acceptance outstanding.
2. **Git repository platform:** repository administration, code/history browsing,
   authenticated Git hosting, protected writes and native merges. GitHub remains
   an optional publishing and community integration. The first hosting milestone is implemented;
   the first milestone below is not yet a claim of GitHub feature parity.
3. **Continuous centralized versioning:** workspaces, stable logical changes,
   immutable revisions, concurrent agents and promotion of validated candidates.
   The workflow is defined in [architecture.md](architecture.md#phase-three-continuous-centralized-versioning);
   the opt-in Continuous Lab is its first bounded implementation. Production
   distributed storage, general build/test runners and agent-specific identity
   scopes remain open.

### Phase-three first POC: continuous agent work

The experimental Continuous Lab is separate from ordinary Git history and
disabled by default. Its first pass includes private immutable saves, explicit
checkpoint sharing, idempotent atomic file batches, declared dependencies,
chronological development integration and retained same-file conflicts. Agents
resolve a conflict explicitly against the current shared version; later private
edits do not change a published checkpoint or a frozen release candidate.

The browser and CLI cover editing and source-control operations, with a managed
working-directory client for ordinary agent file tools. Versioned, server-run
declarative rules gate admin release promotion. These rules are not arbitrary
compilation/tests, external CI attestations or proof of program correctness.
See [the POC guide](continuous-lab.md) for exact limits, operations and backup
requirements. Serious multi-agent trial acceptance remains separate from
automated synthetic tests.

### Phase-three first Git slice: changes

[Changes](changes.md), behind `UNBOTTLE_CHANGES`, let agents create, read,
edit and land changes on hosted repositories through REST and MCP without a
clone, with a merge and overlap status on every save and one serial land queue
per branch. Known defects in PR refresh: a refresh that pauses after reading Git can still
record its older head after a push recorded a newer one; and a PR that lost its
revision row before refresh became atomic keeps the gap, since its refs match.
Known defect: with the deployed Litestream 0.5.2, SQLite's write-ahead log kept
growing under sustained writes (about 550 MB a minute in the
[measurement](changes.md#load-measurements)); 0.5.18 bounded it but slowed saves.
Next: an incremental feed for the changes index (a per-repository change
sequence and status invalidation in the engine, so a view receives only the
changes and states that moved instead of the whole index on every refresh),
review of a change (so protected branches can take lands), a CLI and managed
checkout, clean-up of old change objects, private changes and secret files.

### Phase-two first milestone: repository work without GitHub

Implemented with synthetic integration and browser coverage; live deployment
acceptance is tracked separately:

- Browse repository directories, bounded file contents and paginated history at
  an immutable revision, for both existing GitHub mirrors and hosted repositories.
- Clone, fetch and push hosted repositories through authenticated Git smart HTTP
  using tenant-bound, revocable Unbottle API tokens.
- Administer native repository metadata, default branch and branches, with
  expected-revision checks and audited protection policy.
- Create a native PR, review it as another authorized member, and merge its exact
  reviewed head under the target's policy without a GitHub account.
- Offer responsive repository screens and the same server-side boundaries for
  browser and agent operations.

Acceptance: a real Git client pushes to a synthetic WorkOS user's native repo;
another member reviews a PR; a protected native merge lands code visible to a
fresh clone. Verify tenant isolation, read-only and revoked actors, stale refs,
multi-ref push protection, bundle-import protection and existing GH flows.
Repository read APIs must not execute revision expressions, follow symlinks on
the host, render active file contents or leak another repository's cached data.
Freeze revisions for browsing, review and merge; no unreviewed head may replace
the head whose evidence authorized the merge.

### Phase-two slice: workspace-readable repositories with published branches

Implemented on the server only, off by default (`UNBOTTLE_REPO_VISIBILITY`), with
synthetic Go coverage: an administrator makes a hosted repository readable by its
workspace; members without a grant read and clone only explicitly published
branches, each at the commit someone published, served from a separate published
object store, and every other branch, commit, PR and setting answers as if it did
not exist. See
[repository permissions](repository-permissions.md#workspace-readable-repositories-and-published-branches).

Not built yet, in a suggested order: a web UI for visibility and publishing;
optional automatic following of a published branch; PR
visibility for readers without a grant; published
tags; copying published branches to GitHub; repository deletion, which must also
remove the published store.

### Review of a change: revisions a future garbage collector must keep

A change's review keeps each captured revision reachable with a pin
(`refs/unbottle/pr/<id>/<sha>`, written after the capture commits) and the
current one also with its review ref. If writing a pin fails after a capture
committed, that revision is reachable only through the review ref, and once the
review ends, through nothing. Unbottle runs no garbage collection today, so the
revision stays; a future collector must treat every revision recorded in
`revisions` for a pull request with a `change_id` as a root (or repair the pins
first), or the review's history of that revision would stop rendering.

### Busy database: lands and reviewed-PR merges

Creates, saves and syncs answer a busy database with a retryable `503 busy`
(see [changes](changes.md#rest)). The next step: lands and reviewed-PR merges
answer busy retryably too, with guidance for each answer a land can give. That
guidance can't be written correctly until the land under a busy database is
fixed. Three rounds of review of an earlier attempt each found a real case
(`archive/busy-database-all-routes`, reviews in its history). Start from this
list:
- **After the branch moved.** If recording a land fails and recovery then meets
  a busy database, the land answers a generic `500` although the branch moved
  (`finishLand`, then `recoverAfterMove` in
  `server/internal/api/changes_land.go`). Reproduce: make the `land-commit`
  stage hook fail the recording, take SQLite's write lock from a second
  connection right after the rollback, and hold it past the 5-second wait. A
  same-head land sent while the lock is still held also answers a generic
  `500`, from `resolveLanding`. After unlock, it records the original commit
  once. (An earlier attempt mapped that second answer to `busy`.)
- **After a busy database fails a land before the move.** The land answers a
  generic `500` and can leave its `landing` intent committed, so saves and syncs
  answer `409 landing` until it is landed again or the server restarts.
  Reproduce: hold the repository's ref lock until the change's `landing` column
  is set, take SQLite's write lock, release the ref lock, and hold SQLite past
  both 5-second waits (`finishLand`'s transaction and `clearLanding`). Retrying
  `clearLanding` only widens the window; settle the intent under the land queue
  instead.
- **An unknown outcome confirmed against a different head.** After a `500`
  before the move, another writer can save and land a different head. A read
  of the change then shows `landed`, but not at the requested `expectedHead`.
  Confirmation must compare the landed head with the requested one.
- **`target_moving` on a pinned merge.** A reviewed-PR merge can answer `409
  target_moving` with no retry delay. The identical merge, with the same
  `expectedHeadSha`, lands once the target stops moving.
- **`review_changed` means different things.** For a direct land it can be
  landed again at the same head after reading the review that opened. For a
  pinned PR merge it is refused while the review is closed or at another
  revision.
- **An unpinned merge body sent again.** A merge without `expectedHeadSha`
  answered `busy` (a full land queue) can, when sent again after a new save and
  review update, land a newer revision than the one the caller saw.
- **Answers the earlier guidance missed:** `413 too_large`, `409
  read_only_mirror`, `401`, and `503 unavailable` from the writer re-check, with
  no `retryAfter`.

### Busy database: creates have no idempotency key

A create answers `busy` only for a busy database met before its commit, when
nothing was created. A failure after the commit (reading the new change back)
answers `500`. Sending the create again could then make a second change,
because a create has no idempotency key. Give create an idempotency key, as
saves and syncs have. A failure after its commit can then be retried safely,
and every create answer can say so.

### Busy database: check reports, line comments and review submission

Reporting a check, posting a PR comment (REST and `add_comment`) and submitting
a review (REST and `submit_review`) still answer a busy database with a `500`.
The same `503 busy` answer was built and tested for them in commit `2e93308`
(branch `archive/busy-database-all-routes`): `retryable` on their routes, and a
test holding the write lock while each is sent over REST. Its MCP test covered
`report_check` and `add_comment`; `submit_review` was mapped but tested only
over REST. Today MCP `add_comment` and `submit_review` return the SDK's ordinary
tool error, and REST answers `500`.
It was left out so that this change makes promises only about creates, saves
and syncs. A review found one conditional case: a busy error on the read after
the comment or review commits would make a retry post it twice. That case was
seen only by injecting the error.

### Busy database: a membership check that has to be refreshed

A save by a member whose last WorkOS check is older than the identity lease
refreshes it first. If SQLite is too busy to record the refresh,
`applyMembership` in `server/internal/auth/tenancy.go` logs it and falls back to
the stored row. The save's own transaction then sees the expired check and
answers `401 signed_out`. The CLI drops its journaled save as refused. To
reproduce (WorkOS fixture):
- move the identity clock past the lease;
- hold SQLite's write lock while the save authenticates;
- release it at the save's first change-store stage (`objects-written`).

The save answers `401 signed_out`; the same request sent again answers `201`.
Passing the busy error up from the refresh is not the fix: every route shares
that check, and doing so broke Git discovery, sign-in, workspace switching, a
land's last access check and a GitHub comment in the outbox. Instead, record
WorkOS's fresh confirmation inside the save's own transaction, which already
holds the lock.

### CLI: a journaled write the server accepted, whose directory update then failed, is reported as refused

`replayWrite` in `cli/cmd/unbottle/change.go` sends a journaled save or sync
again and calls any error with a status below 500 a refusal. That includes an
error from updating the directory after the server accepted the write. To
reproduce:
- let a clean sync meet a busy server through all its attempts, so it exits
  75 with the sync in the journal;
- run the next command, whose start-up sends the journaled sync; the server
  takes it;
- refuse the tree read that follows with `403`.

The command exits 1 with "a sync journaled at … was refused when sent again,
so nothing from it was applied: the sync was accepted as 053d9e61eb26 but the
directory isn't updated yet; the next command finishes it: read permission was
revoked", and its JSON is only `{"error":"read permission was revoked",
"reason":"forbidden","status":403}`. The head did move and one sync was
recorded. The journal is kept, so the next command sends it with the same key
and the server answers it as a replay: nothing is applied twice. The code is the
same on `main`, where a busy save or sync answers `500` and is journaled the
same way. The fix: report a failure after the server accepted the write as
accepted (its head, and that the next command finishes updating the
directory), never as refused, and exit 3 with `replayed` and the head in the
JSON. Test it with a `403` on the tree read after a journaled sync is sent: one
sync on the server, no refusal, exit 3, and the next command finishes it with
the same key. Found by the review of `fix/busy-database-answers` on 2026-11-22.

### CLI: a replayed sync's text does not say whether it synced

When a `sync`'s start-up sends a waiting sync and reports `replayed_instead`,
the text says "the change is now <head>" whether or not that sync moved the
head. Only the JSON's `replayedSync.synced` tells them apart. The text should
say which it was.

### Review submission: pending comments keep their old positions

A reviewer writes a pending line comment on revision A (say `a.go`, line 20,
right side; it is stored with `commit_sha` A). The pull request then moves to
revision B, for example a push or an updated change review that inserts a line
above that code. The reviewer submits the review on B. `submitReviewFor` in
`server/internal/api/reviews.go` publishes every pending comment of the
reviewer with `commit_sha` set to B (`UPDATE comments SET pending=0,
commit_sha=?`) and the line, side and path written on A unchanged. For a
GitHub-linked pull request, the review payload it builds (`reviewPayload` with
`Commit: p.HeadSHA` and each comment's `Path`, `Line` and `Side`) does the same.
So the comment is published at B line 20, one line above the code it was
written on. A pending comment must keep the revision it was written on, be
moved to its line on B, or be refused with the reviewer told, rather than be
republished at the old position against the new revision. Line comments saved
at once already state their head (`expectedHeadSha`) and are refused when the
pull request moved.

### Review page: a failed PR refresh discards the verdict draft

A reviewer fills in a review summary and picks Approve on revision A. The pull
request moves to B, the reviewer submits, and the server refuses the stale verdict
with `head_changed`. If the refetch of the PR details that follows fails, the page
shows its error screen and unmounts `ReviewBar` in `web/src/components/ReviewBar.tsx`,
which owns the draft and its revision binding. After "Try again" succeeds, the
review opens blank with Comment selected. Pending comments are not lost: the
server refuses before publishing them. `main` behaves the same way (found in
review on 2026-11-22). Every read of the PR's details that can fail reaches the
same path; the triggers on `main` are the refusal of a stale verdict, the page's
explicit Refresh, the land dialog's "Check again" (it refreshes the PR's details
and its status) and any live `pr` event. The recovery controls the review bar and
the merge dialogs add read the status only, so they don't reach it. Moving the
draft and its revision binding above the error screen fixes every trigger at
once; it is part of the next entry.

### Review page: keep a loaded review through a transient failure, safely

Any failed read of a pull request's details replaces the review page with its
error screen, which drops open dialogs and the verdict draft (previous entry).
Keeping a loaded review on screen through a failure that is only transient is
the fix, but it is safe only when the page can tell a transient failure from one
about access, and when every read path that learns of a revoked grant tells the
page. Both need the server, so pick these up as one design:

- Typed reasons on every route for failures about access: `permission` in
  `server/internal/api/access.go` answers `503 can't verify your access …` when
  GitHub is unreachable and the stored grant is older than the access lease; the
  session middleware computes `identity_unverified` but sends it only on
  `/api/me`; a non-rate-limit `403` from GitHub's repository permission lookup is
  returned untyped and serialized as a generic `500`.
- A user-targeted `access` event whenever a read on any path finds that a grant
  the viewer could read is now denied, so the page resets and drops the review
  even when the denial was learnt by a read other than the details.

The sequences found in review on 2026-11-22 that the design must handle:

1. A refused GitHub merge or auto-merge (`409 head_changed`) followed by a failed
   refetch of the PR details loses the verdict draft the same way as a refused
   verdict, if the refusal refreshes the details.
2. A details refetch answered by Unbottle's `503 can't verify your access` must
   remove the review, so a page that keeps itself on 503 needs the typed reason.
   Separately, with running checks, remove the viewer's GitHub permission, keep
   the workspace session valid and wait for the five-minute permission cache to
   expire: the next 15-second status poll, or a read of a hunk not yet loaded,
   answers `404` and deletes the cached grant, but no `access` event is
   published and the rendered review stays on screen. `main` behaves this way.
3. After a refusal (403, or a 503 about access) has removed the review, a later
   attempt answered by a gateway 502, a 504 or no answer at all must not bring
   the cached review back; nor may the single automatic retry turn a 503 or 404
   refusal into a 504 or a network error that keeps the review mounted. Only a
   later successful details read may show the review again.

A diff revision that is simply missing is a different `404` and should keep
showing a comparison error.

### Review bar: a failed later status read is silent when the cached status matches

Found in review on 2026-11-22; `main` behaves the same way. On a GitHub pull
request, load a status for head A with a running check and a merge conflict.
Resolve the conflict by advancing the base while the pull request's head stays
A. Let the next status poll and its retry fail while the details and the diff of
A stay readable. The merge dialog keeps the cached conflict and a disabled Merge,
and nothing says the status read failed or offers a retry: the review bar's
status alert shows only when there is no status at all, and the merge dialogs'
mismatch note only when the status is for another head. In a case that was
mergeable before, the action stays available on that cached status. Show a failed
status refresh with a status-only retry even when the cached status is for the
head on screen, and mark the blockers shown as coming from the last status read
that succeeded while it is retried.

### GitHub-only head movement on merge and auto-merge

When a pull request's head moves only on GitHub (a push Unbottle hasn't seen yet),
a merge or an auto-merge request pinned to the head on screen is refused by
GitHub, and Unbottle answers a generic `409` (merge) or `422` (auto-merge) instead
of `head_changed`, so the page doesn't refresh and ask for the new head until the
PR is refreshed. Nothing unseen can be merged through it: GitHub checks the pinned
head. Distinguish that refusal by the provider's head and carry it through the
same refresh flow as `head_changed`.

### Phase-two slice: public repositories

Implemented, off by default (`UNBOTTLE_PUBLIC_REPOS`, effective only with
`UNBOTTLE_REPO_VISIBILITY`), with synthetic Go coverage and browser tests: an
administrator can set a workspace-readable repository to `public`, and anyone outside
its workspace, with or without an account, reads its published branches through
`/api/public/repos/{id}`, on the public pages at `/public/repos/{id}`, and clones them
over `/git/{id}.git` without credentials.
See [repository permissions](repository-permissions.md#public-repositories).

Public pages: a refs answer that still fails after its retry (for example `503` while
the tree loads) leaves the branch selector with only the default revision and no Try
again, and a `file` or `path` search value made only of digits reaches the toolbar as a
number and breaks Code; both behave the same on members' Code and History pages on `main`.
Accepted limit: the public address on a member's page (Access and the header link) is
read when the page loads, so after a deployment turns public repositories off, or while
the live event stream is lost, it stays shown until the page is reloaded; the address
then leads to the not-found page and exposes nothing. Recovering a lost stream is a separate
design, not part of public pages.

Not built yet: a listing, search or other discovery of public
repositories (a reader needs the ID); following a public repository or its
branches; anonymous rate limiting in the server (per-address limits are the
reverse proxy's job; the server only caps concurrency, 16 REST reads and 4 Git
requests); and CORS for browsers on other origins.

Existing callers of `gitx.Mirror.HasCommit` (`media.go`, `prs.go`, `inbound.go`,
`diff.go`, `repo_admin.go`) treat any Git failure as "not a commit" and fail
closed (a refetch, a 404 or a refused write); publication uses `CommitPresent`,
which tells an absent commit from a failure.

Subsequent phase-two scope includes external code publication and divergence
handling, repository metadata and stars/community integration, and a defined
issues/project-management scope. GitHub mirrors are not writable native copies
merely because the server now hosts other repositories.

## P0: tenant security before company testing

Internal testing with company data requires WorkOS identity and organization
membership and server-enforced repository permissions within each tenant. GitHub
linking is required for inherited permissions; native grants work without it. Organization membership alone must not grant
access to a repository. The layer is implemented with synthetic isolation and
revocation regressions; the earlier GitHub-only demo is not evidence of this boundary.

Acceptance must cover two tenants and users with different repository rights,
including guessed object IDs through REST, MCP, media, live events, and sync
controls. Verify account linking, session and API token revocation, missed
membership webhooks, authorization expiry during outages and after restart,
and queued actions whose actor loses access before delivery. Existing data
needs explicit operator assignment, never automatic ownership on first login.

Complete a real WorkOS staging flow and a two-user GitHub pilot before enabling
company data. Synthetic tests must remain clearly identified as synthetic.
See the [security contract](architecture.md#identity-tenants-and-repository-authorization).

## P0: Unbottle owns review work

The durable-review implementation is available with synthetic integration and
browser coverage. A live GitHub pilot remains required. The platform direction
and durable save contract are in [architecture.md](architecture.md).

Review actions commit locally together with durable outgoing work, then
synchronize to GitHub outside the saving request: comments and replies,
submitted reviews with their draft comments, edits, deletion, resolution, viewed
state, and PR text and review metadata. The queue preserves the actor and
reviewed revision. Pending, delivered, and blocked synchronization are exposed
separately from whether the local action was saved. Work on unpublished linked
PRs is held until publication. Repository discovery and known-PR reconciliation
recover missed webhook updates.

Automated acceptance covers reviewing a PR while the server's GitHub connection
returns errors; reload; restart Unbottle while GitHub remains unavailable; and
continue with the existing session and previously verified access. Recover
GitHub and observe automatic catch-up without duplicate comments or reviews.
The suite also covers ambiguous success, ordering, rate limits, permanent
failures, permission revocation, and incoming changes racing pending local work.
The access grace bound and remaining live-only code-changing operations are
documented in the README and self-hosting guide.

Remaining acceptance: run these scenarios against a disposable live GitHub App
installation with two users, validate placement-error responses and rate-limit
headers, and complete the live-provider restore acceptance. Add browser coverage specifically for
the stored-access notice. Legacy markerless failures require explicit inspection;
older local reviews lack immutable submission snapshots for automatic replay.

## Baseline now available

- [x] Go tests/builds and production frontend/browser checks configured in CI.
- [x] Isolated Chromium tests for authentication, PR creation/import, walkthrough
  edits, viewed state, pending reviews, suggestion commits, image upload and diagrams.
- [x] Replace stale README gaps with current limits and distinguish implemented
  features from completed trial acceptance.

Hosted verification is recorded against each published `main` commit in GitHub
Actions. Keep the run as evidence; configure required checks separately if desired.

## P1: finish trial validation

### Broader browser coverage

The polish pass now covers API token creation/revocation, PR metadata edits,
comment edit/delete/reply/resolution, auto-merge, stack navigation, comparisons
against earlier pushes, proposal preview/accept/dismiss, video chapters,
comparison sliders, recording lifecycle, and the remaining loading/error screens.
The combined suite has 76 browser tests, including nine mobile/foldable
regressions and four repository-platform scenarios. A 32-viewport screenshot pass and a focused WebKit engine pass add
emulated mobile coverage; WebKit is not yet a separate required CI job.
See [testing.md](testing.md) for the simulated-provider boundaries. Still add
real-device recording/capture coverage, Firefox and real Safari checks,
automated transcript search with a transcription fixture,
and live branch-update/protected-branch acceptance.

Acceptance: each added flow asserts the rendered result and persisted/server-side
effect, including permissions and meaningful failure states. Add focused narrow
viewport and keyboard scenarios. Covering these paths does not require tests that
repeat the Go parser's unit assertions.

### Live GitHub pilot

Use a disposable real repository with two users and an OAuth App for basic proxy
mode; separately test the optional GitHub App installation/bot mode.
Verify sign-in/token refresh, private repository access and denied access,
webhook delivery, comment/review synchronization, suggestion commits, protected
branch behavior and head-pinned merging.

Acceptance: record the App permissions, tested roles, commits and observed
outcomes. Confirm both directions of sync and a push arriving during a review.
Keep synthetic-fake results distinct from live GitHub evidence.

### Repository connection reassignment

OAuth-only background reads use the member who explicitly connected a repository,
with membership and repository access rechecked. If they disconnect or leave,
background reads pause rather than borrowing another member's credentials.
Add an explicit, audited UI for another permitted member to take over that
connection; until then, permitted members can refresh manually. Keep this
separate from repository content permissions and outgoing job authorship.

### Deployment and recovery rehearsal

Implemented: encrypted signed cold backups, isolated fresh-volume restore,
preflight checks, and an automated production-image upgrade/restore rehearsal
with synthetic providers, MinIO and Litestream. Recovery preparation invalidates
restored external-access freshness before startup. Procedures are in
[recovery-operations.md](recovery-operations.md).

Remaining acceptance: run the same checks with the separately configured live
WorkOS project and GitHub App, verify encrypted host/off-host storage, and review
native policy changes since the restore point before opening company access.

### Native repository permissions and bot transport

Implemented: explicit authority switching, member grants, last-admin protection,
workspace-admin recovery, bundle imports, stable local reading state and optional
attributed bot delivery. See [repository-permissions.md](repository-permissions.md).
Audit export and archive-verified retention are implemented; retention stays off
by default. Stable account IDs drive ownership-sensitive UI and reviewer status.

Remaining: live installation-token scoping and bot-copy validation; native
reviewer requests still use GitHub-shaped candidate/metadata fields. Native
clone/fetch/push, protected branches and merges are implemented in the first
hosting milestone above; further repository policies remain phase-two work.

## P2: close scope and reliability gaps

### Secret files inside a change directory

[Secret files](secret-files.md) are pulled next to a change directory, never into
it, because a change directory sends what it contains. Bringing them in needs
every way a file leaves that directory (save, watch, conflict resolution, the
write journal, a checkout nested in another) to keep a secret's bytes out, for
example by holding back any file whose content matches a placed secret.

### Inline GitHub App private key under Compose

`deploy/.env.example` says `UNBOTTLE_GITHUB_APP_PRIVATE_KEY` may hold the key
inline, but `deploy/compose.yml` doesn't pass it, so only the mounted key file
(`UNBOTTLE_GITHUB_APP_PRIVATE_KEY_FILE`) works in the Compose deployment. Pass
it, or change the example to describe the file alone.

### API token scopes

Every API token can do everything its owner can, and any signed-in browser
session can create one (Settings, or `unbottle auth login`, whose sign-in runs in
the browser). So a writer's browser session can create a token that reads the
repository's [secret files](secret-files.md), although the web app itself never
receives a value. Add scopes to tokens, require a fresh sign-in when a scope as
sensitive as secret files is granted, and let agents get least-privilege tokens.
This changes `server/internal/auth` for every token.

### MCP file uploads

The trial scope mentions media uploads over MCP, but the current tools only add
diagrams and chapters; file uploads use REST or the CLI.

Acceptance: decide whether the first pilot needs a dedicated MCP upload tool or
whether documenting REST/CLI as the agent upload path is sufficient. If adding a
tool, reuse the upload service and permissions, define size/transport limits and
test denied access plus commit/group metadata. Avoid accepting arbitrary server
filesystem paths as uploads.

### Failed media jobs

Interrupted work resumes, but failed jobs are marked failed without automatic
retry. Add a deliberate retry/recovery path with useful error states before
expanding the worker architecture.

Acceptance: simulate a transient storage/transcoder failure, recover the job
without duplicating media, and expose the resulting state in the UI and logs.
Keep external transcription command/model setup explicit.

### Performance measurements

A synthetic before/after large-PR pass measured bundle, highlighting, diagrams
and scroll work. Lazy PR loading, batched highlighting, the JavaScript highlighting
engine and lighter default diagram layout are implemented. Repeat measurements
on representative company reviews and devices before setting field targets.

Acceptance: capture initial load, diff navigation and memory use with and without
media, and compare any optimization to the same fixture. Parser benchmarks alone
do not establish browser performance.

### Concurrent PR text edits

`PATCH /api/prs/{id}` refuses a title or description edit made from an older
revision when the client sends `expectedTextRevision`. The web editor sends it.
The CLI and the MCP tools have no PR text edit of their own; MCP's
`request_change_review` asked again rewrites a review PR's text from its change,
which raises the revision. Add the revision to any client that edits PR text, or
an edit made from an older version can replace newer text.

### A title arriving from GitHub over a newer save

A title arriving from GitHub (a pull, a webhook or the CI media lookup, all
through `upsertGitHubPR`; after a PR is created GitHub's copy updates only its
title) is applied without checking whether Unbottle's text moved since GitHub's
copy was read, so a delayed read or delivery can put an older title back over a
newer save. The replacement raises the text revision, so an editor that sends
the revision is told its copy is stale rather than overwriting silently.
Direction: apply an inbound title only when the local text revision is still the
one read before the fetch began, and decide webhooks by GitHub's `updated_at`. Start
from the review's reproduction, `TestReviewDelayedGitHubReadShouldPreserveSavedTitle`
in `local test-reports archive`,
which holds a pull's GitHub answer while a title is saved and mirrored.

### A PR text edit that puts back what it loaded is not mirrored

`PATCH /api/prs/{id}` queues the GitHub copy of a title or description only when
the requested value differs from the text the request first loaded. A request
that puts back the value it loaded, over a concurrent change, is stored but not
mirrored, so Unbottle and GitHub disagree until something resends that field
(its next edit, or for the description also a walkthrough outline save, which
resends the PR body) or, for the title, a read from GitHub brings GitHub's title
back. This predates the text revision.

### Go test duration

The `server/internal/api` package's race run (`go test -race ./server/internal/api/`
from the repository root) took 485 s on `6098eef` on a 24-thread workstation at
load average 12 to 16, and on a busier machine it twice reached `go test`'s
ten-minute default per package (600 s, no test failing); the whole Go job took
9 min 32 s on GitHub, and 11 min 24 s to 16 min 52 s in three runs on
22 November. `deploy/ci/go-test.sh` now runs the package as partitions of its tests
in name order: on GitHub as four jobs of one partition each beside a job for the
other packages with vet and build, and in the local build as up to eight
partitions at once. In branch runs 45028847951 and 45029470422 the Go jobs took
3 min 7 s to 5 min 51 s, each `api` job spending 66 to 104 s downloading modules
and building and listing its race test binary before its partition started. On
the 24-thread workstation at load average 14 to 28, the package's 229 tests took
707 s in one process and 158 s as four partitions at once, and the whole local
build took 420 s with eight. No test dominates: the slowest, `TestChangeSizeIsMeasuredAsSent`,
`TestChangeConcurrentAgents` and `TestOAuthProxyRegressionBackgroundDenials`, took
19 to 21 s, and the median 2.6 s. The longest Go job was an `api` partition in
the first run (4 min 59 s) and the other packages' in the second (5 min 51 s, with
`cli/cmd/unbottle` taking 139 s). The 20-minute limit in `deploy/ci/go-test.sh` is
headroom, not the fix.

### Go tests that still depend on time

Found while making the Go tests wait for events instead of sleeping (22 November;
`fix/load-sensitive-go-tests`). Each needs the same treatment: wait for the event,
or a hook that reports it.

- `TestChangeEventsOnlyReachReaders` waits 2 s for a reader's first change event,
  then counts the change events heard for 1 s after a land. A reader paused for more
  than 2 s after connecting fails it; a duplicate event delivered after the second is
  not counted, so the test passes with it (reproduced by the independent reviewer in
  rounds 3 to 5). No failure in 20 race runs under CPU pressure at load average about
  40. Count what each stream hears before a sentinel event instead, as the stream
  tests in `server/internal/api/waits_test.go` do.
- `TestRecoveredReviewLandPublishesOnce` counts PR events for 1 s after a recovered
  land: a duplicate delivered just after the second passes (same reviewer rounds; no
  failure in 20 race runs under pressure). Same fix.
- `TestChangeConcurrentSavesSeeEachOthersOverlap` holds the database's write lock
  (`BEGIN IMMEDIATE`) for a fixed second so two saves contend; a save suspended until
  the hold ends makes the saves sequential, and the test still passes (reviewer,
  rounds 4 and 5). It needs a signal that a request is waiting on the write lock.
- `TestSecretFileMetadataRechecksTheGrantInItsTransaction` waits a fixed 300 ms for
  two reads to queue behind a held write transaction; reads delayed past it see the
  revoked grant on their first check and return the expected 404 without exercising
  the recheck in the transaction (reviewer, rounds 3 to 5). Same signal needed.
- `TestChangeConcurrentAgents` failed once in the pre-merge gate on 22 November at
  load average about 18 to 40 with
  `changes_concurrency_test.go:90: agent agents/a200/out.txt: 500 save: 500 {"error":"internal error"}`
  after 57 s, and passed on the rerun; it is being changed on another branch.
- `TestPublicLookupHasItsOwnShortBudget` pins the 500 ms default, sets the budget to
  20 s and checks each lookup has 10 to 20 s left when its hook runs. It still
  measures the time left at the hook, so a wrong budget can pass: with the lookup
  timeout changed to the setting plus 500 ms, a 700 ms pause before the hook
  brings the time left back inside the window; and a lookup that ignores the
  setting with a literal 20 s passes because it matches the test's own value
  (reviewer, round 6). Check the budget against a time recorded before the lookup's
  context is created, and run it with two different settings.
- `TestPublishedRecoveryLeavesGitSlotsFree` failed once in another worker's full run
  under load on 22 November and passed when run alone; that run's failure text was
  not kept.
- The CLI's runtime tests choose a free port and then start a server on it, so
  `TestChangeCLISyncAfterABusyExitReportsTheReplayAndIgnoresItsTake` failed once with
  "bind: address already in use" when another process took the port in between
  (another worker's suite run, 22 November), and `TestChangeCLIRoundTripEqualsGit`
  failed the same way once and passed on the rerun. The Go tests that do this need the
  kernel-held port reservation the browser tests now use, or a server that binds an
  ephemeral port and reports it.

### Browser test duration

The "Frontend build and browser tests" job on GitHub went from 6 min 38 s on
`0d6280f` (88 tests) to 14 min 52 s on `dd1055e` (113 tests), whose first attempt
was cancelled at the job's old 15-minute limit with 99 tests finished; one of them,
`reading.spec.ts:282`, failed there in 22.9 s and passed on the rerun in 7.9 s. In
the passing run, setup took 65 s, the end-to-end step spent 59 s before its first
test (type check and the frontend and Go builds in `e2e/global-setup.ts`), and the
tests took 12 min 37 s on the two workers `web/playwright.config.ts` sets. The
slowest tests were the visible-to-hidden refresh test (50 s), the live changes view
(47 s), the hosted repository flow on desktop (44 s) and on phone (36 s), the
1,000-change scale test (35 s) and the lab autosave, continuous lab and lab
integration tests (32 to 33 s); `changes.spec.ts` alone took 275 s of test time and
`lab.spec.ts` 231 s.

The suite now runs as three Playwright shards, each a job with its own setup and
builds, and the browser jobs keep a Go build cache of their own instead of the one
the backup and restore job saved under the same key. With that cache warm, the time
before the first test fell from 59 s to 8 to 9 s. In branch run 45025147952 the
three shards took 6 min 36 s, 3 min 36 s and 2 min 53 s, so the browser tests took
6 min 36 s of wall time instead of 14 min 52 s; two shards took 9 min 8 s and
3 min 45 s in run 45023147734. With the cache cold, as on the first run on `main`
after this change and whenever the key changes or the cache is evicted, two shards
took 10 min 16 s and 5 min 23 s in run 45021879360, 77 to 81 s of each before the
first test. Playwright splits shards by test count in file order, so
`changes.spec.ts` and `lab.spec.ts` share shard 1, which sets the wall time. The
"Go tests and build" job took 11 to 17 minutes in those three runs; with the Go
tests partitioned, shard 1 sets the workflow's wall time again (6 min 20 s and
6 min 29 s in runs 45028847951 and 45029470422). The 30-minute limit in
`.github/workflows/ci.yml` is headroom, not the fix: make the slow tests faster or
balance the shards.

### Visibility screens

Non-blocking findings left from the visibility screens (decision of 2026-11-22):

- A member without a grant can see a "Public" badge on a repository whose public level is
  not in effect, because the published-view response does not carry the level in effect.
- The browser test for a reopened publish dialog delays the earlier opening's preview
  request but doesn't make its late answer carry the older commit, so it shows the
  reopened dialog's own answer rather than an older one being discarded; the separate
  query key per opening and the abort signal are what discard it.

### Browser test ports

Left from the browser test port reservation (decision of 2026-11-22; the allocator was
accepted on eight paired whole-suite runs with no collision):

- In `web/unit/ports.test.ts`, the five-process race and the different-ephemeral-readings
  test hold their locks for a fixed 1.5 s, assuming every child starts allocating before
  its peers exit; a child whose start is stalled longer than that can legally reuse a port
  a finished peer released, and the uniqueness assertion fails. Low likelihood in ordinary
  runs, higher under heavy load. A barrier (each child waits until all have allocated)
  would make it exact.
- The test that checks a server keeps its lock after its worker is killed uses a child
  that holds the lock for a fixed 2 s; a parent stalled for about that long checks after
  the child has exited and the port is correctly free again, failing the test. Same
  likelihood, same remedy (the child holds until told to exit).
- Each port unit-test run reserves one of five 2000-port slots in 10000-19999 before
  checking that its blocks fit there. If unrelated programs listen inside the chosen slot
  at points that leave no contiguous 800 ports for the descriptor-limit test, the run fails
  with "no free block for the test" after about 30 seconds even when other slots are
  empty; with such a layout a run picks that slot one time in five. Practically never on a
  CI runner, where nothing listens in that range; possible but uncommon on a shared
  development machine. It affects only the port unit tests, never a browser suite. Fix:
  when a block doesn't fit, take another slot and keep the first one reserved.

## P3: evaluate after the pilot

- Optional external permission providers beyond GitHub inheritance and native grants.
- Complete phase-two repository management and outward code mirrors beyond the
  first hosting milestone; add SSH, Git LFS, native checks/CI, code-owner and
  signed-commit policies, source-storage quotas and maintenance, and a defined
  GitHub social/project integration scope.
- Additional versioning backends once one is selected: preserve review identity
  and history through migration and define capabilities around that backend's
  revision and change model. See [platform stages](architecture.md#stages-toward-an-independent-platform).

- Merge-queue integration: establish which GitHub queue workflows the pilot needs,
  then specify queue entry, status and failure behavior.
- HLS/adaptive streaming: measure recording lengths and playback problems before
  adding another processing and storage format.
- Go module namespace: the source still uses `github.com/Pedro-Revez-Silva/unbottle` while
  the private remote is personal. Revisit before publishing/importing the module;
  the module identifier does not determine repository ownership or visibility.
