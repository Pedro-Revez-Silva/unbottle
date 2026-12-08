# Changes

A **change** is a unit of work that an agent creates, reads and edits through the
server, with no clone. Every save tells the agent at once whether the change still
merges onto the shared branch and which other open changes touch the same files.
Changes that don't touch each other land independently, each as one ordinary Git
commit on an ordinary branch. This is the first server slice of phase three
([architecture](architecture.md#phase-three-continuous-centralized-versioning)).

Changes are off by default. They are separate from the experimental
[Continuous Lab](continuous-lab.md), which has its own non-Git store.

## Turning it on

Set `UNBOTTLE_CHANGES=on` (or `1`, `true`) and restart. `off`, `0`, `false` or
unset leave it off; any other value stops the server. At startup the server
checks that the installed Git can do what changes need (`cat-file
--batch-command`, `merge-tree --write-tree --stdin` with an explicit merge base,
transactional `update-ref --stdin`; Git 2.45 or later) and refuses to start with
a message naming them if not.

While it is off, every change route answers `404` with reason
`changes_disabled`, every change MCP tool answers the same error, and
`GET /api/changes` answers `{"enabled": false}`.

## The model

A change belongs to one repository hosted by Unbottle (local authority) and
targets one branch. It has an owner, a title, a description, a state (`open`,
`landed` or `abandoned`), a `base` (the target-branch commit it is based on) and
a `head` (a commit whose tree is the change's content). When a change is created,
`base` and `head` are both the target's tip.

- A **save** applies an atomic batch of file operations to the head and makes a
  new head commit whose parent is the previous head.
- A **sync** brings the change onto the target's current tip: the new head is
  the merge, with parents the previous head and the tip, and `base` moves to the
  tip.
- A **land** puts the change on the target as exactly one commit whose only
  parent is the target's tip.

**Where objects live.** Each repository gets a third bare Git store, the changes
store, created on first use at a path the server generates under
`<data>/mirrors/change-stores/`. It holds the objects saves and syncs create and
reads everything else from the repository's own store through
`objects/info/alternates` (relative, so the data directory can move). The
repository's store never refers to the changes store, and no Git transport
serves it. A change's `base` and `head` are database columns, not Git refs, so a
save's head move, its idempotency record and its touched paths commit in one
SQLite transaction. Objects are written before that transaction; one left
behind by a failed transaction is never referenced and is harmless.

Saves write blobs, trees and commits in the server process and read through
long-lived `git cat-file` processes; status and sync use a long-lived
`git merge-tree --stdin`; landing moves the branch through a long-lived
`git update-ref --stdin`. No Git process is forked per save.

**Status** is computed on every answer about an open change (create, get, list,
save, sync, directory, files, changed paths), never stored, so it reflects the
target as it is now:

- `mergeable`: whether a three-way merge of `base`, the target's tip and `head`
  is clean; `conflicts` lists the conflicting paths when not (at most 500,
  `conflictsTruncated` beyond).
- `overlaps`: other open changes on the same target that touched any of the
  same paths, each with its ID, title, owner and the shared paths (at most 50
  changes and 20 paths each, `overlapsTruncated` / `pathsTruncated` beyond).
  Touched paths are every path a save operation or sync resolution named; they
  are indexed per change and dropped when the change lands or is abandoned.
  Pairs of changes are never merged against each other.
  The overlaps on a save's answer are read in the same transaction that records
  its paths, so of two concurrent saves of one path the later one names the
  other.
- `landable` and `blockers`: `conflict`, `protected_branch`,
  `target_not_found`, `nothing_to_land` (merging the change onto the tip
  gives the tip's own tree, exactly when a land would refuse) or
  `checks_required`.
- `requiredChecks`, present when the target's protection rule
  [requires checks](checks.md#required-checks): one entry per required name,
  `{"name", "state", "commit"}`, with the state the land would find now
  (`passed`, `running`, `failed`, `neutral`, `skipped`, or `missing` when the
  content has no result for that name). An agent reading it knows which check to
  run and report, and on which commit.

Most status checks need no merge. When the paths the target changed since the
change's base and the paths the change itself altered are disjoint (no path in
both, and no path a parent directory of one on the other side), neither side
deletes a file while the other adds one (so no rename, including a directory
rename, can move a file into the other side's way), neither differs only by
empty directories, and neither list exceeds 5,000 paths, the merge is clean and
the change has something to land; otherwise the server runs `git merge-tree` as
before. Answers are remembered per base, tip and head, so a status asked again
after nothing moved costs a lookup. A test compares this against
`git merge-tree` on random and hand-picked trees.

## Access

| | read | create | save, sync, request review | land | abandon |
|---|---|---|---|---|---|
| no grant, other workspace | 404 | 404 | 404 | 404 | 404 |
| read | yes | 403 | 403 | 403 | 403 |
| write | yes | yes | owner only (403 `not_owner`) | yes | owner only |
| admin | yes | yes | owner only | yes | yes |

Reviewing a change's review (comments, verdicts, walkthrough proposals, media,
viewed marks) follows the pull request rules, unchanged.

A caller who can't read the repository gets the same
`404 repo_not_found` as everywhere else. Every write re-checks the credential,
the user, the membership (verified within the identity recheck interval or
lease) and the grant inside its write transaction, so a revocation committed
meanwhile wins. Create, land and abandon also authenticate the credential again
just before that transaction. A repository that mirrors GitHub answers
`409 read_only_mirror`.

## Durability

A save, sync or land is acknowledged after its objects are written and its
transaction commits with the database's normal settings (WAL,
`synchronous=NORMAL`). That survives a crash of the Unbottle process. It is not
guaranteed against power loss or an operating-system crash: the last
transactions and unsynced object files can be lost. The stricter alternative,
SQLite at `synchronous=FULL`, measured about 160 small transactions per second
on the development machine against 4,000 to 7,000 with the normal settings (and
fsync of every object file would add to that), so it is not offered. The changes
store lives under the data directory and must be backed up with the database,
like the repositories it borrows from. The one exception is a land answered
`202`: its branch has moved but its record is not written yet (see
[what landing guarantees](#what-landing-guarantees)).

## What landing guarantees

Lands are processed by one serial queue per repository and target branch. A
client sends a land again only when it was answered with `retryAfter` (`503
busy` or `503 unavailable`) or `202` (to learn that the record was written). For
each queued land the server:

1. authenticates the caller again and checks they still have write access
   (a caller who lost it while waiting gets the usual `404`/`403` and no detail),
   that the change is open with the expected head, and the review gate
   ([review of a change](#review-of-a-change)): without an open review, a
   protection rule matching the target that requires a pull request or
   approvals refuses with `409 protected_branch` (its message says to request a
   review); with one, the change's content must still be the content the review
   shows and the review must satisfy the rule. Then every check the rule
   requires must have passed on the change's head (or, with a review, on its
   captured revision): `409 checks_required` with `rule`, `commit` and
   `requiredChecks` otherwise. A rule that requires checks but neither a pull
   request nor approvals needs no review, so an agent's change lands once its
   required checks have passed;
2. merges `base`, the tip and `head` (`409 conflict` with the paths, leaving the
   change open and the branch untouched) and refuses a commit that would have
   the tip's own tree (`409 nothing_to_land`): a change without saves, one only
   synced, one whose saves were reverted, or one whose edits the target already
   has;
3. writes one commit: tree = the merge result, only parent = the tip, author =
   the change's owner, committer = the caller (both with their
   `user-<id>@users.noreply.unbottle` address), message = title, description and
   a `Unbottle-Change: <id>` trailer;
4. copies every object that commit needs into the repository's store, children
   before parents, and checks the store has each of them before anything moves.
   A copy that fails halfway leaves only unreferenced objects; the branch does
   not move and a later land succeeds;
5. records a landing intent on the change (its commit and who landed it), then,
   under the repository's ref lock and inside one transaction that re-checks the
   caller's grant, the protection and its required checks, moves the branch by
   compare-and-swap from the tip and marks the change `landed` with its commit.
   A failing report committed before that transaction starts refuses the land.
   The lock is held only for that.

A push or merge that moves the branch meanwhile makes the queue redo that one
land against the new tip, at most 5 times (`409 target_moving` after). While an
intent is recorded the change's head can't move: saves and syncs answer
`409 landing`.

**The states of a land.** A land of one change is always in one of four states,
and moves only forward, except that an intent whose commit is not on the branch
goes back to the first:

| state | database | branch |
|---|---|---|
| not started | `landing` empty, change `open` | without the land's commit |
| intent set | `landing` = the commit, change `open` | not moved, or moved but not yet known to be |
| moved | `landing` = the commit, change `open` | contains the commit, and this process saw it there |
| recorded | change `landed` with `landedCommit`, `landing` empty | contains the commit |

What each actor may do in each state:

| state | the land request | the same land sent again | a settle pass of the branch's queue | shutdown | start-up |
|---|---|---|---|---|---|
| not started | sets the intent (a busy database: `503 busy`, nothing changes) | as a first land | nothing | a queued land answers `503 unavailable` | nothing |
| intent set | moves the branch; a refusal or a busy database before the move answers and leaves the intent to the queue, never repairing it | `503 busy` while the queue settles it; never runs a second land | reads the branch: clears the intent when the commit isn't there, records the land when it is, keeps it when Git can't tell | answers `503 unavailable`, never "nothing landed"; no pass starts | settles it in the queue, as a pass does |
| moved | writes the record once (`200`), or answers `202` at once | `202` from memory without reading Git or waiting for the queue; a land of another head `409 stale_head` | records the land, never clears it | a queued same-head land answers `202` from memory | (memory is lost) settles from the branch, as for intent set |
| recorded | `200` | `200` with `"replayed": true`; another head `409 change_closed` with `head` | nothing | nothing | nothing |

Once this process has seen an intent's commit on its branch (Git acknowledged
the move, or a pass found it there), it remembers that, with the head it
landed, for as long as it runs: the intent is then only ever recorded, and a
same-head land is answered from memory before anything else is read. After a
restart the branch decides again.

**The queue settles every intent.** The serial queue of a repository and branch
owns the `landing` intents of that branch and settles them, level-triggered: a
pass lists every intent on the branch and settles each one no land is working
on. A pass is requested by a land that leaves its intent unsettled, by a save,
sync, review request, abandon or review close that meets an intent no land is
working on, by a retry timer and at start. One pass runs at a time per branch,
beside the lands, never in front of them, so a land never waits for a pass. While
an intent stays unsettled (the database is still busy, or Git can't tell), the
queue tries again after 1 second, doubling to 30 seconds; at most one retry is
pending per branch, and a request for a pass replaces it. Each retry carries a
generation, so a retry that fired late does nothing once another has replaced
it. Once changes stop, no pass, retry or queued land starts and none moves a
branch, and stopping waits for those already running, start-up's included.

A save, sync, review request, abandon or review close that meets an intent no
land is working on answers `409 landing` with `retryAfter` (and `Retry-After`)
and requests a pass. While a land is working on that change, each answers `409
landing` without `retryAfter`.

**A land that meets a busy database or an unknown outcome** answers what is
true from where it happened:
- before the branch moved (the caller's re-check, the gate, reading the change,
  the target or the review, recording the intent, or the transaction that would
  move the branch): `503 busy` with `retryAfter`; this land moved nothing and the
  queue settles any intent it left. Send the same land again;
- after Git acknowledged the move but the record could not be written: one more
  attempt to write it when the failure was not a busy database, then `200` if
  that worked, otherwise `202` at once with `commit` (`sha` for a reviewed PR's
  merge), `"recorded": false` and `retryAfter`. The queue writes the record
  exactly once. `202` means the branch has moved: the land has happened and will
  not be undone;
- once its record committed, `200` from what that transaction wrote, without
  reading the database again;
- when the branch update itself failed and Git did not say whether it moved:
  `503 unavailable` with `retryAfter`, never "nothing landed"; the queue settles
  it from the branch, and the same land sent again answers from what it found.

A land answered `503 busy` or `unavailable`, sent again after another head of
the change landed, answers `409 change_closed` with `head`, the head that
landed: compare it with your `expectedHead`.

If the process stops after the branch moved, start-up settles the intent from
the branch in the branch's queue (audited as `change.landed` and
`repo.refs_updated` with `"recovered": true`, in the repository's workspace).
A Git or database failure during start-up's settlement leaves changes enabled
and the queue retrying.

Landing does not refresh open pull requests while holding the land's lock. A
background worker refreshes the pull requests whose base or head is the branch
(as `main` or `refs/heads/main`), one at a time under the repository's ref lock,
so a push's own refresh can't be overwritten by an older one. While one refresh
runs, any number of further lands cause exactly one more. Because a crash can
fall between a land and its refresh, enabling changes at startup refreshes the
open pull requests of every repository that has changes. A refresh that fails is
logged, as for pushes. Pushes and PR merges keep refreshing as before.

Each land and each state change (create, land, abandon) publishes one `changes`
event, and each background refresh one `repos` event, without repository or
change detail, to the live streams of users who can read the repository; saves
publish nothing.

Audit events: `change.created`, `change.synced`, `change.landed` (plus
`repo.refs_updated` with `source: change`, like every other ref write) and
`change.abandoned`.

## Review of a change

A change is reviewed on the ordinary review page: walkthrough, line comments
and threads, verdicts tied to an exact commit, media, viewed files and "changes
since your review". Its review is a pull request that the change backs, one per
change, so everything that works on a pull request works on it, for people and
through the MCP review tools.

**Review is explicit.** Saves don't touch the review. The change's owner asks
for review, and asks again to show a newer state; each request captures the
change as it is at that moment, at the head the owner names:

```http
POST /api/repos/notes/changes/ch_3k…/review
{"expectedHead": "4b0e…"}
→ 201 (first request) or 200
{"change": {"id": "ch_3k…", "…": "…",
            "review": {"pr": 12, "state": "open", "revision": {"backend": "git", "id": "e1a9…"},
                       "changeHead": "4b0e…", "moved": false, "newerSaves": 0}},
 "pr": 12, "revision": {"backend": "git", "id": "e1a9…"}, "created": true, "updated": false}
```

- Only the owner, with `write`, can ask (`403 not_owner`); the change must be
  open (`409 change_closed`), not being landed (`409 landing`), and at
  `expectedHead` (`409 stale_head`, `400 expected_head_required`). A change
  whose head has the same tree as its base has nothing to show
  (`409 nothing_to_review`).
- Asking again at the head the review already shows changes nothing (`200`,
  `"updated": false`), also when two such requests race. Asking at a newer head,
  or asking after the review was closed, records a new revision of the same pull
  request (`"updated": true`); "changes since your review" then shows exactly
  what changed between the revisions. Every revision is a distinct commit (its
  message carries an `Unbottle-Review: <id>` trailer), so verdicts on an earlier
  revision never count for a later one, even with the same content.

**What a revision is.** A request does what a land does, short of moving a
branch: it builds one commit whose tree is the change's head tree and whose only
parent is the change's `base` (author and committer: the owner, with their
`user-<id>@users.noreply.unbottle` address; message: title, description and an
`Unbottle-Change: <id>` trailer), copies the objects it needs into the
repository's store and checks the store has every one of them. The change's own
save commits never enter the repository's store. Then, under the repository's
ref lock and in one transaction, it records the pull request's head, its merge
base (the change's `base`), the revision and the captured change head, and
moves the hidden ref. A copy or a record that fails leaves the pull request,
its revisions and its ref as they were.

The pull request's head lives in a hidden ref, `refs/unbottle/review/<change>`,
in the repository's store. It is moved by compare-and-swap under the
repository's ref lock, in the same step as the pull request's record, and
deleted when the review ends. The database record, not the ref, says what the
review shows: refreshing a change's review only follows the target's tip, never
its head or merge base. When changes start, the server puts every review ref
back in line with its record: an open review's ref is set (or recreated) at its
recorded head, and the ref of a review that ended is removed; a ref is left
alone when the database can't be read. The pull request's
`headRef` names that ref and its `baseRef` is the target branch, which can't be
changed (`409 change_review`); its merge base is the change's `base`. Hidden refs are never advertised over Git (neither for fetch
nor for push), don't make their commits fetchable by ID, can't be written through
Git or named as a pull request's head or base (`400`), and aren't part of a
published copy. So a reader without a grant, a public reader and another
workspace see nothing of a review, unless a writer builds an ordinary branch on
a captured revision and publishes that branch (see below).

**The change and its review.** Every change answer has a `review` field (`null`
without one): the pull request, its `state` (`open`, `closed` or `merged`), the
revision it shows, the change head that revision was captured from, `moved`
(the change has been saved or synced since) and `newerSaves` (how many saves and
syncs since). The pull request's detail has `change`: the change's ID, state and
target, the captured head, `moved` and `newerSaves`. A reader who can see the
pull request sees only the captured revisions through it, never the change's
later saves; the change's own routes keep their own rules.

**Landing a reviewed change lands what was reviewed.** A change with an open
review lands through the queue as any change does, with the review gate:

- its `base` must be the parent of the revision the review shows and its head
  tree that revision's tree: `409 review_outdated` (with `pr`, `revision` and
  `newerSaves`) otherwise: the change's current base is compared with the captured
  parent, so a sync that leaves the base elsewhere needs the review updated, so the diff reviewers approved is exactly the diff that lands. A save that changed
  nothing, or saves that were reverted without a sync, leave both equal and don't
  block;
- a protection rule matching the target applies to the review with the readiness
  rules of a native merge: approvals counted at the pull request's current head
  from someone other than its author, reviewers who requested changes, and
  unresolved threads, as the rule asks, and a draft never lands:
  `409 review_not_ready` with `pr` and `blockers`. Without a matching rule the
  review needs nothing to land;
- the checks the rule requires count when their newest report on the change's
  head or on the captured revision is `passed`. The two commits have the same
  tree (the gate above verifies it), so either one may carry the result; report
  against the revision when reviewers should see it on the review page.
  A check on an earlier head or revision never counts: after a save, the review
  has to be updated and the check reported again on the new head or revision;
- the gate is checked again, with the review, in the transaction that moves the
  branch; a review that changed meanwhile answers `409 review_changed`.

The landed commit is built as for any change: one commit on the target's tip,
the merge result. When the target moved since the review, what lands is the
merge of the reviewed content onto the new tip. **Approvals and required
checks are for the change's content at the reviewed revision, not for the
merged result.** On
success the pull request is marked merged with the landed commit, the review ref
is removed, and one `changes` and one `pr` event are published. A land whose
recording is recovered while the server runs does the same; one recovered at
start marks the review merged and removes its ref, with nobody yet listening for
events.

The change's status carries the gate too: with an open review, `protected_branch`
gives way to `review_outdated` or `review_not_ready` while they apply, and
`checks_required` stays while a required check has not passed.

**The review page.** For a pull request that a change backs, the merge action
lands the change through the same queue (there is one implementation of
landing): `POST /api/prs/{id}/merge` with `{"method": "land", "expectedHeadSha": "<revision>"}`
(`method` may be omitted, or `squash`; `merge` and `fast-forward` answer
`409 change_review`). `expectedHeadSha` may be omitted; the revision the pull
request shows when the request arrives is used, and a different one answers
`409 head_changed` at once. The pull request and that revision then go through
the queue with the land: if the review is closed, or shows another revision, by
the time the land runs, or in the transaction that moves the branch, it answers
`409 review_changed` and nothing moves. It answers `{"sha": "<landed commit>", "change": {…}}` or the
land's refusal (`conflict`, `nothing_to_land`, `review_outdated`, …), and a
busy database or a pending record as a land does: `503 busy` before the move,
`202` `{"sha": "<landed commit>", "recorded": false, "retryAfter": 1}` after it.
The identical merge sent again (the same `expectedHeadSha`) answers `202` while
the record is pending and, once the pull request is recorded merged at that
revision, `200` with the same `sha` and `"replayed": true`. A merge without
`expectedHeadSha`, or with another revision, of a merged, closed or superseded
pull request answers `409 review_changed`.
`GET /api/prs/{id}/status` offers only the method `land` and adds a blocker
while the change has moved since the revision shown or isn't open.

**What doesn't apply** answers `409 change_review`, naming the change:
committing suggestions (save the edits to the change, then update the review),
updating the branch (sync the change, then update the review), auto-merge,
publishing to GitHub, and stacks (a review of a change is never part of a stack,
neither its own nor another pull request's). Media uploaded by branch name
never attaches to a change's review; attach it by pull request.

**Ending.** Landing marks the review merged. Abandoning the change closes its
review. Closing the review while its change is being landed answers `409
landing` with `retryAfter`, so a merge whose record is pending is never lost
by a close. Closing the review from the review page leaves the change open; it
can't be reopened there (`409 change_review`): asking for review again reopens
the same pull request with a new revision. Each end removes the review ref; if
that fails, the ref is removed when changes next start.

**Verdicts name the revision.** On a pull request that a change backs, a review
verdict must say which revision it is for: `POST /api/prs/{id}/reviews` with
`"headSha": "<the head on screen>"` (the MCP tool `submit_review` takes `head`).
Without it the answer is `400 head_required`; if the review moved meanwhile,
`409 head_changed`. Other pull requests accept the field too and refuse a
mismatch the same way, and don't require it.

**What a captured revision is.** It is an ordinary commit in the repository's
store, kept reachable by the review's hidden ref while the review is open (and
by the pull request's revision pins). Someone who builds on it through Git
creates ordinary history under ordinary rules: a branch made from it is an
ordinary branch, and a pull request from that branch is an ordinary pull request
that must meet the branch's rules on its own. A review's approvals and verdicts
belong to its pull request, never to a commit, and authorise only the land of
its own change, which checks the change against the revision that review
captured. The change's and the review's own routes always need a grant that can
read the repository. A captured revision stays out of every published copy
unless a writer builds an ordinary branch on it and publishes that branch; then,
like any published history, its commits are readable by that branch's audience,
while the change and its review still are not. A pull request can't name a ref in Unbottle's internal namespace as its
head or base (`refs/unbottle/…`, also written `unbottle/…`, answers `400`).

Audit events: `change.review_requested` (`change`, `pr`, `revision`,
`changeHead`), then the usual `change.landed` or `change.abandoned`.

## Limits

| | |
|---|---|
| file content per put | 8 MiB |
| operations per save or sync | 1000 |
| request body | 32 MiB, one JSON object (read with a limit; larger answers `413 too_large` while reading); `/mcp` requests 33 MiB while changes are on, the MCP library's 4 MiB otherwise |
| path | 4096 bytes, segments 255 bytes |
| files per read request | 100, 1 MiB each, 8 MiB together |
| directory listing | 5000 entries; a recursive listing 100000 |
| export | 100000 paths or files per request, 64 MiB per file (larger files are listed as skipped) |
| changed-paths listing | 5000 entries |
| conflicts reported | 500 in a status or land answer; a sync resolves up to 1000 |
| overlaps reported | 50 changes, 20 paths each |
| title / description / save message | 200 / 10000 / 2000 bytes |
| lands waiting per branch | 10000 (`503 busy` beyond) |

Paths are repository-relative, UTF-8, without control characters or
backslashes, and without empty, `.` or `..` segments or a `.git` component (in
any case, with trailing dots or spaces, or as `git~1`). Operations create only
regular (`file`) and `executable` files; an omitted mode keeps an existing
executable bit. Deletes apply before puts, so one save can replace a file with
a directory or the reverse. Deleting a directory's last file removes the
directory; deleting a directory itself is refused (`not_a_file`). Every tree
entry a save doesn't name, including symlinks and submodules, is kept byte for
byte. `GET /api/changes` returns the limits.

## Working from a directory

`unbottle change` lets an agent work on a change in an ordinary directory that
holds only the files it asked for. It uses its usual file tools and shell, runs
builds and tests there, and the server hears about each edit and answers at
once whether the change still merges and whom it overlaps. No clone and no Git
on the agent's side. Every command takes `-json` for machine-readable output:
one JSON object, or one per line for `watch`; failures print
`{"error", "reason", …}` on stdout and exit 1. A save, sync, create or land the
server answers `busy` with a `retryAfter` is sent again by the command itself after
that many seconds, in up to 5 attempts in all. If the server is still busy, the
command prints the busy answer with `"retryable": true` and exits 75. A save or
sync it was sending stays in the directory's journal. `unbottle change status
<dir>` (or any later command on the directory) sends it with the same key. A
land answered `202` (its branch moved, its record pending) is reported as landed,
with its commit and a line saying the server is still recording it, and exits 0;
`-json` carries `"recorded": false`. A
`sync`, with or without `-take`, whose own start-up sends a waiting sync that
leaves no conflict, applies nothing of its own (any `-take` it was given is
ignored) and fails with `replayed_instead`, `"replayed": true`, `"takeIgnored"`
and the sent sync's result under `replayedSync`. It exits 3, which means "a
waiting write was sent instead of this command's: check the change before going
on". Its text names the change's new head but not whether the sent sync moved
it; only `replayedSync.synced` in the JSON says that. A waiting sync that leaves
a conflict, and `sync -abort`, behave as before this answer existed: the command
goes on to that conflict, and `-abort` sends the waiting sync, then reports
`{"aborted": false}` (no sync is waiting) and exits 0. `watch` reports a busy answer as an `error` event with
`"retrying": true` and keeps going, from its first round on; it sends the
journaled write again on its next round. A file whose content a `save` or `sync` sends is read twice
in full, and the content is sent only if both reads are the same bytes and the open
file's size, modification time, change time and inode are the same after the reads
as before them; otherwise the command stops with `file_busy`. No clock decides it:
a file written a moment before the command is sent at once when both reads agree.
Files a scan only compares with what was recorded are read once. The second read
costs about 2.4 ms on an 8 MiB file, the largest a save carries (6.3 ms for one read
with hashing, 8.8 ms for two; warm page cache, AMD Ryzen 9 5900X, measured once on
23 November). A file that changes while it is being read is an edit
still in progress. `save` and `sync` stop with `file_busy` ("changed while being read;
try again"). A file found busy before the command sends its write stops it without
sending that write; a journaled write left by an earlier interrupted command may
already have been sent before the scan stopped. A `sync` can also find a file busy
while it updates the directory after the server accepted its write: it then stops
with `file_busy` although the change has already moved. `watch` treats the directory being edited the same way from start-up on: a file
that changes or disappears while it is read, or the directory's `state.json` replaced
by another command, is an `error` event with `"retrying": true`, and the next round
reads the directory again. A `state.json` that is missing when `watch` starts, or goes
missing while it starts, ends it with `not_a_change_dir`; a file replaced by a symbolic
link between the check and the open of its read still ends it at start-up, and a
`state.json` or journal lost or damaged after start-up is retried on every interval
(see "watch: what should end it and what should not" in the [backlog](backlog.md)). What it then saves is what it reads when it builds the save, which
can be a newer finished edit than the one that settled; that edit is not held back for
another `-settle`. Anything else at start-up still ends `watch`: a directory that is not
a change directory, metadata it cannot trust, a head the server refuses or a journal it
cannot read.

| command | what it does |
|---|---|
| `create <repo> -title T [-description D] [-target B]` | starts a change and prints it |
| `ls <repo> <change> [path] [-at head\|base\|target] [-r]` | lists a directory (or with `-r` every file below it), no directory needed |
| `cat <repo> <change> <path> [-at …]` | prints a file |
| `checkout <repo> <change> <dir> [paths or globs…]` | materialises everything, or only the named paths, into a new or empty directory |
| `add-paths <dir> <paths or globs…>` | brings more of the tree down later; never over something already at a path |
| `status <dir> [-full]` | unsaved local edits, held-back files, and the server's answer |
| `save <dir> [-m note] [-include path]… [-full]` | sends the local edits as one atomic save and prints the answer |
| `watch <dir> [-interval 1s] [-settle 2s] [-poll 3s] [-include path]…` | saves settled edits by itself and prints a line whenever the answer changes |
| `sync <dir> [-m note] [-include path]… [-take path=side]… [-allow-markers] [-abort]` | saves unsaved edits, brings the change onto the target's tip and updates the directory; resolves conflicts on a second run |
| `land <dir>`, `abandon <dir>` | lands or abandons the change |

### From an empty directory to a landed change

Real output, from a server in local dev mode (the second transcript is
indented by two spaces):

```text
$ unbottle change create shop -title "Greet in French"
ch_peegdtid43zffp6xm7eyrukowq "Greet in French" on main at 77c1392d289d
next: unbottle change checkout shop ch_peegdtid43zffp6xm7eyrukowq <dir>

$ unbottle change checkout shop ch_peegdtid43zffp6xm7eyrukowq agent src/greet.go
checked out ch_peegdtid43zffp6xm7eyrukowq "Greet in French" into agent at 77c1392d289d: 1 of 3 files
server: merges cleanly onto main; not landable (nothing_to_land)

$ sed -i 's/Hello, /Bonjour, /' agent/src/greet.go && printf 'TOKEN=x\n' > agent/.env && printf 'package shop\n' > agent/src/fr.go

$ unbottle change status agent
ch_peegdtid43zffp6xm7eyrukowq "Greet in French" on main, directory at 77c1392d289d (1 of 3 files present)
local edits not saved:
  M src/greet.go
  A src/fr.go
  held back .env (likely_secret): a new file named like a credential (.env) is never saved automatically; name it with -include to send it
server: merges cleanly onto main; not landable (nothing_to_land)

$ unbottle change save agent -m 'French'
saved 2 edit(s) as ff28362114dc
  held back .env (likely_secret): a new file named like a credential (.env) is never saved automatically; name it with -include to send it
server: merges cleanly onto main; landable

$ unbottle change land agent
landed ch_peegdtid43zffp6xm7eyrukowq on main as cda960aed1ac
```

`watch` prints one line per event (`watching`, `saved`, `overlap`,
`overlap_cleared`, `target_moved`, `conflict`, `conflict_cleared`, `landable`,
`not_landable`, `held`, `not_saved`, `sync_pending`, `head_moved`, `closed`,
`error`, `stopped`). Two agents on two changes of one repository, as recorded
in the demonstration (`-json` prints the same as
`{"event": "overlap", "with": "ch_…", "paths": [...], "time": …, "change": …}`):

```text
09:31:31 saved            1 edit(s) as ed8203ebb853: src/greet.go
09:31:31 overlap          ch_wk3s2tocce6ktz5zhfcnixt7gy "Greet in French" by local also changes src/greet.go
09:31:40 target_moved     main moved from c50a91070569 to 04b722327ff6
09:31:40 conflict         conflicts with main at 04b722327ff6 in src/greet.go; run: unbottle change sync <dir>
09:31:40 overlap_cleared  no longer overlaps ch_wk3s2tocce6ktz5zhfcnixt7gy "Greet in French"
09:31:40 not_landable     not landable: conflict
09:31:47 sync_pending     a sync waits for src/greet.go; those files are not saved until it is resolved with unbottle change sync agent-b
```

```text
  $ unbottle change sync agent-b
  1 file(s) conflict with main at 04b722327ff6; nothing was synced yet
  sync waiting for resolution against main at 04b722327ff6 (save and watch leave these files alone until then):
    src/greet.go: edit out the conflict markers (<<<<<<< target, >>>>>>> change); now sends unresolved: conflict markers left
        base version: agent-b/.unbottle-change/conflict/1-base
        change version: agent-b/.unbottle-change/conflict/1-change
        target version: agent-b/.unbottle-change/conflict/1-target
  then run: unbottle change sync agent-b   (or sync -abort)

  $ cat agent-b/src/greet.go
  package shop

  func Greeting(name string) string {
  <<<<<<< target main at 04b722327ff6
      return "Bonjour, " + name
  =======
      return "Hola, " + name
  >>>>>>> change ch_32izbkslwkjqlc4oputo6o5eue at ed8203ebb853
  }

  $ unbottle change sync agent-b
  resolved 1 file(s) and synced onto main at 04b722327ff6: the change is now f178c39c40de
  server: merges cleanly onto main; landable
```

The watch interval, settle time and poll interval are the only delays: an
edit is saved once it has stayed the same for `-settle`, and another change's
save or a land on the target is seen within `-poll`, independently of
`-interval`. The server publishes no
event for another change's save, so `watch` asks for the change (one `GET`)
every poll.

### State on disk

The directory holds a private `.unbottle-change/` folder (0700, files 0600),
never saved and never holding a token: the token comes from `UNBOTTLE_TOKEN` or
`unbottle auth login`, per server.

- `state.json`: the server, repository, change and target; the head the
  directory reflects and its base; every file, symlink and submodule of the
  change at that head with its mode and Git blob ID; for each file present here
  its blob ID, mode, size, modification time and when it was recorded; the
  paths skipped and why; and a sync waiting for resolution.
- `write.json`: a save or sync journaled before it is sent: the exact request
  body and its idempotency key. The next command sends it again, byte for byte,
  before anything else, so a crash or a lost answer leaves at most one save on
  the server. A definite refusal drops it; an unreachable server keeps it.
- `write.json` of a sync stays until the directory has been updated to the
  synced head, so a failure after the server accepted the sync is finished by
  the next command.
- `apply.json`, `objects/`, `work/`: an update of the directory in progress
  (below).
- `kept/`: content the client moved out of the way rather than overwrite or
  delete, with a small `.json` beside each saying which path it came from, why,
  and which update kept it, so an update finished after an interruption still
  reports what it kept. `status` lists them until you delete them.
- `conflict/`: the base, change and target versions of the files a waiting
  sync conflicts in.
- `lock`: one command at a time; another waits up to 10 seconds and then reads
  the state afresh. `watch` holds it only while it scans or saves.

A command in a directory talks to the server recorded there.
`UNBOTTLE_TOKEN` is sent to it only when it is also the server `UNBOTTLE_URL`
(or `unbottle auth login`) names; otherwise only the token saved for that
server by `unbottle auth login` is sent, so a copied or edited directory can't
send a token elsewhere.

### How the directory is changed

Every change the client makes to the directory (checkout, `add-paths`, the
update after a sync, the `.gitignore` files fetched for status or save, the
conflict files, `sync -abort`) goes through one routine:

1. The new contents are downloaded into `objects/`, named by blob ID and checked
   against it, before anything in the working tree is touched.
2. At the start of every command the directory, `.unbottle-change/` and its
   `work/`, `objects/`, `kept/` and `conflict/` folders are each opened once,
   without following links (a folder that is a link is refused), and held until
   the command ends. Each path is resolved from that handle one component at a
   time, opening each directory without following links and working relative
   to the opened directory from then on. A component that isn't a real
   directory (a link, a file, a special file) stops that path, which is
   reported as `blocked` and left alone, as is everything below it. Paths under
   `.unbottle-change/` are never written.
3. Whatever is at a path is moved into `work/` before the path is replaced or
   emptied, and compared with what the directory was recorded to hold: if it is
   that, it is discarded; if not (someone wrote to it), it goes to `kept/` and
   the command reports it. The new file is then linked into place, which fails
   if anything appeared there meanwhile; that newcomer is moved to `kept/` the
   same way, as is anything that appears at a path just emptied. Nothing in the
   working tree is ever overwritten or deleted in place.
4. `apply.json` records the head the directory is moving to and every step,
   and each finished step leaves a marker; the next command finishes an
   interrupted update by itself, never redoes a finished step, and never leaves
   two copies to sort out by hand. A file placed by a step is hashed when it is
   recorded, so an edit made to it in the meantime shows as an edit.

**What this guarantees, and what it doesn't.** The client resolves every path
relative to handles it opened once at the start of the command, never follows a
link it finds at any component, and never overwrites or deletes a file in
place: what it replaces or removes is moved aside first and kept if it isn't
exactly what was recorded. If the directory itself is moved or replaced while a
command runs, the command keeps working in the directory it opened. It does not
claim to be safe against another process, running as you, that rearranges the
directory tree while a command runs (moving directories around between the
client's checks and its operations, beyond what those handles pin): such a
process can already change those files itself.

Other tools can see a mixture of old and new files while an update runs.
Working files are not fsynced; the state and journals are. A file whose new
version is larger than the server sends (64 MiB) is taken out of the directory
and listed as skipped by `status`, rather than left stale.

Blob IDs are computed locally the way Git does (`blob <size>\0` + content, SHA-1),
so telling whether a file changed needs no download. A file whose size,
modification time and executable bit are as recorded is taken as unchanged
without reading it, unless it was recorded within 2 seconds of its
modification (then it is hashed until a later run records it again). What that
misses: an edit that keeps the size and puts the modification time back, more
than 2 seconds after the file was recorded (`touch -r`, `cp -p`, `rsync -t`).
`status -full` and `save -full` hash every file.

### What gets saved

Edits, deletions and mode changes (the owner's executable bit) of files the
directory brought down, and new files. Nothing else:

- **A path never brought down is untouched by any save.** A new local file
  where the change has a file this directory doesn't hold is held back
  (`not_checked_out`: run `add-paths` first), as is one that would turn a
  file the change has, or a directory with files never brought down, into the
  other (`path_collision`). Deleting a file here deletes it in the change.
- **Ignore rules.** New files matched by the change's `.gitignore` files are
  not saved (`-include path` sends one anyway); edits of files the change
  already has are saved whatever the rules say, as in Git. Supported: blank
  lines and `#` comments, `\#` and `\!`, trailing spaces, `!` negation, a
  trailing `/` for directories only, a leading or inner `/` anchoring to the
  `.gitignore`'s directory, `*`, `?` (one byte, as in Git), and `**` as `**/x`,
  `x/**` and `a/**/b`,
  with nested `.gitignore` files taking precedence over their parents and no
  file re-included under an excluded directory. Tested against
  `git check-ignore` on 418 paths, some with UTF-8 names. A rule using `[…]`,
  another backslash, a tab or a carriage return isn't evaluated, and neither is
  a `.gitignore` that can't be read (or is over 16 MiB): every new file it could
  govern is held back as `unsupported_ignore_rule` until named with `-include`.
  `.git/info/exclude` and global excludes don't apply. The `.gitignore` files
  of every directory above a present or new file are always brought down.
  Directories that are ignored and hold nothing of the change (nor a path named
  with `-include`) are not entered.
- **Likely secrets.** A file, new or already in the change, whose name matches `.env`, `.env.*` (except
  `.example`, `.sample`, `.template`, `.dist`), `*.pem`, `*.key`, `*.p12`,
  `*.pfx`, `*.jks`, `*.keystore`, `id_rsa`, `id_dsa`, `id_ecdsa`,
  `id_ed25519`, `.netrc`, `_netrc`, `.npmrc`, `.pypirc`, `.git-credentials`,
  `credentials.json`, `credentials` or `*.tfvars` is held back as
  `likely_secret` when it is new or edited (a deletion is sent); `status` and
  `watch` say so, and only `save -include <path>` sends it. This is a guard against an accident, not
  [secret files](secret-files.md), which are never placed in a change directory: an included file is an ordinary file in the change.
- **Only regular files.** Symlinks, sockets, pipes and devices here are reported
  as `not saved` and left alone, even where a file was; files of the change
  below a directory that a symlink or special file replaced are held back as
  `obstructed`, not deleted. Symlinks and submodules
  of the change are listed by `ls` and skipped by `checkout` (it says so); `.git`
  directories here are ignored.
- A save carries at most 1000 edits, 8 MiB per file and 32 MiB in all, as the
  server allows; beyond that `save` refuses before sending anything.

### Partial directories

`checkout` with paths or globs brings down only the matching files (a pattern
matches a file or any directory above it; `*`, `?` and `**` are supported) plus
the `.gitignore` files above them. A directory stays partial (or full) for its
life, whatever `add-paths` brings down. A partial directory saves, syncs and lands
like a full one: only what it holds is compared, a sync updates only the files
it holds (and new `.gitignore` files above them), and `add-paths` brings more
later. `add-paths` only adds paths where nothing is: a path with a file (or
anything else) already there is refused and named.

### Sync and conflicts

`sync` first saves any unsaved edits, as `save` would (`-m` gives the note,
`-include` names held-back files to send); if that save can't complete, or an
edit of a file the change has is held back, it stops there and names them:
an edit over 8 MiB has to be made smaller or moved aside, and one named like a
credential is sent with `-include`. `land` refuses the same way. It then syncs against the tip it
read (`expectedTip`) and updates the directory to the new head.

When the merge conflicts, nothing is synced yet and the directory enters a
waiting state:

- A conflicting file Git could merge as text gets Git's version with conflict
  markers at its real path (`<<<<<<< target main at …` above,
  `>>>>>>> change ch_… at …` below), written by the routine above.
- A conflicting file without a text merge (binary, or deleted on one side)
  keeps the change's version in the directory (brought down if this partial
  directory didn't hold it).
- The base, change and target versions of every conflicting file go to
  `.unbottle-change/conflict/`, and `sync` and `status` print where each is.
  Nothing is written beside the files, so no name can collide with one of the
  change's.

While a sync waits, `save` and `watch` send every other edit but never the
conflicting files (a conflicting `.gitignore` holds back the new files it
governs until it is resolved), so marker text can't be saved by accident; `land` refuses;
and `status` lists each conflicting file with what the next `sync` would send
for it. The agent resolves each file by editing it (or replacing or deleting
it), or picks a version with `-take path=target|change|base|delete` (the
directory then gets that version, keeping any edit as above), and runs
`sync` again, which refuses while marker lines remain (`-allow-markers` sends
them), sends the resolutions and updates the directory. If the target moved
meanwhile without changing the conflict, the resolutions are sent against the
new tip; if it changed it, nothing is sent and `sync -abort` is the way on.
`sync -abort` puts the change's versions back through the routine (anything
edited goes to `kept/`) and leaves the waiting state. A conflict where one side
is a directory, a symlink or a submodule, or on a path under
`.unbottle-change/`, is reported, not written: resolve it with
`get_change_conflicts` and `sync_change`.

### Requests and speed

A checkout takes three requests whatever its size: the change, its recursive
listing and one streamed export. On a 5,001-file tree (the scale test, local
server and client on one machine) a checkout took 0.6 s. `status` takes one request:
0.19 s when every file is hashed (right after a checkout, or after every
modification time changed), 0.04 s when size and time suffice. A save of one
edit took 0.07 s. A checkout of more than 100000 files is refused.

### Limits

One writer per change, its owner: when the change moves on the server under a
directory (another directory or a REST client saved it), the directory's
commands refuse with `head_moved` and `watch` stops. No virtual filesystem, no
[secret files](secret-files.md) in the directory, POSIX file modes only (not tested on Windows), SHA-1 repositories
only.

## REST

Under `/api/repos/{repo}/changes`, with an API token or a session. Access is
checked before a request body is read. Errors carry `error`, a machine-readable
`reason` and the fields named below, for example:

```json
{"error": "the change's head moved; expected 9f1c…, now 4b0e…", "reason": "stale_head", "currentHead": "4b0e…"}
```

**When the database is busy.** Writes take SQLite's write lock and wait for it
up to 5 seconds. A create, save or sync that can't get it in that time answers
`503 busy` with a `Retry-After` header and `retryAfter` (seconds) in the body:

```json
{"error": "the database was too busy to take this write and nothing was saved; send the same request again (a save or sync with the same idempotency key) after 1 second(s)", "reason": "busy", "retryAfter": 1}
```

This is not a refusal. An answer of `busy` comes only from a busy database met
before the write committed, so it stored nothing of the change: no new head, no
idempotency record and, for a create, no change. A busy create may already have
prepared the repository's changes store, which the next create reuses. Send the
same request again, unchanged, after `retryAfter` seconds:
- a save or sync with the same `idempotencyKey` applies once;
- if an earlier copy did go through, the same key replays its answer;
- a create creates one change.

A create that fails after it committed (reading back the new change) answers
`500`, as it always has, and never `busy`. A create has no idempotency key, so
sending it again would make a second change; see the [backlog](backlog.md).

A land and a reviewed PR's merge answer a busy database as
[what landing guarantees](#what-landing-guarantees) says: `busy` when this land
moved nothing, and `202` with `"recorded": false` once the branch has moved. No
other route answers a busy database with `busy` yet; the [backlog](backlog.md)
lists them. The land queue's own `busy`, when too many lands wait for one
branch, predates these and carries no `retryAfter`; clients don't resend it.
Requests are not retried inside the server beyond the 5-second wait (see
[load measurements](#load-measurements)); the land queue's settle passes and
their retries run in the background, and a land never waits for them.

**Create** `POST /api/repos/notes/changes`

```json
{"target": "main", "title": "Add notes", "description": "optional"}
```

`201` (the target defaults to the default branch):

```json
{"id": "ch_3k…", "repo": "notes", "target": "main", "owner": {"id": 2, "name": "Dan"}, "isOwner": true,
 "title": "Add notes", "description": "", "state": "open", "base": "9f1c…", "head": "9f1c…", "saves": 0,
 "createdAt": "2026-11-22T10:00:00.000Z", "updatedAt": "2026-11-22T10:00:00.000Z",
 "status": {"tip": "9f1c…", "targetExists": true, "upToDate": true, "mergeable": true, "conflicts": [],
            "conflictsTruncated": false, "overlaps": [], "overlapsTruncated": false,
            "landable": false, "blockers": ["nothing_to_land"]}}
```

**Save** `POST /api/repos/notes/changes/{id}/saves`

```json
{"expectedHead": "9f1c…", "idempotencyKey": "agent-7-save-1", "message": "Draft notes",
 "operations": [
   {"op": "put", "path": "docs/notes.md", "content": "hello\n"},
   {"op": "put", "path": "bin/run", "contentBase64": "IyEvYmluL3NoCg==", "mode": "executable"},
   {"op": "delete", "path": "old.txt"}]}
```

`201`:

```json
{"change": {"id": "ch_3k…", "head": "4b0e…", "base": "9f1c…", "saves": 1, "status": {"mergeable": true, "overlaps": [
   {"change": "ch_9q…", "title": "Also notes", "owner": {"id": 3, "name": "Carol"}, "paths": ["docs/notes.md"], "pathsTruncated": false}], "…": "…"}},
 "previousHead": "9f1c…", "replayed": false}
```

A head other than `expectedHead` answers `409 stale_head` with `currentHead`;
a change being landed answers `409 landing` (with `retryAfter` when no land is
working on it); a closed one `409 change_closed` with `state`, `landedCommit`
and `head`; someone else's `403 not_owner`.
The same `idempotencyKey` (per repository and caller) with the same body returns
the first answer with `"replayed": true`; with a different body it answers
`409 idempotency_mismatch`. A refused batch changes nothing. Edit errors:
`invalid_path`, `invalid_input`, `not_found` (delete of a missing path),
`path_collision`, `not_a_file`, `unsupported_mode`, `too_large` (413).

**Sync** `POST /api/repos/notes/changes/{id}/sync`

```json
{"expectedHead": "4b0e…", "idempotencyKey": "agent-7-sync-1",
 "resolutions": [{"op": "put", "path": "README.md", "content": "# merged\n"}]}
```

`201`:

```json
{"change": {"id": "ch_3k…", "base": "77aa…", "head": "e01f…", "status": {"upToDate": true, "mergeable": true, "…": "…"}, "…": "…"},
 "previousHead": "4b0e…", "synced": true, "replayed": false}
```

When the base already is the tip the answer is `200` with `"synced": false` and
nothing changes; it is remembered under its key like any other answer. A
conflicting merge without a resolution for every conflicting path answers:

```json
{"error": "2 path(s) conflict with main and 1 have no resolution", "reason": "conflict",
 "conflicts": ["README.md", "src/app.go"], "unresolved": ["src/app.go"]}
```

and changes nothing. Resolutions must cover every conflicting path and may also
name other paths, which a file/directory conflict needs: Git reports the file
moved aside (for example `collision~3fa1…`), and the resolution deletes it and the
directory's files and puts the file back. More than 1000 conflicting paths
answer `409 conflict` with `"conflictsTruncated": true`.

An optional `expectedTip` names the target tip the resolutions were written
against; when the tip is another commit the sync answers
`409 target_moved` with `tip` and changes nothing, so a resolution is never
applied to a merge it wasn't written for. Without it a sync merges whatever the
tip is, as before.

**Land** `POST /api/repos/notes/changes/{id}/land` `{"expectedHead": "4b0e…"}`

`200` `{"change": {"state": "landed", "landedCommit": "c7d2…", "…": "…"}, "commit": "c7d2…", "replayed": false}`.
Landing a change that already landed at that head returns the same with
`"replayed": true`. A land whose branch moved while its record is pending
answers `202` `{"commit": "c7d2…", "recorded": false, "retryAfter": 1}` (see
[what landing guarantees](#what-landing-guarantees)). Refusals: `stale_head`,
`change_closed` (with the `head` that landed), `conflict`, `nothing_to_land`,
`protected_branch`, `review_outdated`, `review_not_ready`, `checks_required`,
`review_changed`, `target_not_found`, `target_moving`, `busy` (a full land queue
without `retryAfter`, or a busy database before the move with it), and
`unavailable` with `retryAfter` (changes stopping, or an outcome Git could not
tell).

**Request a review** `POST /api/repos/notes/changes/{id}/review`
`{"expectedHead": "4b0e…"}`: see [review of a change](#review-of-a-change).

**Abandon** `POST /api/repos/notes/changes/{id}/abandon` (no body): `200` with the
abandoned change, without status:

```json
{"id": "ch_9q…", "repo": "notes", "target": "main", "state": "abandoned", "base": "9f1c…", "head": "5d21…",
 "closedAt": "2026-11-22T10:20:00.000Z", "…": "…"}
```

Repeating it answers the same; a landed change answers `409 change_closed`, one
being landed `409 landing`; someone who is neither the owner nor an
administrator `403 not_owner`.

**Get** `GET /api/repos/notes/changes/{id}`: the change with its status, as in
the create answer, for example after the target moved onto it:

```json
{"id": "ch_3k…", "state": "open", "base": "9f1c…", "head": "4b0e…", "…": "…",
 "status": {"tip": "77aa…", "targetExists": true, "upToDate": false, "mergeable": false, "conflicts": ["README.md"],
            "conflictsTruncated": false, "overlaps": [], "overlapsTruncated": false, "landable": false, "blockers": ["conflict"]}}
```

Landed and abandoned changes carry no `status`.

**List** `GET /api/repos/notes/changes?state=open&target=main&owner=me&limit=50&before=<id>`:
`{"changes": [{"id": "ch_3k…", "state": "open", "status": {"…": "…"}, "…": "…"}], "nextBefore": "ch_…"}`,
newest first, each open change with its status. `state` is `open` (default),
`landed`, `abandoned` or `all`; `limit` 1 to 200; `nextBefore` is `null` on the
last page.

**Index** `GET /api/repos/notes/changes?view=index&target=main`: every open
change on one target as a compact row, plus a summary, for views of thousands of
changes. `target` is required and must be a valid branch name, `state` may only
be `open`, `owner=me` and `before` work as above, and `limit` is 1 to 5,000
(default 5,000). Any other `view` value is ignored, as before:

```json
{"changes": [{"id": "ch_3k…", "target": "main", "owner": {"id": 2, "name": "Dan"}, "isOwner": true, "title": "Add notes",
              "state": "open", "head": "4b0e…", "saves": 1, "createdAt": "…", "updatedAt": "2026-11-22T10:01:00.000Z",
              "touched": 1, "paths": ["docs/notes.md"], "pathsTruncated": false,
              "status": {"upToDate": false, "mergeable": true, "conflictCount": 0, "overlapCount": 1, "landable": true, "blockers": []}}],
 "nextBefore": null,
 "summary": {"target": "main", "open": 1, "landedLastHour": 4,
             "targets": [{"target": "main", "open": 1}, {"target": "release", "open": 2}],
             "files": [{"path": "docs/notes.md", "count": 2, "changes": ["ch_3k…", "ch_9q…"], "truncated": false}], "filesNext": null,
             "landed": [{"id": "ch_77…", "title": "Fix typo", "owner": {"id": 3, "name": "Carol"}, "landedCommit": "c7d2…", "closedAt": "…"}]}}
```

`touched` counts the paths the change's saves and syncs named, `paths` lists the
first 50 of them; `overlapCount` is the number of other open changes on the
target that touched any of them (all of them, where the full status stops at
50). `updatedAt` moves with every save and sync. `summary.targets` covers every
branch with open changes; `landed` lists the 20 most recent lands on the target,
newest first. `summary.files` is one page of the paths two or more open changes
touched, most changes first and then by path, at most 200 per page, each with at
most 200 change IDs; `filesNext` is the cursor for the next page
(`filesAfter=<filesNext>`), `null` on the last.

Three lookups answer from the same touched-path index: `touching=<text>` adds
`touching`, the IDs of open changes whose touched paths contain the text
(ignoring case, including paths past the 50 a row lists); `path=<path>` adds
`pathChanges`, the IDs of open changes that touched exactly that path; and
`files=<text>` limits `summary.files` (and its pages) to shared paths containing
the text. With `limit=1` they cost little beyond the touched-path index.

There is no incremental feed: a view that wants fresh states asks for the whole
index again. On the machine above, an index of 1,000 open changes (one save of
one file each) is about 480 KB and answers in about 10 ms; 5,000 is about
2.4 MB and 50 ms, plus about 0.1 ms per change the first time each change's
paths are diffed after the target moves. A feed that sends only what changed
needs a per-repository change sequence and status invalidation in the engine
([backlog](backlog.md#phase-three-first-git-slice-changes)).

**Diff** `GET /api/repos/notes/changes/{id}/diff` and
`GET /api/repos/notes/changes/{id}/hunks?ids=h1,h2`: what the change alters,
from its base to its head, in the same shape as a pull request's
`/api/prs/{id}/diff` and `/hunks` (renames detected, hunk bodies with `?lines=1`
or by ID, at most 200 per call), with read access. `head=<commit>` on either
answers `409 stale_head` with `currentHead` when the change has moved on, so a
manifest and its hunk bodies always describe the same version:

```json
{"from": "9f1c…", "to": "4b0e…", "adds": 1, "dels": 0, "lines": 1,
 "files": [{"path": "docs/notes.md", "status": "added", "adds": 1, "dels": 0,
            "hunks": [{"id": "5e0a…", "oldStart": 0, "oldLines": 0, "newStart": 1, "newLines": 1, "header": "", "adds": 1, "dels": 0, "count": 1}]}]}
```

It works for landed and abandoned changes too. A diff over 32 MiB or 300,000
lines answers `413 too_large`; parsed diffs are kept in a cache of their own,
bounded at about 128 MiB counting the diff text, 56 bytes per line and 4 KiB per
entry. There is no MCP tool for it; agents read files and changed paths instead.

**Directory** `GET /api/repos/notes/changes/{id}/tree?path=src&at=head`:
`{"revision": "4b0e…", "path": "src", "entries": [{"name": "app.go", "path": "src/app.go", "type": "blob", "mode": "100644", "oid": "…"}], "truncated": false, "status": {"…": "…"}}`.
`at` is `head` (default), `base` or `target` (the target's tip now). Errors:
`path_not_found`, `not_a_tree`, `target_not_found`. With `recursive=true` the
answer has `"recursive": true` and lists every file, symlink and submodule
below `path` (not the directories), in Git's order, up to 100000 entries
(`truncated` beyond); it is what `git ls-tree -r` prints.

**Export** `POST /api/repos/notes/changes/{id}/export`
`{"at": "head", "revision": "4b0e…", "paths": ["src", "README.md"]}` answers
`200` with `Content-Type: application/x-tar`, `Unbottle-Revision` (the commit
read) and `Unbottle-Files` (the number of entries), and streams one tar entry
per file below each path (`""` is everything), in path order, each once. Every
entry carries the PAX records `UNBOTTLE.oid` (the Git blob ID, which the
content hashes to) and `UNBOTTLE.mode` (`100644` or `100755`). A symlink, a
submodule or a file over 64 MiB is an empty entry with `UNBOTTLE.skipped`
(`symlink`, `submodule` or `too_large`, the last with `UNBOTTLE.size`).
`revision` is optional: when given and `at` now names another commit, the
answer is `409 revision_moved` with `revision`. A missing path answers
`404 path_not_found` with `paths`, before anything is streamed; a failure while
streaming cuts the connection, so a client sees a truncated archive, never a
short one. This route is REST only: an MCP result can't carry an archive.

**Conflicts** `GET /api/repos/notes/changes/{id}/conflicts`: for an open
change, the merge of its base, the target's tip now and its head:

```json
{"base": "9f1c…", "head": "4b0e…", "tip": "77aa…", "upToDate": false, "truncated": false, "conflicts": [
  {"path": "README.md",
   "base": {"type": "blob", "mode": "100644", "oid": "…"},
   "head": {"type": "blob", "mode": "100644", "oid": "…"},
   "target": {"type": "blob", "mode": "100644", "oid": "…"},
   "merged": {"type": "blob", "mode": "100644", "oid": "…", "size": 82, "truncated": false,
              "text": "<<<<<<< target main at 77aa…\n# carol\n=======\n# dan\n>>>>>>> change ch_3k… at 4b0e…\n"}}]}
```

`base`, `head` and `target` are each side's entry at the path (`null` where the
path doesn't exist there); `merged` is what Git's merge left there, with the
marker labels rewritten from commit IDs to `target <branch> at <tip>` and
`change <id> at <head>`, and `text` only when that is text of at most 1 MiB
(8 MiB for the whole answer, `truncated` beyond). Up to 500 conflicting paths
(`truncated` beyond). An up-to-date or cleanly merging change answers an empty
list; a closed one `409 change_closed`.

**Files** `GET /api/repos/notes/changes/{id}/files?path=README.md&path=bin/logo.png&at=head`:

```json
{"revision": "4b0e…", "status": {"…": "…"}, "files": [
  {"path": "README.md", "kind": "text", "mode": "100644", "oid": "…", "size": 9, "text": "# notes\n", "truncated": false},
  {"path": "bin/logo.png", "kind": "binary", "mode": "100644", "oid": "…", "size": 120, "contentBase64": "iVBOR…", "truncated": false},
  {"path": "missing.txt", "truncated": false, "error": "path_not_found"}]}
```

Symlinks return `target`, submodules only their metadata, and files over 1 MiB
(or beyond the 8 MiB budget) return metadata with `"truncated": true`.

**Changed paths** `GET /api/repos/notes/changes/{id}/changed`:
`{"base": "9f1c…", "head": "4b0e…", "paths": [{"path": "docs/notes.md", "status": "added", "newMode": "100644", "newOid": "…"}], "truncated": false, "status": {"…": "…"}}`,
with each path's `status` `added`, `modified` or `deleted`.

**Capabilities** `GET /api/changes`: `{"enabled": true, "limits": {"…": "…"}}`.

## Web

With changes on, every repository hosted by Unbottle with Unbottle's own access
grants has a **Changes** tab beside Code, History and Branches. With changes
off there is no tab, and its pages show the same not-found page as any unknown
address; a member without a grant gets the repository's usual not-found.

- **Changes** (`/repos/{repo}/changes`) lists the open changes on one target
  branch (the default branch first; a picker lists the others with open
  changes), most recently saved first. A summary line counts the open changes,
  those that cannot land right now and the lands of the last hour. Each row
  shows its state in words (Ready to land, Conflicts with main, Nothing to land
  yet, Blocked by branch protection, Waiting for required checks), title, owner, files touched, overlapping
  changes and when it was last saved. Filters: all, mine, cannot land,
  overlapping, and text over titles and touched paths (asking the server for
  paths past the 50 a row lists). **By file** lists the paths more than one
  open change touches, busiest first, loading further pages as the reader
  scrolls; its search asks the server, so every shared path can be reached, and
  **List all** shows exactly the changes that touched one path. Past 100,000
  open changes the list shows the most recently created ones and says so.
  Recently landed changes link to their commit in History.
- **A change** (`/repos/{repo}/changes/{id}`) shows its state, owner, target,
  one sentence on where it stands against the target (with the conflicting
  paths), the description (Markdown, sanitised as on pull requests), the other
  open changes it overlaps and their shared paths, and its diff in the pull
  request diff viewer without comments, viewed marks or suggestions. A landed
  change links to its commit; an abandoned one says when it was abandoned (not
  by whom: the API doesn't say). When the target's protection rule requires
  checks, each one is listed under that sentence with its state on the
  current version, and the Land confirmation lists the ones not passed yet.
  Writers see **Land** (with a confirmation that
  names the branch and the version; the outcome or the reason it could not land
  appears in place) and, as the access table allows, **Abandon**.

What Land lands: the version whose diff is on screen; until a diff is on screen
(while it loads, or while it is being fetched again) Land is not offered. If an agent saved again
meanwhile, the land is refused with `stale_head` and the page shows the newer
version. If the current version's diff can't be shown (for example it is over
the diff limits), the page says so above the diff that is still on screen and
names both versions; Land then names the current version, says its diff isn't
shown, and stays disabled until the reader ticks "Land … without seeing its
diff here". A reader never lands a version they haven't seen without being told.

Both pages follow the server without a reload. The list asks for the whole
index (above) again on a `changes` event and on a poll, spaced by the index's
size: every 5 seconds up to 1,000 open changes, 5 more seconds per further
thousand, at most every 30 seconds, events included; a change page refreshes at
most once a second and polls every 4 seconds (saves publish no event), so a
required check reported as passed makes the change ready to land on screen
within one poll. No read
from either page leaves while the tab is hidden, whatever asks for it (a
scheduled refresh, an event, the network coming back, or a lookup that follows a
refresh which finished after the tab was hidden); it goes when the tab is shown. The list
renders only the rows on screen and keeps the reader's place in a change's diff
when a save adds files above it or rewrites the hunk being read (then it stays
at the same place in that file).

A change page also has a **Checks** section: what agents reported on its
current head, with findings in its diff, and the latest results for earlier
heads marked as earlier. See [checks](checks.md).

The browser cannot create, edit or sync a change.

**Review.** On a change's page its owner, with write access, sees **Request
review** while the change has no open review, and **Update review** once it has
moved since the revision the review shows ("3 saves newer than the review"); the
request names the head on screen, so it captures the version the owner sees,
and a newer save meanwhile is refused with `stale_head` and the page reloads. A
change with a review links to it. On the review page, a pull request that a
change backs says so in its review bar with a link back to the change, says
when the change has moved since the revision shown, and its merge control lands
the change through the queue, showing the queue's outcome or refusal in place.

## MCP tools

The `/mcp` endpoint has one tool per operation. Each runs the REST handler with
the caller's identity, so access, limits and answers are identical: a tool's
result is the REST answer's JSON, and a refusal is an error result whose text is
the REST error body (`error`, `reason`, `status` and the same extra fields, such
as `conflicts`, `unresolved` or `currentHead`). Internal errors are logged and
answered as `{"error": "internal error (request …)", "reason": "internal", "status": 500}`,
as REST does. `create_change`, `save_change` and `sync_change` answer a busy
database as REST does, with the error result
`{"error": "…", "reason": "busy", "status": 503, "retryAfter": 1}`: call the
tool again with the same arguments. A retry with the same idempotency key
replays across REST and MCP. `land_change` answers as REST does: a busy error
result before the move, and a successful result with `"recorded": false` once
the branch has moved.
`save_change` and `sync_change` hand the caller's argument bytes to the REST
handler unchanged, so the 32 MiB limit counts the same bytes on both surfaces;
the REST body may therefore also name `repo` and `change`, which must match the
URL.

| tool | arguments | answer |
|---|---|---|
| `create_change` | `repo`, `title`, `target`?, `description`? | the change with its status |
| `get_change` | `repo`, `change` | the change with its status |
| `list_changes` | `repo`, `state`?, `target`?, `mine`? (REST `owner=me`), `limit`?, `before`? | `{"changes": [...], "nextBefore": …}` |
| `list_change_tree` | `repo`, `change`, `path`?, `at`?, `recursive`? | the directory answer |
| `get_change_conflicts` | `repo`, `change` | the conflicts answer |
| `read_change_files` | `repo`, `change`, `paths` (list), `at`? | the files answer |
| `list_changed_paths` | `repo`, `change` | the changed-paths answer |
| `save_change` | `repo`, `change`, `expectedHead`, `idempotencyKey`, `operations`, `message`? | the save answer |
| `sync_change` | `repo`, `change`, `expectedHead`, `idempotencyKey`, `resolutions`?, `expectedTip`? | the sync answer |
| `land_change` | `repo`, `change`, `expectedHead` | the land answer |
| `request_change_review` | `repo`, `change`, `expectedHead` | the review answer |
| `abandon_change` | `repo`, `change` | the abandoned change |
| `list_change_checks` | `repo`, `change` | the change's [checks](checks.md) per head |

Each call below is followed by its answer (`"…"` marks fields left out; they
are the same as in the REST examples above).

```json
{"name": "create_change", "arguments": {"repo": "notes", "title": "Add notes", "target": "main"}}
{"id": "ch_3k…", "state": "open", "base": "9f1c…", "head": "9f1c…", "status": {"landable": false, "blockers": ["nothing_to_land"], "…": "…"}, "…": "…"}
```

```json
{"name": "get_change", "arguments": {"repo": "notes", "change": "ch_3k…"}}
{"id": "ch_3k…", "state": "open", "head": "4b0e…", "status": {"mergeable": false, "conflicts": ["README.md"], "blockers": ["conflict"], "…": "…"}, "…": "…"}
```

```json
{"name": "list_changes", "arguments": {"repo": "notes", "mine": true, "limit": 2}}
{"changes": [{"id": "ch_3k…", "state": "open", "status": {"…": "…"}, "…": "…"}, {"id": "ch_9q…", "…": "…"}], "nextBefore": "ch_9q…"}
```

```json
{"name": "list_change_tree", "arguments": {"repo": "notes", "change": "ch_3k…", "path": "src"}}
{"revision": "4b0e…", "path": "src", "entries": [{"name": "app.go", "path": "src/app.go", "type": "blob", "mode": "100644", "oid": "…"}], "truncated": false, "status": {"…": "…"}}
```

```json
{"name": "read_change_files", "arguments": {"repo": "notes", "change": "ch_3k…", "paths": ["README.md"], "at": "target"}}
{"revision": "77aa…", "files": [{"path": "README.md", "kind": "text", "mode": "100644", "oid": "…", "size": 9, "text": "# carol\n", "truncated": false}], "status": {"…": "…"}}
```

```json
{"name": "list_changed_paths", "arguments": {"repo": "notes", "change": "ch_3k…"}}
{"base": "9f1c…", "head": "4b0e…", "paths": [{"path": "docs/notes.md", "status": "added", "newMode": "100644", "newOid": "…"}], "truncated": false, "status": {"…": "…"}}
```

```json
{"name": "save_change", "arguments": {"repo": "notes", "change": "ch_3k…", "expectedHead": "9f1c…", "idempotencyKey": "agent-7-save-1",
 "operations": [{"op": "put", "path": "docs/notes.md", "content": "hello\n"}]}}
{"change": {"id": "ch_3k…", "head": "4b0e…", "status": {"mergeable": true, "overlaps": [], "…": "…"}, "…": "…"}, "previousHead": "9f1c…", "replayed": false}
```

```json
{"name": "sync_change", "arguments": {"repo": "notes", "change": "ch_3k…", "expectedHead": "4b0e…", "idempotencyKey": "agent-7-sync-2",
 "resolutions": [{"op": "put", "path": "README.md", "content": "# both\n"}]}}
{"change": {"id": "ch_3k…", "head": "e01f…", "base": "77aa…", "status": {"mergeable": true, "…": "…"}, "…": "…"}, "previousHead": "4b0e…", "synced": true, "replayed": false}
```

```json
{"name": "land_change", "arguments": {"repo": "notes", "change": "ch_3k…", "expectedHead": "e01f…"}}
{"change": {"id": "ch_3k…", "state": "landed", "landedCommit": "c7d2…", "…": "…"}, "commit": "c7d2…", "replayed": false}
```

```json
{"name": "abandon_change", "arguments": {"repo": "notes", "change": "ch_9q…"}}
{"id": "ch_9q…", "state": "abandoned", "closedAt": "2026-11-22T10:20:00.000Z", "…": "…"}
```

A refused call is an error result, for example a land that conflicts:

```json
{"error": "1 path(s) conflict with main; sync the change first", "reason": "conflict", "status": 409,
 "conflicts": ["README.md"], "conflictsTruncated": false, "tip": "77aa…"}
```

A typical agent loop: `create_change`, `read_change_files`, `save_change`
repeatedly (watching `status`), `sync_change` when the status says it no longer
merges, then `land_change`.

## Load measurements

`unbottle-changes-load` (in `server/cmd/unbottle-changes-load`) drives a running
server over HTTP with one API token. N agents start at once; each creates a
change, makes K saves to its own file, reads the change's status and lands it.
A share of the agents (`-shared`, default 5%) also writes one of four shared
files in its first save, so all but the first lander of each shared file get a
conflict. `-think` adds a randomised pause (±50%) before every save, the status
read and the land. `-setup N` first creates the repository and pushes N files.
It prints throughput over each operation's active window and the median, 95th
and 99th percentile latency for creates, saves, status reads and lands, with
conflict, replay, retry and error counts.

Machine: AMD Ryzen 9 5900X (12 cores, 24 threads), 32 GiB RAM, NVMe SSD, btrfs,
Linux 7.2, Go 1.26.6, Git 2.56.1. One `unbottle` process in WorkOS mode
(against `unbottle-fakeworkos` on loopback) with `UNBOTTLE_CHANGES=on` and
default settings; the load tool on the same machine; a hosted repository of
5,002 files in 500 directories.

```sh
unbottle-changes-load -url http://127.0.0.1:7521 -token "$TOKEN" -repo load -setup 5000 -agents 1 -saves 1
unbottle-changes-load -url http://127.0.0.1:7521 -token "$TOKEN" -repo load -agents 100 -saves 5
unbottle-changes-load -url http://127.0.0.1:7521 -token "$TOKEN" -repo load -agents 1000 -saves 5
unbottle-changes-load -url http://127.0.0.1:7521 -token "$TOKEN" -repo load -agents 1000 -saves 5 -think 1500ms
```

| run | op | count | per second | p50 ms | p95 ms | p99 ms |
|---|---|---|---|---|---|---|
| 100 agents, no pause | save | 500 | 963 | 72 | 120 | 148 |
| | status | 100 | 390 | 41 | 75 | 111 |
| | land | 100 | 183 | 208 | 334 | 340 |
| 1,000 agents, no pause | save | 5000 | 675 | 1112 | 1854 | 2232 |
| | status | 1000 | 216 | 661 | 1266 | 1507 |
| | land | 1000 | 128 | 2358 | 4127 | 4301 |
| 1,000 agents, 1.5 s pause | save | 5000 | 522 | 12 | 61 | 127 |
| | status | 1000 | 172 | 4 | 12 | 24 |
| | land | 1000 | 136 | 1005 | 1656 | 1698 |

Every run had 0 errors; the only refused lands were the expected shared-file
conflicts (1 at 100 agents, 46 at 1,000). All lands of a run target the same
branch. The runs follow one another on one fresh server, in the order shown.

Reading them:

- Saves saturate at about 675 per second with 1,000 agents saving back to
  back; the 95th percentile of about 1.9 s is queueing (1,000 requests in flight
  at that rate wait more than a second), not the work of one save. At the
  expected rate of about 500 saves per second (the 1.5 s pause) the 95th
  percentile is 61 ms on a fresh database.
- **Sustained load.** The 1.5 s-pause run repeated 12 times back to back on
  one fresh server (about 3 minutes, 60,000 saves and 12,000 land attempts of
  which 552 conflict and stay open, leaving 11,448 landed), three times before
  and three times after the fix below, without Litestream, in the order before,
  before, after, before, after, after over about 45 minutes. Each cell is the
  range across the three runs of the median of three consecutive intervals:

  | save, ms | intervals 1-3 | 4-6 | 7-9 | 10-12 |
  |---|---|---|---|---|
  | before: p50 | 10-13 | 21-26 | 119-152 | 205-312 |
  | before: p95 | 45-218 | 116-200 | 276-488 | 379-786 |
  | before: p99 | 118-310 | 196-406 | 362-675 | 496-1031 |
  | after: p50 | 6-7 | 6-7 | 7-11 | 6-8 |
  | after: p95 | 24-39 | 22-52 | 23-404 | 98-217 |
  | after: p99 | 47-392 | 49-201 | 53-623 | 273-373 |

  Saves held 406 to 526 per second in every interval. Lands are dominated by
  waiting in the branch's queue (every agent lands at about the same moment):
  the same three-interval medians of their 95th percentile were 1.5 to 2.6 s
  before and 1.8 to 4.1 s after, single intervals peaking at 4.6 s before and
  4.8 s after, and in every run higher in the last three intervals than in the
  first three. The worst single save was 2.4 s both before and after; before
  the fix the median of the worst save per interval also rose from 0.8-1.0 s in
  the first three intervals to 1.5-2.1 s in the last three. The machine was
  shared with other builds throughout.

  The cause was the overlap query, which runs inside every save's write
  transaction: without statistics SQLite read it from the (repository, branch)
  end of the touched-paths index, visiting every path of every open change on
  the branch, so each save grew slower as conflicting changes accumulated and
  SQLite's single writer saturated. It now starts from the change's own paths
  and looks each one up in that index; the work is one indexed lookup per path
  the change touched plus the changes that share that path, which a shared
  file touched by many open changes still makes larger.

  The write-ahead log was not the cause. Sampled once a second without
  Litestream, it restarted 53 to 63 times in each three-minute run, before and
  after alike, the checkpoint was never seen more than about 2,100 frames
  behind the log's end, and the file's high-water mark stayed between 93 and
  118 MB. On a server degraded by the old query, one more interval gave a p95
  of 636 ms; after a truncating checkpoint it gave 901 ms, and after a process
  restart on the same data 1,009 ms.
- **API-token use recorded once a minute.** Every API-token request used to
  write the token's `last_used_at`, taking SQLite's single write lock. It is now
  written at most once a minute per token by each server process, off the
  request's path, and only ever forward; the settings screen shows "just now"
  for anything under a minute. Expiry, revocation, the user, the tenant and the
  membership are still checked on every request. The write is best-effort: if
  the process stops before it commits, or it fails, the token keeps its
  previous value (empty for a token's first use) until its next use a minute
  later. If the server's clock steps back, a value recorded ahead of it stays
  until the server's clock passes it; the screen measures it against the
  browser's clock. The figures below were
  measured on `c2af540`, which wrote once a minute keyed by the token's row;
  the later changes key the write by the token's hash and stop redundant
  attempts within the minute, so they can only remove writes. The same
  procedure as above, three runs before and three after in the order before,
  after, before, after, before, after, without Litestream:

  | save, ms | intervals 1-3 | 4-6 | 7-9 | 10-12 |
  |---|---|---|---|---|
  | before: p50 | 6 | 7-8 | 7-9 | 6-19 |
  | before: p95 | 21-23 | 22-142 | 22-380 | 93-589 |
  | before: p99 | 41-58 | 43-219 | 43-598 | 185-885 |
  | after: p50 | 5-6 | 6-7 | 6-7 | 8 |
  | after: p95 | 16-24 | 21-28 | 34-107 | 173-276 |
  | after: p99 | 36-79 | 58-110 | 122-205 | 266-498 |

  | per run | before | after |
  |---|---|---|
  | waits for one of the 8 database connections | 341,000-458,000 | 296,000-323,000 |
  | time spent in those waits, summed over requests | 6,200-10,000 s | 5,300-6,700 s |
  | worst single save | 2.9 s | 2.3 s |
  | land 95th percentile, three-interval medians | 1.4-3.1 s | 1.3-3.0 s |

  The two connection rows are deltas of the pool's counters between the first
  and last five-second samples of each run (which cover all but the first 3.5-4
  and the last 0.6-4.6 seconds).

  Saves held 396 to 524 per second throughout. Comparing the three-run
  averages, connection waits fell by 22% and the time spent in them by 24%, and
  the late-run save tail narrowed. The counters are for the whole pool, not per
  query, so they do not show which reads make up the remaining waiting.
- **With Litestream 0.5.2, the version `deploy/compose.yml` runs, the
  write-ahead log kept growing under this load.** In one run each before and
  after the fix with Litestream replicating to a local file replica, the log
  restarted once (at startup) and grew by 542 and 621 MB a minute to about
  1.87 GB, in 3 min 25 s before the fix and 2 min 59 s after. Replication stayed intact: the restored replica passed
  `integrity_check` and matched the live database's row counts. In 0.5.2 the
  periodic checkpoint in Litestream's sync loop is commented out, and Litestream
  holds a read transaction so that the application's own automatic checkpoint
  can't restart the log. In the Litestream run after the fix the
  three-interval medians of the save 95th percentile were 21 to 28 ms, with one
  interval at 849 ms; before the fix those medians reached 825 and 919 ms in
  the last six intervals, with one interval at 1,732 ms. Litestream 0.5.18, in
  one run, kept the log at about 31 MB at most, but the save 95th percentile
  rose from 82-123 ms in its first three intervals to 657-1,313 ms in most later
  ones, so changing the Litestream version or its checkpoint settings is a
  separate, measured change.
- Where a save's time goes: the server uses one to six of the 24 cores.
  Requests wait for the database's 8 SQLite connections; in a block profile
  about 99% of waiting is for a connection, about half of it while
  authenticating the API token, which every API route shares. The rest is
  the change row, the status (merge, protection) and the write transaction,
  which also reads the overlaps so that two concurrent saves of one path see
  each other. Writing objects in-process cost 22% of CPU until the zlib
  compressors were pooled.
- Lands run one at a time per branch, about 8 ms each at saturation (128 per
  second): authenticating the caller again, the merge, the commit, the copy into
  the repository's store, the intent transaction and the final transaction under
  the ref lock, the last two queueing for SQLite's single writer behind the
  saves. Land latency is the time waiting in the branch's queue: in these runs
  every agent lands at about the same moment.
- Disk: each status check that needs a merge writes the merged trees into the
  changes store, and each save writes the trees along its path. With 1,000 files
  in one directory that is about 40 KB per save; 25,000 saves left about 1 GB of
  loose objects, which nothing cleans up yet.

### A database too busy to take a write

A writer that holds SQLite's lock longer than the 5-second wait (a stalled disk,
or a machine loaded far past its cores) makes a create, save or sync answer
`503 busy`.
These measurements check whether the server should also retry inside the
request before answering.

A second process took the write lock for 6 or 12 seconds, then released it for
6 seconds, throughout a run of 1,000 agents with 5 saves each and no pause, on
a fresh server and a 5,002-file repository. The two builds compared were made
from an earlier version of this change (commit `2e93308`, kept on the branch
`archive/busy-database-all-routes`), which also answered `busy` on lands:
- one that answers `busy` and leaves the retry to the client;
- a variant that tried the transaction's start up to three times before
  answering.

The load tool sends a `busy` answer again after `Retry-After`. The machine was
shared with other work (load 20 to 67), so these are single runs, and a stall
falls on a different phase in each.

| stall | build | wall s | saves per s | land p99 ms | land max ms | busy answers | errors |
|---|---|---|---|---|---|---|---|
| none | answer busy | 31.1 | 233 | 8,584 | 8,660 | 0 | 0 |
| 6 s | answer busy | 21.1 | 1,152 | 11,488 | 11,874 | 5 | 0 |
| 6 s | retry inside | 21.1 | 1,110 | 11,328 | 11,697 | 1 | 0 |
| 12 s | answer busy | 33.7 | 277 | 13,862 | 14,584 | 32 | 0 |
| 12 s | retry inside | 33.5 | 1,202 | 17,978 | 18,647 | 2 | 0 |

- The two builds take the same time, because requests queue for one of the
  eight database connections, not at the lock. Only the few already waiting
  inside SQLite reach the 5-second limit, so `busy` answers are rare: 5 to 32
  in about 8,000 requests.
- Retrying inside the request held up the land queue: lands of one branch run
  one after another, so a land that keeps waiting delays every land behind it.
  Its land p99 was about 4 seconds longer with 12-second stalls.
- A request that waits three times as long also hides the overload from the
  client and comes closer to client timeouts. So the server waits once, then
  answers `busy` with `Retry-After`, and the client decides.

## Not built yet

- No automatic review update: a review shows a newer state only when the owner
  asks again.
- No editing, creating or syncing in the browser.
- No incremental feed for views: the Changes tab refetches the whole index.
- No watching of other writers in a directory: one writer per change (its
  owner), and `unbottle change` stops when the change moves under it.
- No virtual filesystem: a directory holds real copies of the files brought
  down.
- No parallelism across lands of one branch: about 170 lands per second per
  branch on the machine above. Different branches have separate queues.
- No retry of a failed pull-request refresh after a land other than the next
  land of that branch or the next start, as for pushes.
- No clean-up of old change objects: saves of abandoned and landed changes stay
  in the changes store. Do not prune the repository's own store either: change
  bases are borrowed from it.
- No private changes: everyone who can read the repository sees every change.
- No [secret files](secret-files.md) in a change directory: they are pulled next to it.
- SHA-1 repositories only.
