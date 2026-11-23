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
(see [changes](changes.md#rest)). Lands and reviewed-PR merges do not. Three
cases are reproduced on `main`:
- **After the branch moved,** a land whose record fails and whose recovery
  meets a busy database answers a generic `500`. So does a same-head land sent
  while the database stays busy.
- **Before the move,** a busy database answers a generic `500` and can leave
  the `landing` intent set, so saves and syncs answer `409 landing` until the
  change is landed again or the server restarts.
- **An unknown outcome** can be confirmed as landed when another writer landed
  a different head of the change.

A second attempt (branch `fix/land-settles-under-busy-database`, unpushed at
`c56cdc5`) went through four reviews. These decisions held and should be kept:
- the land queue for the repository and branch owns the `landing` intent and
  settles it, level-triggered;
- a request never waits for settlement and never repairs an intent;
- what this process has observed about a move is remembered and consulted
  before Git;
- `202` with `"recorded": false` means the branch moved and the record is
  pending;
- `409 change_closed` carries `head`, the head that landed.

The reviews showed these are still unsolved. Each is named with its probe in
`review4_probe_test.go.txt`:
- a same-head retry queued behind a settlement sweep waits for it
  (`TestReview4RetryWaitsForBackgroundSettlement`);
- a retry still queued at shutdown is told nothing landed, although its head
  moved the branch (`TestReview4ShutdownRetryClaimsNothingLanded`);
- an intent found at start-up has no retry after a transient Git failure
  (`TestReview4StartupDropsGitFailureIntent`);
- start-up settlement runs outside what shutdown waits for
  (`TestReview4StartupSettlementWritesAfterDisableReturns`);
- an expired retry timer can detach its replacement, leaving more than one
  pending pass for the branch (traced, no probe);
- a busy read before the move, and a busy read-back after the record is
  written, each answer a generic failure
  (`TestReview4BusyTargetLookupBeforeMoveAnswersInternalError`,
  `TestReview4SuccessfulMoveAnswersGenericFailureWhenReadbackIsBusy`);
- a reviewed PR closed while its merge's record is pending loses its merged
  commit (`TestReview4CloseErasesPendingReviewedMerge`);
- the branch's docs say a recorded reviewed-PR land sent again answers `200`;
  it answers `409 review_changed`
  (`TestReview4ReviewedRetryAfterQueueRecordsIt`).

Each fix opened another case. Design the land's states and transitions on paper
first, then build once. The states are not started, intent set, moved and
recorded. For each, write down what a request, a retry, a sweep, shutdown and
start-up may do. The reproductions, the load runs, the four review reports and
their probe tests are in
`local test-reports archive`.

These cases were always outside that change, and remain open:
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

### Required checks

A required check today proves only that someone with `write` access reported it
passed on that commit: an author's own agent can satisfy it. To make it mean
more:
- restrict who may report a required check, per rule or per check name (for
  example a named account or group, or anyone but the change's owner and the
  PR's author);
- token scopes, so a token can be issued that may report checks but not push,
  or push but not report.

An open page or dialog can show readiness from before a rule edit or a save
until it reads the status again (accepted limit); the server refuses the move
regardless. A protection edit publishes only the `repos` event, as before
required checks existed, so an open PR page learns of a new required check on its
next status read, or on a refused submit, which lists one row per unmet check
and reads the status again. Saves publish no event and the PR status polls only
while a check is running, so: open
the land dialog of a reviewed change whose captured revision passed every
required check, with nothing running; save different content to the change from
another client; the dialog keeps showing the pass and Land, while a fresh status
says the review is outdated and the new head has no result. `main` has the same
gap for a review that becomes outdated. What holds: a Land submitted then is
refused as `review_outdated` (the review is checked before required checks are
evaluated), and the dialog reads the status again.

### Left-side comments on earlier revisions are not placed

A line comment on the old (left) side of an earlier revision is never drawn on a
line: Conversation marks it as written on an earlier version (`placement.reason`
`left_side`). Its left side may be the merge base or an earlier push it was
compared against, and nothing records which, so mapping it would be a guess.
Recording it would take: a `comments.base_sha` column (a migration); the page
sending the shown diff's `from` with a line comment, as it already sends
`expectedHeadSha`; the server checking that `from` is the merge base or a
recorded revision of the PR; and, for comments written through MCP or the CLI, a
default of the revision's recorded merge base. Then left-side comments map the
same way, against those bases.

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
about access, and when the page is told about access it lost. The second is its
own design, [Losing GitHub access while pages are open](#losing-github-access-while-pages-are-open).
The first needs the server:

- Typed reasons on every route for failures about access: `permission` in
  `server/internal/api/access.go` answers `503 can't verify your access …` when
  GitHub is unreachable and the stored grant is older than the access lease; the
  session middleware computes `identity_unverified` but sends it only on
  `/api/me`; a non-rate-limit `403` from GitHub's repository permission lookup is
  returned untyped and serialized as a generic `500`.

The sequences found in review on 2026-11-22 that the design must handle:

1. A refused GitHub merge or auto-merge (`409 head_changed`) followed by a failed
   refetch of the PR details loses the verdict draft the same way as a refused
   verdict, if the refusal refreshes the details.
2. A details refetch answered by Unbottle's `503 can't verify your access` must
   remove the review, so a page that keeps itself on 503 needs the typed reason.
3. After a refusal (403, or a 503 about access) has removed the review, a later
   attempt answered by a gateway 502, a 504 or no answer at all must not bring
   the cached review back; nor may the single automatic retry turn a 503 or 404
   refusal into a 504 or a network error that keeps the review mounted. Only a
   later successful details read may show the review again.

A diff revision that is simply missing is a different `404` and should keep
showing a comparison error.

### Losing GitHub access while pages are open

An open page must drop what it shows once its viewer loses GitHub access to it.
Found in review on 2026-11-22: with running checks, remove the viewer's GitHub
permission, keep the workspace session valid and wait for the five-minute
permission cache to expire; the next 15-second status poll, or a read of a hunk
not yet loaded, answers `404` and deletes the stored grant, but the rendered
review stayed on screen.

Nothing on `main` tells the page yet: the stored grant is deleted, and no event
is sent. Attempts to publish the existing `access` event were reviewed on
2026-11-22. The implementation was dropped and the notification remains part of
this design.

The five reports and the exported patches, with their test snapshots, are in
`local test-reports archive`:

- `review1.md` reviews `cfca722` (`cfca722-broad-first-version.patch`,
  `github_revocation_test-cfca722.go`, `github-revocation.spec-cfca722.ts`).
- `review2.md` reviews `d495ff6` (`d495ff6-broad-attempt.patch`,
  `github_revocation_test.go`, `github_revocation_order_test.go`, `events_test.go`,
  `github-revocation.spec.ts`).
- `narrow-review1.md` reviews `29d516e` (`29d516e-narrow-attempt0.patch`,
  `github_denial_test-29d516e.go`).
- `narrow-review2.md` reviews `34a4ca1` (`34a4ca1-narrow-attempt1.patch`,
  `github_denial_test-34a4ca1.go`).
- `narrow-review3.md` reviews `0a746e4` (`0a746e4-narrow-attempt2.patch`,
  `github_denial_test-0a746e4.go`).

The findings in `review2.md` (B1 to B11) define constraints for the design:

1. **Per-key permission state with generations** (B4 to B7), so a late answer can
   neither hide nor undo a denial. Lookup start order is not the order in which
   GitHub observed the permission (B7). Record an authoritative denial even when the durable delete
   fails. Both requests and streams must reject the superseded grant until a fresh
   verified positive replaces the denial. Notify the affected user and workspace
   once when previously readable access transitions to denied, and retry
   persistence separately (B5). A read checked under a revoked credential must not recreate a grant
   between auth's delete and the cache invalidation (B6). A definitive answer
   received before the request ends is applied on every path, including Add
   Repository's registration lookup (B4). For Add Repository, match an authoritative denial to a
   GitHub-authority registration in the caller's workspace and apply the caller's
   grant transition. If trusted metadata confirms a different immutable ID at a
   registered path, run the repository identity-conflict transition and notify
   the affected grant holders. Use the same bounded transition for registration
   matching after a fully received result. Preserve the outward denial response
   for paths with no matching registration in the caller's workspace.
2. **Credential refusal handled at the request boundary** for every linked-user
   GitHub call (B1 to B3), including nested calls that keep partial results
   (assignee candidates, viewed files, inbound PR reads, check annotations). A
   failed or cancelled comparison with the current credential is unverifiable,
   not a revocation (B1). Resolve any refresh in progress within a bounded
   credential comparison independent of the discovering request's cancellation.
   Retry once with the replacement client if rotation changed the generation.
   Apply a refusal only while the verified account and generation are still
   current at the point of revocation, including after that retry. Bound any wait
   for credential state. An expired token served while its refresh is
   unavailable never turns a `401` into one (B2). Keep a still-valid access token
   and its grants when a proactive refresh fails, including when the refresh
   token is missing or refused (`review1.md` finding 2). Classify token-endpoint
   `429` and `5xx` responses before interpreting an OAuth error body. Treat
   application credential errors as unverifiable for the linked user. Apply
   account-wide loss after confirmed refusal of the current access token, or after
   that token expires and the current refresh token is definitively unusable. A
   confirmed refusal of the current linked-user credential invalidates every
   GitHub grant verified by that credential and notifies that user in each
   affected workspace (`review1.md` finding 3, B3). Include the caller fallback in
   integration identity checks and keep bot and installation credential failures
   scoped to their own credential. Apply repository-wide loss only with
   authoritative repository evidence. When a PR, check or other
   resource-specific error is ambiguous, verify repository access with a direct
   metadata lookup before changing the repository grant.
3. **Catch-up by an access version** for event streams (B10, B11): a per user and
   workspace version, so a stream that registers after the event, one that ends
   on a terminal reconnect error and one whose buffer overflowed all learn the
   transition they missed. Anchor the version to the
   authenticated page before its first stream registers. Recover from terminal
   EventSource responses with bounded reconnect attempts, and use a recoverable
   write deadline so a blocked write or flush can release the stream for
   catch-up. Keep the existing access payload and user and workspace targeting.
   On `main`, an SSE-only reconnect leaves queries alone. The broad attempt
   refetched them all and could replace a still-readable review after a transient
   details error, or unmount the signed-in app after a transient `/api/me` error
   (B11). Catch up on a missed access transition. If catch-up requires
   revalidation, keep it independent of the mounted identity and details queries
   and preserve fail-closed authorization for new reads.

4. **What the design must not do** (B8, B9): invalidating access in one workspace
   must not discard or deny an in-flight read in another (B8), and state kept for
   GitHub grants must be retired when a repository moves to Unbottle authority, so
   a later GitHub credential refusal can't reset that local repository's pages
   (B9).

The narrow attempts' reviews found these sequences, all left as on `main`; the
design must handle them:

- **A late denial for a replaced account removes the new account's grant**
  (`narrow-review1.md` finding 2). A request under Alice's old GitHub account A
  starts a permission lookup. Alice disconnects A, links B, and another request
  verifies B and stores B's grant for the same repository. The old lookup then
  gets GitHub's `404`. The delete matches workspace, user and repository only, so
  it removes B's row, though B still has access, and an event sent there would
  tell Alice's pages she lost it;
  during a later outage B has no stored lease to fall back on.
- **The client and the account can disagree** (`narrow-review2.md` finding 3).
  The identity loads the linked account ID separately from the GitHub client,
  whose cache is keyed by local user. A client build that read A's token before
  the disconnect can finish after B is linked and put A's client back in the
  cache, so an identity for B uses A's client. A `404` that GitHub gives A then
  deletes B's stored grant, and an event sent there would tell B's pages. The same holds for two credential
  generations of one GitHub account: a delayed denial can replace a newer
  successful lookup. Bind the client, cache entry and in-flight result to the
  verified account and credential generation.
- **The settings route returns details when its final check is denied**
  (`narrow-review1.md` finding 3). `PATCH /api/repos/{repo}` passes
  `requireRepoAdmin` from a cached admin permission; the cache expires before the
  handler reloads the repository, and GitHub answers `404` at the final check.
  `permission` returns `none` with no error and `patchRepo` answers `200` with the
  full-view details. An ID-less `200 {}` at that check takes the same path, and
  there the `200` with the saved details is the right answer, so the fix needs a
  denial carried through the permission result, not a `none` check
  (`narrow-review2.md` finding 1). An ID-less GitHub success can take the ordinary request-scoped
  grant deletion path on `main`. Preserve that path and keep it silent
  (`narrow-review1.md` finding 1). Reserve the cancellation-independent denial
  transition and notification for authoritative access loss. Carry the cause
  through the permission cache as well as the immediate result, so a concurrent
  cached denial still makes the final settings check return the repository
  `404`. Preserve the existing settings response for an ID-less success or a
  final local grant reduction.
- **A cancelled request loses a denial it already received.** The delete runs on
  the request's context: when GitHub has answered `404` but the request is
  cancelled before `storeGrant` runs its delete, the delete fails, the grant is
  kept and no event is sent.
- **The stream of a replaced account** (`narrow-review2.md` finding 2). An open
  event stream keeps the GitHub account its request had. A successful lookup
  under A still in flight can store A's grant again after the unlink deleted it;
  Alice then links B. The session recheck compares only the Unbottle user and
  workspace, so the stream stays open and its visibility filter accepts A's
  cached permission, and A's row under the outage lease until a lookup under B
  deletes it (that delete is account-blind). Make GitHub-backed stream visibility
  check the stream's account against the active link.
- **`451` and the two exact `403`s are not counted as definitive.** A `451`, or a
  `403` whose message is exactly `Repository access blocked` or `Resource not
  accessible by integration`, returns GitHub's error untyped (a generic `500`),
  keeps the stored grant and sends nothing. Counting them as denials changes the
  settings route (previous item) and queued work's actor check, so it belongs to
  this design.

- **A `502` that mentions `404 Not Found` counts as a denial** (`narrow-review3.md`).
  `isNotFound` matches text anywhere in the error, so a transient gateway error
  whose message mentions a `404` deletes a valid stored grant. Classify on the
  typed repository status, with transient and rate-limit answers first.
- **The media hook enqueues work from a grant row without checking its account**
  (`narrow-review3.md`). The media completion hook reads the stored GitHub grant
  without comparing its `github_id` to the active link, so an obsolete account's
  row can enqueue a metadata sync (the queued-work actor check still gates the
  send). Check the active account when a GitHub grant decides whether to enqueue.
- **A delivered event discards a draft on an unrelated page that is still
  readable** (`narrow-review3.md`). The `access` event resets every query in the
  workspace, so another open page whose repository the viewer can still read
  remounts and loses its draft. Revalidate, and keep the editor state where the
  viewer can still read the page.
- **A positive answer can reach the cache while its stored grant fails to write**
  (`narrow-review3.md`). The permission cache is updated before the grant row is
  written; if the write fails, the cache authorizes pages with no row that a later
  denial could delete. Admit a positive answer to the cache only once it is
  stored, or track the transition across both.

Two constraints on the notification itself, from the last review
(`narrow-review3.md`):

- **Publish after the cache drop and the audit, off the critical path.** Sending
  the event before the permission cache is dropped lets a concurrent read pass on
  the warm cache, and the hub's mutex can be held by a publisher running
  database-backed visibility checks, so a publish on the request's or a list
  worker's path can delay `main`'s cache drop and audit and change another
  request's answer. Record the affected key when the denial has taken effect for
  authorization. Hand publication off after the cache transition and the existing
  audit work for that path, without waiting on the hub. A later successful
  persistence retry is part of the same transition.
- **Give the access notification capacity of its own.** A stream's queue holds 32
  frames and a full queue drops the frame being sent, so an access event taking
  the last slot can displace another event's frame that `main` would have
  delivered. A pending-access signal that wakes the same stream writer, outside
  the frame queue, can never displace another frame.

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

### Review page: the mismatch note after a force-push back to an earlier head

The merge dialogs' mismatch note (`StatusBehind` in
`web/src/components/ReviewedChange.tsx`) decides its direction by whether the
status's head is one of the PR's known revisions. After a force-push back to an
earlier head, the status is for the newest push but that head is known, so the
note says it is for an earlier revision and offers Check again, which can't help.
Name both heads without claiming a direction and point at Refresh if the note
persists; a monotonic head counter from the server is the exact fix.

### Review page: compact headers hide the Refresh control the note names

The mismatch note says to press Refresh at the top of the page, but a compact
header hides that control. Say to open Details when the header is compact.

### Review page: keep retry feedback visible after the first status read fails

The hosted PR test in `web/e2e/review-actions-wait.spec.ts` stops counting details
reads when the first-status error note disappears, which can happen as soon as the
retry starts. The note requires `status.isError`, and retrying without cached
status clears that flag while the response is pending. Keep the retry feedback
visible while the request is pending. Hold the status reply in the test, assert
"Checking…", then release it and count details reads through completion of the
retry.

### GitHub-only head movement on merge and auto-merge

When a pull request's head moves only on GitHub (a push Unbottle hasn't seen yet),
a merge or an auto-merge request pinned to the head on screen is refused by
GitHub, and Unbottle answers a generic `409` (merge) or `422` (auto-merge) instead
of `head_changed`, so the page doesn't refresh and ask for the new head until the
PR is refreshed. Nothing unseen can be merged through it: GitHub checks the pinned
head. Distinguish that refusal by the provider's head and carry it through the
same refresh flow as `head_changed`.

### Published branches that follow their branch

Following makes work stay private until it lands on a public branch: with `main`
followed, landing a change on `main` publishes it, and nothing else becomes readable.
It was built on 2026-11-23 and taken out of the batch after three reviews; it is not on
`main`. The work is on the local, unpushed branch `feat/published-branch-follows` at
`9f6b324`, with the reviews, mutation proofs and the reproduction tests below in
`local test-reports archive`.

The design that survived review: a publication lock per repository serializes a
person's publish, a withdrawal and the follower, and is always taken before the ref
lock, which only a person's publish and a withdrawal take. A level-triggered follower,
run on a nudge after a ref write, on a timer and at start-up, never holds the ref lock.
It reads the branch tip without a lock, publishes that tip only when the commit
published now is an ancestor of it, and rechecks the rule's generation, the publication
row and the repository's visibility in its own write transaction before writing the row
and the required audit. There is no stored paused state: whether a followed branch is
up to date, behind, diverged or deleted is computed when the full view is read. Reading
the tip without a lock is safe because every ref write path exposes a branch value only
once it is final: Git push, bundle import, branch create and delete, and native merge
decide every refusal before one atomic update in `applyRefChanges`
(`server/internal/api/repo_admin.go`), and recovery only completes forward; a land moves
the branch with one compare-and-swap (`MoveBranch` in `server/internal/changes/store.go`);
a default-branch change moves HEAD only; and the only ref ever undone,
`refs/unbottle/review/*`, is not a branch.

Two designs failed. A tip check under the ref lock held across the commit cannot be
bounded, because a SQLite commit cannot be interrupted once it starts. A stored pause on
a rewind promises what a level-triggered follower cannot observe, since it sees only the
current tip.

Open failures, each a test in
`review3-reproduction/published_follow_test-with-review3-tests.go` that fails on
`9f6b324`:

- `TestReview3WithdrawRepublishDoesNotAuthorizeAnOldTip`: a withdrawal and a new
  publication reset the rule's generation, so a follower attempt started before them
  passes the new rule's checks. The generation must never repeat across a withdrawal and
  a new publication.
- `TestReview3DefaultChangeAfterFinalReadIsCorrectedByNextPass`: a default-branch change
  after the follower's last HEAD read is never corrected, because the next pass sees the
  branch up to date. A pass must also compare the published HEAD with the live one.
- `TestReview3BrokenRefIsUnknown`: a broken ref is reported as `deleted`; it must be
  `unknown`, never `deleted`.
- `TestReview3ReaderRepairOnUnfollowedBranch`: in a repository with a follow rule, a read
  of an unfollowed published branch fails with `503` during a store repair. It must not.

### Phase-two slice: public repositories

Implemented, off by default (`UNBOTTLE_PUBLIC_REPOS`, effective only with
`UNBOTTLE_REPO_VISIBILITY`), with synthetic Go coverage and browser tests: an
administrator can set a workspace-readable repository to `public`, and anyone outside
its workspace, with or without an account, reads its published branches through
`/api/public/repos/{id}`, on the public pages at `/public/repos/{id}`, and clones them
over the public Git address. Git has two addresses, one for anyone and one for members;
see [repository permissions](repository-permissions.md#public-repositories).

Public pages: a refs answer that still fails after its retry (for example `503` while
the tree loads) leaves the branch selector with only the default revision and no Try
again, and a `file` or `path` search value made only of digits reaches the toolbar as a
number and breaks Code; both behave the same on members' Code and History pages on `main`.
Accepted limit: the public address on a member's page (Access and the header link) is
read when the page loads, so after a deployment turns public repositories off, or while
the live event stream is lost, it stays shown until the page is reloaded; the address
then leads to the not-found page and exposes nothing. Recovering a lost stream is a separate
design, not part of public pages.

Public Git address, found in review on 2026-11-23 and left as on `main`: HTTP
authentication scheme names are case-insensitive, but the Git handler matches `Bearer `
exactly, so a request with another spelling (`bearer <token>`) is treated as having no
credentials: on the ordinary address, a valid smart HTTP request with it now gets the
challenge, while Git over HTTP is on in deployments that authenticate by token. The public
lookup (`publicTarget` in `server/internal/api/public.go`) reads a hidden repository's
whole row by ID before rejecting it, where an absent ID reads nothing. Both take the same
answer path and no remote timing difference has been shown; moving the eligibility
predicate into the query would remove the difference. The tests don't yet check the
members' list's full clone shape, the public detail with Git over HTTP off, or private and
`workspace` IDs while the public lookup connections are exhausted.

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

### Changes store: a Git process killed as its call ends can go back to the pool

`proc.guard` in `server/internal/changes/proc.go` arms two kills for each call on a
pooled Git process, the 30-second process timeout and the request context's
cancellation, and marks the process broken only when the call's function fails or the
context has ended by the time it checks; the deferred stops run after that check. A
timeout that fires after the function returned, or a cancellation between the check
and the stop, kills the process without marking it, and `pool.put` returns the dead
process to the idle list. The next call on it fails: `pool.with` retries once on a
fresh process, but `pool.once`, which `MoveBranch` uses for its ref update, does not.
Found on 22 November while fixing how a cancelled read is reported
(`t3/fix-change-export-eof`) and left unfixed because no test showed it
deterministically then. Fix: stop both kills before the checks and treat a stop that
returns false as a broken process; a test can set `processTimeout` to a few
milliseconds and run a function that outlives it without touching the process.

### watch: what should end it and what should not

The rule the 23 November re-checks of `fix/watch-file-changed-while-read` point to:
churn in the working files never ends `unbottle change watch`, in any round; a directory
that has stopped being a usable change directory ends it, in any round. Start-up and
the first round follow it since that change (one classification, `startupTemporary` in
`cli/cmd/unbottle/change_api.go`). Three cases do not follow it yet; the reviewer's probes
are in `local test-reports archive`
(`additional_probe_test.go`, with `additional-probes-overlay.json` and the logs beside it):

- `state.json` moved away after start-up: later rounds report `not_a_change_dir` with
  `"retrying": true` on every interval instead of stopping
  (`TestRecheckLaterRoundPermanentDirectoryErrors/missing_state`).
- `state.json`, `write.json` or `apply.json` left truncated after start-up: later rounds
  retry the decode error on every interval and never scan again
  (`TestRecheckLaterRoundPermanentDirectoryErrors/malformed_state`,
  `.../malformed_write_journal`, `.../malformed_apply_journal`).
- A working file replaced by a symbolic link between the read's check and its open
  (a link to itself, or to a path outside the checkout): the open fails with "too many
  levels of symbolic links" or "path escapes from parent", which start-up treats as fatal;
  a later round retries once and then reports the link as `not_saved`
  (`TestRecheckWatchWhenFileBecomesSymlinkWhileOpened`, `cyclic` and `outside_checkout`,
  `first_round` and `later_round`). Fixing it belongs in the read path one-shot `save` and
  `sync` share, so they would refuse that race with `file_busy` instead of the raw error.

The first two are the later-round retry policy that predates the change (every error that
is not a definite server answer, `head_moved`, `change_closed` or `metadata_unsafe` is
retried); making them fatal means one classification for every round and every error.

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
- The CLI's runtime tests and the browser fixtures still release a server's port
  between checking it is bindable and the server listening on it. Since 23 November
  (`fix/cli-tests-keep-their-port`) the Go tests choose it as the browser fixtures do
  (the port rule in [testing.md](testing.md)), outside the reported ephemeral range and under a
  cross-process lock, so the system no longer hands it to another process's connection
  or `:0` listener, which is what made `TestChangeCLIRoundTripEqualsGit` and
  `TestChangeCLISyncAfterABusyExitReportsTheReplayAndIgnoresItsTake` fail with "bind:
  address already in use" three times under load; a process that binds a fixed port in
  20000-26383 without the lock can still take it. Removing that window needs the server
  to accept an inherited listener: an optional setting naming a file descriptor the
  server serves on instead of binding `UNBOTTLE_ADDR`, which the tests would pass with
  `cmd.ExtraFiles` and which would also serve socket activation. It adds a
  configuration key, so it waits for a product reason beyond the tests.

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
