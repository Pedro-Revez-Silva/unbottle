# Testing Unbottle

The Go suite covers the diff engine, walkthroughs, access control, GitHub review
and comment integration, media processing, MCP, setup, health checks, logging and
backups. Integration tests use `server/internal/api/ghfake`, not github.com.

The opt-in [Continuous Lab](continuous-lab.md) adds tests in
`server/internal/continuous`, `server/internal/api/lab*_test.go`,
`continuous_parent_acceptance_test.go`, and `cli/cmd/unbottle/lab*_test.go`.
They cover immutable source objects, atomic expected-head saves and idempotent
retries, private/shared visibility across users and tenants, declared checkpoint
dependencies, chronological concurrent integration, retained conflicts and explicit
rebase, frozen candidates, server validation and release promotion. Fault tests
check object/metadata boundaries, missing content, transaction rollback and restart.
The configured validator runs declarative rules, not arbitrary build commands.

Placing line comments written on earlier revisions is covered by
`server/internal/api/comment_placement_test.go`: for generated edits between two
revisions, every placed line has exactly the text it was written on (a
whitespace-only change does not place) and every unplaced line is one the
difference changes or removes; a shifted line and a line inside a changed hunk
follow their text; a rename is followed; a deleted file, the left side and an
unreadable revision are reported for that comment only; a comment on the shown
revision and a reply carry no placement; and one request does at most 16 new
pieces of Git work. A path that isn't valid UTF-8 is never placed, and a changed
line in a renamed file names the file on screen. `web/unit/placement.test.ts`
covers where the page draws each outcome, including the three ways the page used
to draw an earlier comment at its stored line number (same hunk shifted, hunk
changed, no hunk at that line), comments read before a push, a return to the
comment's own revision and a renamed file's count; and
`web/e2e/comments-follow-code.spec.ts` the three outcomes a reader sees.

Publishing a review's pending comments is covered by
`server/internal/api/pending_comment_revision_test.go`: a comment written on one
revision and submitted after the PR moved keeps that revision, path, line and side
in Unbottle and on GitHub; a review whose comments were all written on the
submitted head queues the same jobs and payloads as before; a review mixing both
sends each on its own commit; an unlinked PR keeps the revision too; a pending
comment with no recorded revision is published on the submitted head; an
earlier-revision comment without a sync marker reaches GitHub once after a lost
answer and a restart; discarding an accepted but unconfirmed review keeps it; and
one whose commit left the PR becomes a linked conversation comment naming that
revision.

PR text revisions are covered by `server/internal/api/pr_text_revision_test.go`
and `server/internal/db/migrate23_test.go`: the revision rises on every title or
description write and on nothing else, including a rename imported from GitHub, a
change review rewriting the text and an older binary's write after a rollback; a
stale `expectedTextRevision` is refused with the current text; of concurrent
edits from one revision exactly one wins; a request without a revision still
writes, and only the fields it names; an edit still mirrors to GitHub when another
writer's identical edit was discarded, and mirrors only the fields that differ from
what it loaded; and lists and the inbox carry the revision.

[Changes](changes.md) are covered by `server/internal/api/changes*_test.go` and
`server/internal/db/migrate18_test.go`: trees built by random saves compared
with real Git's, save semantics and limits, merge and overlap status, sync with
and without resolutions, landing and its recovery, a failed object copy, an
authorization matrix over every route and MCP tool, hundreds of concurrent
agents (run with `-race`) including a racing `git push`, and coalesced PR
refreshes. `TestChangeConcurrentAgents` runs in two phases. In the first, 300
agents create, save and sync with the database's write lock held past its wait;
the busy answers are sent again and each save applies exactly once. All of that
phase's busy answers may fall on creates, and its syncs change nothing, because
the target doesn't move. The REST and MCP busy tests cover a sync that moves
the head. In the second phase, every change lands once, without a busy
database. `busy_test.go` holds the lock while a create, a save and a sync are
sent. Over REST each answers `503 busy` with a `Retry-After` header and stores
nothing; the same request sent again applies once, and a third copy of the
save or sync replays. Over MCP each tool answers a busy error with `retryAfter`,
and stores nothing (no created change, no save), and called again applies
once. A create whose read-back after its commit meets
an exclusive lock answers `500` as before, never `busy`, with exactly one
change. A create sent while seven of the pool's eight connections are taken
answers `201` within two seconds. `cli/cmd/unbottle/busy_test.go` checks three things:
`unbottle change save` sends a busy save again by itself; a server that stays
busy gives exit 75 with the save kept for the next command; and `watch` keeps a
journaled save through busy answers from its first round and saves it once,
with the same key, when the server recovers. Two more tests: a `sync -take`
through a busy server exits 75 and applies nothing, and the next `sync -take`
(identical, with reversed choices for one path, or with another spelling of
the path) reports the replay with exit 3 and `takeIgnored`, leaving the
journaled sync applied once under one key; and a `busy` answer with no `retryAfter` (the land queue's own) is
sent once and exits 1, as on `main`. `server/internal/changes/verdict_test.go` checks the status shortcut
against `git merge-tree` on random trees and on named cases (file and directory
swaps, string-prefix paths, mode-only changes, deletions, renames, empty
directories). `changes_view_test.go` covers the index view (states, overlaps,
paging shared paths through ties and long names, the path lookups) and the
change diff (added, modified, deleted and renamed files, limits, the head pin).
`change_review_test.go` covers the review of a change: a request captures one
commit (the change's tree on its base) whose diff equals the change's diff,
later saves leave it untouched and an update records a second revision whose
"changes since your review" is exactly the saves in between; line comments,
replies, resolution, a pending review and a verdict at the head, an accepted
walkthrough proposal and media, through REST and the MCP review tools; lands
under a one-approval rule (unapproved, approved, saved after review, an approval
at an older revision, no review at all); the review page's merge landing through
the queue, with its conflict and nothing-to-land outcomes; every refusal of what
doesn't apply; abandoning, closing and asking again; a copy that fails halfway
leaving the PR and its ref where they were; invisibility to published-view,
public and other-workspace callers, over Git and in the published copy; and,
with `-race`, review updates racing saves and two lands racing a review update.
`server/internal/db/migrate20_test.go` covers the migration.
`server/cmd/unbottle-changes-load` measures a running server.

`web/e2e/review-actions-wait.spec.ts` checks that a verdict, a merge or a land is
offered only when the changed lines of the range on screen have loaded: with a
line batch failing on an ordinary PR, on a PR that reviews a change, and with the
walkthrough failing on first load, the actions stay disabled, the page shows the
failure with a Retry, nothing is recorded on the server, and after a successful
Retry the kept draft is submitted at the head on screen. A revision the
walkthrough doesn't place shows no checks pill until the Retry places it. A
binary, a pure rename and a mode-only comparison count as shown only once the
walkthrough places each file. When a push lands and the status refresh then
fails, the native and GitHub merge dialogs say the status is for an earlier
revision and show the error, and Check again enables merge and auto-merge for the
new one. A failed first status read says why Merge isn't offered, on a
GitHub-linked and a hosted pull request, and Check again brings it back. Each of
those Check again buttons reads the status only: with the PR's details made to
fail, none starts a read of them and the verdict draft is intact. A status for a
newer head than the page shows points at the page's Refresh instead.

`web/e2e/changes.spec.ts` drives the Changes tab against the real server with
`UNBOTTLE_CHANGES=on`, creating changes through the API: each state in words,
overlaps on both rows and by file, the target picker and filters; By file
reaching every shared path past its first page, through ties and long names; a
create, save, land and abandon appearing without a reload, refreshes spaced
even under a burst of events, and no request while the tab is hidden, including
after a refresh that started visible and finished hidden (list, By file, exact
path); the
change page's sentence for each state, Markdown description, diff of added,
modified and deleted files, overlaps, landed commit and its place in the diff
kept across saves; Land moving the branch (checked with `git ls-remote`), a
refused land leaving it alone, a newer save refusing a land of the version on
screen, a version whose diff can't be shown landing only after acknowledgement,
Abandon; readers, members without a grant and the feature turned off; 1,000
open changes (`UNBOTTLE_CHANGES_SCALE` changes the number) within a time budget
and with a bounded DOM; and phone width with long paths, titles and branch
names. `web/unit/changes-live.test.ts` checks the refresh spacing and how live
updates are coalesced and paused.

[Checks](checks.md) are covered by `server/internal/api/checks_test.go` and
`server/internal/db/migrate21_test.go`: reporting and reading over REST and
MCP, `running` then `passed`, a second report replacing the first with both in
the history, every limit and the history kept per name; a hosted PR's status
carrying the checks of the revision shown and not another's, with a range, a
deleted line's side and a path outside the diff, a failing one not blocking the
merge, and the earlier results marked after a new revision, and the agent context naming them earlier; a change's
checks for its current head and the earlier one after a save, and its heads
after a sync stopping at the commit it was created on; the annotations allowed
per commit; an authorization matrix over every route and tool (no grant,
read-only, writer, administrator, another workspace, a published-view member
and an anonymous caller). `TestGitHubReviewFlow` checks that a GitHub-linked
repository's status has both sources, each labelled, with concurrent views
under `-race`.
`cli/cmd/unbottle/check_test.go` reports from a change directory and a folder
below it, keeps every field in `-json`, and says when the directory is behind
its change. `web/unit/annotations.test.ts` places findings on
diff lines (an added line, a range, the old side, a renamed file, a path not in
the diff), and `server/internal/api/comment_head_test.go` refuses a line comment written on
an earlier head. `TestCheckOnAChangeUnderReview` covers a PR that reviews a
change: checks on its captured revisions and on the change's heads, and both
marked earlier after the review and the change move. `web/e2e/checks.spec.ts`
holds the page's own PR request while a new head is pushed: findings for that
head are not drawn on the diff still on screen, a comment written there is
refused, and after the page catches up the finding and a new comment sit on the
new head's line. It also checks the review page's checks pill,
list and inline findings arriving live, a new revision marking them earlier and
a passing report; the change page's Checks section and findings in its diff;
and the GitHub and Unbottle labels on a GitHub-linked PR.

[Required checks](checks.md#required-checks) are covered by
`server/internal/api/required_checks_test.go` and
`server/internal/db/migrate24_test.go`. The rule is set, read (REST and the
repository's detail), kept by an update that does not name it, cleared, bounded
(21 names, an invalid or too long name, a name given twice) and audited, and
only administrators change it. Every way a branch moves (a merge commit, a squash
and a fast-forward of a PR, a land with and without a review, a Git push, a
bundle import and creating a branch through the API) is refused while a required
check is missing, `running`, `failed`, `neutral`, `skipped`, or `passed` and
then replaced by a `failed`, and `passed` only on another commit (a PR's earlier
head, a change's earlier head, the pushed tip's parent, or the branch's old tip as
a merge's second parent), which reads as no passing result; each refusal names every unmet required check
with its state and no commit, the structured `requiredChecks` gives each
report's commit, the PR's status and the change's status (and the changes
index) say the same before anyone tries, and the move is accepted once all have
passed on the right commit. A failing report committed between the request and
the branch moving (sent from a stage hook, for a push, a merge and a land)
refuses the move. A change without a review lands on a rule that requires only
checks and is refused on one that also requires approvals, with the message
asking for a review. On a reviewed change a pass on the captured revision counts,
a pass on the change's head counts, the newest of the two decides, and after a
save neither counts until the review is updated and the check reported again.
A protection edit whose author stops being an administrator before it is
stored is refused; a push refusal names all 20 longest required checks in full;
a PR whose head branch a land moved shows the checks of the new tip before the
PR is refreshed; an outdated review shows the change head's checks, also when an
older failure and a pass on the captured revision came before; a refusal from
either land route and the PR status name no commit, while the structured list
gives the commit a report sits on (a pass on the change head and a failure on
the captured revision); readiness reports interleaved between its reads never combine into a
state that did not exist; and
`review_not_ready` names the required checks too. Without required checks
(no rule, or a rule that requires none) the PR status while its head branch moved,
a change's status and the index carry no `requiredChecks`, and a land, a push
and a merge go through as before. MCP's `get_change`, `land_change` and `get_status` carry the same states; the
published view and anonymous callers see no rules; GitHub-linked repositories
take no rule. `cli/cmd/unbottle/required_checks_test.go` runs the real server
and CLI: `change status` lists each required check, `change land` is refused
naming them, and lands once they pass; a plain `change land` refused with
`review_not_ready` prints one line per unmet required check. `web/e2e/checks.spec.ts` sets the rule in
the branch protection settings, and shows the merge dialog, a reviewed change's
land dialog and the change page naming the missing checks, then a report arriving
live (the change page within its poll), each result with the commit it came
from, and the action becoming available; with the event stream blocked, a merge
and a reviewed change's land that the dialog shows as ready are refused, list
each unmet check and read the status again. A status read with a PR loaded
before its review moved names no commit in its blockers and lists the failure
on the new revision.

`changes_export_test.go` compares the recursive listing with `git ls-tree -r`
and checks that every exported file hashes to its blob ID, and checks the
conflicts route's three versions and relabelled markers and a sync refused for
a moved tip.

The `unbottle change` CLI is covered by `cli/cmd/unbottle/change*_test.go`.
`change_runtime_test.go` builds the server and the CLI and runs them as
processes against a dev-mode server with changes on. It covers:

- a full checkout, edits, a new file, a deletion and mode changes saved as one
  change whose tree equals what Git makes of the same edits;
- a partial checkout whose save touches only the paths it holds, and
  `add-paths`;
- ignore rules, the secrets guard and `-include`, symlinks, a FIFO, and a file
  replaced by a directory and back;
- a save killed after its journal was written while a proxy holds the answer,
  replayed exactly once by the next command;
- (`change_fault_test.go`, through a proxy that fails or holds chosen requests)
  a sync accepted before the directory update failed, finished by the next
  command; a lost sync answer; an edit made while `sync` downloads (keeping
  size and modification time) and a file appearing while `add-paths`
  downloads, both kept and listed; a partial directory staying partial and
  reporting a file too large to follow; a conflict leaving a tracked file
  named like a version alone; an edit made while conflict versions download
  kept; and a directory waiting on a conflict through `status`, `save`,
  `watch`, an unresolved second `sync`, `-abort` and a resolved `sync`;
  `sync` stopping on an edit it can't save and sending one named with
  `-include`; `-take change` putting the change's bytes back; a conflicting
  `.gitignore` holding back what it governs; and a conflict under the
  metadata folder refused;
- `watch` saving by itself and printing an overlap, the target moving and a
  conflict, as one JSON record per line;
- `sync` clean, saving unsaved edits first, and conflicting with markers and a
  binary file resolved by editing and by `-take`, then landed;
- a 5,001-file checkout and status, asserting 3 and 1 requests and logging
  their times.

`change_ignore_test.go` checks the ignore subset against `git check-ignore`,
including UTF-8 names. `change_apply_test.go` covers the routine that changes the directory: an
interruption at each of its steps followed by a replay that finishes alone,
files written between staging and applying, between set-aside and placement and
after a removal (each kept and reported), a directory swapped for a link before
a first run and before a replay or after the path was checked, the
directory's own path swapped for a link mid-command, a link planted at the work
area, a replay reporting a copy kept before the interruption, an edit made
in place after a link and before the replay, a damaged staged copy, a path
under the metadata folder, a file recreated after a finished removal, and
255-byte names. `change_state_test.go`
covers the token going only to the configured server and commands reading the
state after taking the lock.

Managed-directory tests exercise checkout, add/edit/delete/mode sync, ignored
files, pending requests after a lost response, pull/restart, symlink refusal,
historical restore and watch. Browser tests in `web/e2e/lab*.spec.ts` cover editing,
autosave failures and stale heads, conflict resolution, exact candidates and
permission-dependent controls. `web/unit/autosave.test.ts` exercises request
serialization, retries and retained drafts. These use owned synthetic fixtures;
process-restart checks do not certify physical power-loss behavior, and viewport
emulation does not establish real-device or Safari compatibility.

`lab_account_claim_test.go` and the parent account-claim acceptance test cover
private workspace access and editing after a verified legacy-account claim,
ownership and event visibility, idempotent replay, unchanged content/receipts,
and atomic refusal when request histories would collide.

The browser fixtures (`web/e2e/ports.ts`) and the CLI's Go runtime tests
(`cli/cmd/unbottle/ports_test.go`) choose their servers' ports by one rule, so runs of
either on one machine keep out of each other's way: ports from 20000-26383, each port
P reserved with a lock that every process on the machine respects, a loopback listener
on P + 6384, and P checked to be bindable before it is used.
The mapping is fixed, so every process agrees on it whatever it can read of the system's
settings, and a port is skipped when it falls in the OS ephemeral range (its lock may sit
anywhere; a lock port already in use just skips that candidate). The
kernel owns the lock, so it needs no files, works the same for every user, worktree and
cache setting, and is gone the moment nothing holds it, so a killed run leaves nothing
stale behind. The worker holds the lock for the whole test that allocated the port, and
when the fixture starts a server it hands that server its own copy of the lock for the
port it binds (an inherited file descriptor), so the reservation lasts as long as the
server even if the worker is killed, and nothing is released between a server's exit and
its restart in the same test. The worker's copies are closed at the next test's first
allocation, so it holds only the current test's locks. The Go tests hold the lock until the
test's cleanup and hand the server their copy the same way (`cmd.ExtraFiles`); the
processes the server starts inherit it too, so it is released when the last of them
exits. Between the bindable check and the server's own listen the port itself is
free, but outside the ephemeral range nothing is handed it by the system.
A reserved port that another program already holds is skipped. What remains is a program
outside the suite binding a reserved port between the reservation and the test server's
own bind: the server then stops at once and a browser test fails with "Port N was taken
by another program after this run reserved it; rerun the test.", while a Go test reports
"server didn't become healthy" and logs the server's bind error. Runs from a checkout without
this change don't take these locks. `web/unit/ports.test.ts` checks, with real processes,
allocation at the same time from the same starting point, a killed holder freeing its
port and a live one keeping it, release on exit, a reservation kept by the server after
its worker is killed, processes with different ephemeral readings agreeing on each lock,
an ephemeral range covering every lock port, 300 allocations under a limit of 64
descriptors, a port another process can't take between its server's exit (through the
real `start()` and `stop()`) and a restart, occupied ports and bounded exhaustion. Its own ports come from one of five 2000-port
slots in 10000-19999, each reserved for a whole run by a listener on 9990-9994, so
port unit tests running at the same time never share ports, and they never probe the
browser suite's block.

`published_branches_test.go` covers workspace-readable repositories: the REST, MCP
and Git surface of a member without a grant compared with responses for things that
do not exist; publishing, publishing again and withdrawing at exact commits; ref
writes of every kind (refused, duplicate, pushes, force-pushes, bundles, deletion and
same-commit recreation, default-branch changes, untitled merges with the setting on
and off) leaving publications unchanged; the published store's contents on disk;
verification before serving (stray branches, tags, symbolic refs and `HEAD`, a failed
check at start, removal of unreferenced stores); failed builds keeping the previous
snapshot; name conflicts between publications; builds after the repository's store
lost a published commit (`409 published_commit_missing` until a request resolves it);
changes refused when their audit entry can't be written; a writer revoked while
waiting for the repository's lock; a store that vanishes after verification (rebuilt,
or `503` everywhere while it can't be); a clone of a repository with nothing
published; a reader of a superseded store; switching
back to private and turning
`UNBOTTLE_REPO_VISIBILITY` off; other workspaces; the two-administrator switch; cache
isolation in both directions; changes (REST and MCP) answering as for a missing
repository to the published view; the start-up sweep leaving `change-stores/` alone;
and the live event stream during a private push.
`server/internal/db/migrate19_test.go` covers the migration, and
`publish_preview_test.go` the publish preview: exactly the new commits for a first
publication and an advance, the newest ten and the oldest, a pruned published tip still
excluding its surviving ancestors, subjects containing unit separators, its refusals, and
`visibilityInEffect` with the feature on and off. It also holds the guarantee that only the
named branch and commit are held: the preview is information (a publish succeeds after
another publication was withdrawn since the preview), a branch that moved is refused with
nothing changed, and a switch away from private naming a branch and commit is refused with
nothing changed when the default branch moved or became another branch at the same
commit, or when an empty repository got its first push, and fails with nothing changed
when Git can't read what it would publish, or when another administrator opened the
repository meanwhile at a later commit; and a named switch whose caller lost the
administrator grant or was demoted while it waited for the lock gets a non-administrator's
answer that names no branch or commit. `switch_overlap_test.go` runs a
switch without those fields while another lands first, with the outcomes `main` gives (the
same file passes on `main`).
`web/e2e/visibility.spec.ts` drives the screens against the real server with
`UNBOTTLE_REPO_VISIBILITY=on`: the typed visibility switch both ways and a writer
who sees only the level, with `UNBOTTLE_PUBLIC_REPOS=on` the switch to and from `public`
checked against an anonymous read of the public namespace, a workspace-to-public
confirmation refused once the repository went private (it would now publish a branch),
Branches publishing on a public repository, an empty repository's switch refused after
its first push, the wording for a repository recorded as public while public is off,
`public` disabled while it is off, the switch disabled with its reason (feature off, a GitHub
repository, the latter through the `serverEnv` option of `web/e2e/fixtures.ts`);
publish confirmations listing exactly the commits that become readable for a first
publication and an advance, a branch that moved meanwhile not published at the
unseen commit, a confirmation keeping its snapshot through a withdrawal and publishing the
named commit, and, with a stale branch list, every commit ID and number in the dialog
taken from its own preview; a reopened dialog ignoring the earlier opening's late
preview, its accessible name taken from its preview, and after a refusal no publishing
until a fresh preview loads, with Try again when it fails; withdrawal and a publication
without its branch; each refusal produced by the server (a deleted branch's publication
colliding with a new name, one and two published commits pruned from the store, the
repository made private with the live stream cut, the feature turned off by a restart);
a recorded level the server setting keeps from applying; the published view (Inbox and
list, Code, History, clone address and Git HTTPS off, no other tabs, a branch named like
a commit ID, unpublished and missing names and paths rendering identically, a change's
review PR and hidden review ref invisible to it (API, page, Inbox and refs), an
unservable store); a withdrawal from Code and from History, the last withdrawal with
explicit and plain locations, and a switch to private reaching an open page; another
workspace; and 390 px phones.

`web/e2e/demo.spec.ts` keeps the [local demo](tour.md) working. It is not part of the
suite CI runs (there it is skipped, so it costs CI nothing); run it locally with
`cd web && bun run test:demo`. It starts `deploy/demo/demo.sh up` in the foreground
with the suite's binaries and web build, in a demo directory whose path has a space and
an apostrophe, waits for its `env.sh`, and loads that file in a shell for the addresses
and Bob's token. A second `up` on the same directory is refused. It then finds the story
through the API, Git, the CLI and three pages: twelve open changes of which exactly the
two on `src/tides.ts` overlap each other; `main`'s rule requiring `tests`, those two
waiting for it and only the reviewed change ready to land; the review's passed and
failed checks with the failure's finding at `src/rivers.ts` line 4; the one landed
change, whose commit is the published `main` and carries its trailer in an anonymous
clone of the public Git address, which the public REST detail shows; Bob's plain
`unbottle repo clone`, with no Git configuration, holding the unpublished `field-notes`; the private `field-notes` answering `404`; the secret file listed by the CLI
through `env.sh` and by a session, its content refused to the session and served to a
token; the Changes page, the review page and the public page with no session. It ends
`up` with `SIGTERM`, as Ctrl-C would, and checks that it exits cleanly, that all three
services stop answering and that the directory is removed.

`web/e2e/public.spec.ts` drives the public pages against the real server with both
settings on, from browser contexts that have no cookies: a visitor reading a public
repository's name, description, published branches (and not an unpublished one), tree,
a file, an image preview, a raw download, Code and History, and the public Git address, then
cloning it with Git and no credentials; every request on every public page and
interaction (navigation, Permalink, History, Browse files, Clone, reload, not-found
pages) checked against the public namespace and the static files, for a visitor and
for a signed-in member, who sees no account menu, including unmatched and undecodable
addresses under `/public/`; the public page document served without a session with the
same headers and body as other app pages; one identical not-found page for a private, a
workspace-readable and a missing repository, a non-numeric or undecodable ID, an extra
path segment, another `/public/` address, public repositories switched off by a
restart, and unpublished and missing branches, commits and paths in Code and History; a
withdrawal taking effect on the visitor's next navigation and on Back and Forward to a
permalink read before it, the withdrawn branch leaving the branch list of an open page on
its next navigation and at once when a read finds the shown branch unpublished, also when
the list was read before the withdrawal and arrives after that read, and a switch to workspace-readable turning the whole open page
into the same not-found page as a missing repository; the busy state produced by filling all 16
public read slots with downloads that never read their answer, and the unavailable
state by removing the published store, each with Try again that recovers; HTML,
Markdown and SVG files shown as text and a file named with markup never executed; the
public page and public Git addresses on the Access page and the header link only for full-view members while
`public` is in effect (not while private, workspace-readable, or recorded as public
with the setting off, and not for a member with the published view), and the ordinary
address in the members' Clone box for the full and the published view; `/public/`
addresses in other cases rendering exactly as an unknown member address for a visitor
and a member, and public addresses (also percent-encoded, unmatched and undecodable
ones) never requesting `/api/me` or `/api/events`; and 390 px phones
with a long path, a long line and a long commit subject.

`public_repos_test.go` covers public repositories against a server holding one
public, one workspace-readable and one private repository: a sweep of every route
the router registers, with no credentials, another workspace's token and another
workspace's session, comparing each answer with public repositories on and off and
requiring that no anonymous answer except the public reads, health checks and sign-out
succeeds (2xx), so only the seven public reads, upload-pack of the public repository at
the public Git address and, with another workspace's token, at the ordinary address
serve content differently and a route added later is covered without
editing the test (it uses placeholder IDs and an empty JSON body, so it checks
reachability, not every authorization rule behind each route); identical
answers for private, workspace-readable, switched-off and missing repositories and
for unpublished and missing branches, tags, commits and paths; anonymous clone,
`ls-remote` and fetch by ID at the public Git address, the owner's token there getting
the same published copy, and its pushes and push advertisements answering one identical
`403` for every ID, with or without a token and with public repositories off; one
identical `401` at the ordinary address for both `info/refs` services and both `POST`
endpoints without credentials, for a public, a private and a missing repository; a
member's plain clone and fetch of a public repository's ordinary address, through a
credential helper Git asks only after that `401`, getting their full view with the
unpublished branch (`TestMembersPlainCloneOfAPublicRepositoryIsTheirFullView`); the
ordinary address with credentials unchanged for a reader, a writer, a member without a
grant, another workspace's token (the published copy) and an invalid token; each
audience shown its own address (the public REST detail the public Git address, members'
details and list items the ordinary one, and a full view of a repository public in effect
both); every way out (withdrawal, `workspace`, `private`,
either setting off and `adopt-repo`'s reset) taking effect on the next request; the
same answers for every caller; the public REST and public Git address caps leaving
members' Git and API requests prompt and taking none of members' Git slots; no lookup for
the ordinary address without credentials, nor for the public Git address while public
repositories are off; the public read-only database handle's 2 connections held while a members'
connection and members' REST and Git requests are still served and public requests
answer within their lookup budget (`503` for REST, the public Git address and other
workspaces' tokens, the same for every repository); a
member's Git requests for their own GitHub-linked, private and public repositories
answering the same with the public handle exhausted and never taking the public path;
every public lookup (REST, the public Git address, another workspace's token) running
under a deadline of at most 500 ms, read from the lookup's own context; a stalled body at the public Git address freeing its slot at the
deadline; a request that overlaps a narrowing of the audience serving only the store
it was authorized for (REST and Git); published commits, including a merge Unbottle
wrote, keeping their recorded attribution and nothing else; development-mode Git as the
local developer at the ordinary address and the published copy at the public one; and public answers
checked against a list of member names, emails, workspace names and storage paths.
`server/internal/db/readonly_test.go` checks that the read-only handle reads committed
rows, isn't blocked by an open write, refuses writes even with `query_only` turned off
(it is opened read-only and a failed open creates no file) and keeps its connection
limit.
`server/cmd/unbottle/main_test.go` checks
that `adopt-repo` resets a public repository to private, and that request logs cover
both Git addresses.

Review actions are saved in Unbottle first and copied to GitHub by a durable sync
queue. Integration tests run that queue deterministically with `drainAll`, which
also fails the test if any job is left queued, blocked or failing; assertions about
GitHub follow it. `server/internal/api/sync_test.go` covers the queue itself against
an injected GitHub outage (`Fake.SetDown`), refusals before a request is applied
(`Fake.Fail`), lost answers after it was applied (`Fake.FailAfter`) and rate limits
(`Fake.RateLimit`):

- every review action saved during an outage, intact after a server restart, then
  copied by the real background workers as the original users (never the bot),
  each once; independent objects, such as a conversation comment and a review's
  line comment GitHub couldn't place, may reach GitHub in either order;
- no duplicate comments, reviews or PRs after an ambiguous outcome, including a
  crash mid-job and an inbound pull that sees the GitHub copy first;
- per-object ordering (create, edits, reply, resolution), isolation between
  objects, and `Retry-After` handling;
- blocked jobs for rejected requests, lost access and refused credentials, with
  retry/discard permissions and resumption after signing in again;
- inbound pulls that keep unsynced local edits, deletions, resolutions, titles and
  reviewers, and infer deletions only from complete listings;
- stored repository access during an outage and a restart, the grace bound, refusal
  of users never verified, a stale GitHub token, and clearing on definitive
  revocation;
- webhook deliveries kept as durable inbound tasks across an outage and a restart.

`sync_followup_test.go`, `durability_acceptance_test.go` and
`sync_regression_test.go` (regressions from the independent review of 2026-10-23)
add:

- review history saved before a PR is on GitHub (verdicts, batched comments,
  resolution, viewed files, replies, later edits and deletions), held and copied in
  order with its original reviewed head when the PR is published, including work
  added while publication is queued; discarding publication keeps it held;
  unlinked repositories create no sync jobs;
- a review whose inline comments GitHub refuses to place (`Fake.RejectReviewPlacement`)
  still copied as a verdict plus linked conversation comments, without duplicates
  after lost answers; an unrelated 422 stays blocked;
- one reviewer's successive verdicts serialized (different reviewers still run
  concurrently); resolution changes by different people applied in order;
- a lost review-comment ID lookup retried before dependent edits run; an inbound
  adoption of an ambiguous publication performing the same catch-up as publication;
  a restored pre-send database whose comment is then deleted removing GitHub's copy;
- inbound pulls that ignore a listing taken before a comment was synced and keep
  Unbottle's text for anchored conversation comments while importing real edits;
- periodic discovery of PRs opened, reopened or closed on GitHub without a webhook
  (configured bot or the explicit repository connection in OAuth proxy mode),
  with error and backoff kept across restarts, and no
  periodic GitHub reads when `UNBOTTLE_SYNC_PULL_INTERVAL=0`.

Security and tenancy ([security.md](security.md)) are covered by
`tenancy_security_test.go` (WorkOS mode, two tenants, the official WorkOS Go SDK
running against `server/internal/auth/workosfake`, a protocol fixture with RS256
access tokens, JWKS, PKCE code exchange, refresh, organization selection,
memberships, session revocation, the events list and signed webhooks),
`security_boundary_acceptance_test.go` (parent-owned draft and media boundaries,
current mirror source after a move, malformed repository identity, and a fresh
destination check before queued work), `server/internal/db/migrate_test.go` and
`server/cmd/unbottle/main_test.go`:

- tenant isolation across REST reads and writes, lists, the inbox, media files and
  transcripts, sync job retry/discard, MCP tools and the event stream, with guessed
  IDs, for a user who has GitHub access to the other tenant's repository;
- sign-in refused without an active membership of a configured organization, for
  callbacks in another browser or reused, for tokens issued to another WorkOS
  application and for impersonated sessions; WorkOS sign-in or an admin role alone
  grants no repository; same-email WorkOS accounts stay separate;
- GitHub linking: explicit, refused when the GitHub account is linked elsewhere or
  the session changed, not from API tokens, disconnect removing grants at once;
- membership removal through signed webhooks (bad signatures, stale timestamps,
  duplicates and out-of-order re-activation refused), through the recheck interval
  when webhooks are lost, and through polling for idle token holders; WorkOS outages
  within and beyond the identity lease, and a zero lease;
- tenant-bound tokens and sessions, workspace switching and the chooser, token
  expiry, compatibility-tenant tokens refused in WorkOS mode, cross-origin writes;
- queued GitHub work blocked when its author was removed, lost GitHub permission or
  re-linked another GitHub account before it ran;
- missing identity never treated as admin; dev mode refusing foreign Host/Origin;
  coarse public readiness; uncached responses and generic internal errors; uploads
  typed by content; legacy data quarantined after the migration (and its queued
  work deferred), legacy MIME types confined when served;
- the tenancy migration on a pre-tenancy database (quarantine, child rows kept,
  ambiguous logins left unbound, per-PR GitHub IDs, append-only audit log),
  fail-closed start-up configuration and the `adopt-repo` command.

`signin_recovery_test.go` covers the refused-sign-in escape: the refusal page's
single-use sign-out refused from another browser, cross-site, after use and after
expiry; ending only the browser's own earlier session (another browser of that account
keeps its session); no session, membership, grant or token for the refused WorkOS user
and no email matching; the logout URL carrying no credential; signing in with another
account afterwards; organization-selection refusals that have no WorkOS session; and the
unchanged `POST /auth/logout` JSON. `server/internal/auth/pages_test.go` checks the
refusal page's escaping and that the sign-out page continues without a form or script.

`review_regression_test.go` keeps the independent review's regressions (2026-10-23):
cross-tenant diff and checks caches, mirror collisions between legacy and new
repositories, the explicit legacy-account claim (history, drafts and queued work kept),
stale membership reads after a signed revocation on the request, reconciler and sign-in
paths (with deterministic gates; repeat with `-race -count=25`), `no-store` on all
authenticated responses, imported GitHub authorship bound by numeric ID (late binding,
never by login), GitHub repository identity (same-ID rename followed; a replaced path
denied with no pulls, fetches or sends), and a stream signed out when its session is
replaced. `server/cmd/unbottle/main_test.go` covers `claim-account` and
`bind-github-repo` end to end. `web/unit` (`bun run test:unit`) holds the identity hook
tests, including the review's `signed-out` case.

These use synthetic WorkOS and GitHub fixtures. They show Unbottle's side of the
protocol; they are not evidence that a live WorkOS project is configured correctly
(see the verification steps in [security.md](security.md)).

The Playwright suite in `web/e2e` adds browser coverage against the real Go server
and production frontend. It exercises:

- GitHub sign-in, session persistence and sign-out;
- PR creation and publication with a reviewer;
- importing a PR opened on GitHub;
- walkthrough edits and hunk assignments, plus viewed state across reload;
- private pending comments followed by an approval from a separate reviewer;
- committing a suggested change and refreshing the diff to the new head;
- image upload and display after reload;
- diagram creation, saved steps and rendering after reload;
- diff reading: keyboard file/hunk navigation with the pinned file header and
  outline position, the shortcuts dialog, an inspector that stays closed until it
  is pinned, line wrapping with correct virtual row sizes, and rollback of a failed viewed save;
- the description first: a reviewer arriving on desktop and at 390 px sees the
  Overview card above section 1; the outline's Overview entry and `n`/`p` reach
  it; a long description is clamped, expands and collapses, and its hidden part
  takes no focus; an empty description prompts an editor and tells a reader;
  the diff arriving mid-edit leaves the editor's focus, caret and text alone,
  and refreshing to a new head drops context expanded for the old one;
- phones with the walkthrough and inspector in drawers opened from the bottom
  bar, and a tablet that keeps the rail and floats the inspector;
- outage status and its sync panel stay within a 390 px viewport, including the
  longer pending-delivery and stale-GitHub messages;
- recovery: a failed unview falls back to the last saved viewed state, viewed
  writes reach the server one at a time in click order, a failed download of the
  PR page code offers a reload, and the shortcuts dialog keeps Tab and Shift+Tab
  inside until Escape returns focus to its opener;
- the not-found state for an unknown PR;
- a conversation comment saved while the fake GitHub is down, marked as waiting
  to sync, kept across reload, with a status notice on the PR and inbox that GitHub
  isn't answering, and copied to GitHub exactly once after GitHub is back (the
  notice then clears and the indicator reads "All changes copied to GitHub"). The
  test retries the waiting jobs through the sync API and accepts the answer for a
  job the worker already took, so it passes whoever retries first; the sync panel's
  "Retry now" button itself is not covered by a browser test;
- a comment on a PR not yet on GitHub shown as held, then copied when the PR is
  opened on GitHub from the browser.
- WorkOS mode (`workos.spec.ts`, against `unbottle-fakeworkos`): sign-in through the
  simulated hosted page and workspace chooser, the "link your GitHub account" state with
  no repositories, repositories after linking, the selected workspace, a second tab
  switching workspace (the first follows), and a refused non-member who, at phone width
  and by keyboard, signs out through the fixture's logout URL, lands on the neutral
  sign-in page (no automatic sign-in), cannot replay the sign-out, and signs in as a member;
- two tabs (`identity.spec.ts`): another account signing in or signing out in one tab
  clears and updates the other.

These tests provide a baseline, not complete acceptance coverage for the trial.
The remaining browser, live GitHub and deployment work is in [backlog.md](backlog.md).

## Prerequisites

- Go matching `go.mod`, Bun 1.4.3 or newer, Node.js 26.15.1 or later in the 26.x line and git.
- `ffmpeg` and `ffprobe` for the Go media tests. Those tests can skip when the
  tools are absent; CI installs them so the media pipeline is exercised.
- The Playwright Chromium browser and its system libraries. On a supported Linux
  distribution, `bunx playwright install --with-deps chromium` installs both.

From the repository root:

```sh
go test -timeout 20m ./...
go build ./...
```

To run the suite as CI does, with the race detector, then vet and build:

```sh
deploy/ci/go-test.sh
```

It runs the `server/internal/api` package as up to eight partitions at once, one
per core, beside the other packages. `deploy/ci/go-test.sh api 2 4` runs the second
of four partitions, `deploy/ci/go-test.sh others` the other packages with vet and
build, and `deploy/ci/go-test.sh split 4` prints which tests each partition runs.
The partitions are the package's tests in name order, dealt out in turn, so a new
test joins one without a list to edit; the script stops if any test would run in
no partition or two, or if a partition would run none. It sets `LC_ALL=C`, so the
tests and the commands they start run in the C locale, as they do in CI.

From `web/`:

```sh
bun install --frozen-lockfile
bunx playwright install chromium
bun run test:e2e
```

The browser command type-checks the test code, builds the production frontend and
Go test servers, then runs Chromium with two workers and no automatic retries.
It does not require an existing server, MinIO, Docker or real GitHub credentials.
`bun run typecheck` checks both app and browser-test TypeScript without starting
the servers. `bun run build` only builds the frontend.

## Isolation and fixtures

Each test creates a tiny git repository, SQLite database and filesystem media
store under its own `web/test-results/<test>/testdata` directory, then starts its
own loopback Unbottle and fake GitHub servers on dynamically allocated ports. The fixture
registers its local git source in dev mode, moves it to the GitHub sign-in tenant
with `unbottle-server adopt-repo --from local` (repositories belong to one tenant),
restarts with GitHub sign-in enabled, and uses the normal browser OAuth redirects,
sessions and CSRF middleware. The WorkOS spec does the same with a WorkOS tenant and
`unbottle-fakeworkos`; set `UNBOTTLE_E2E_EVIDENCE=<dir>` to save its screenshots.
Other tests, an existing development instance and saved user data are not reused.
The `testdata` directory name also keeps fixture Go source out of `go test ./...`.

`unbottle-fakegh` accepts `POST /_fake/down?on=true|false` to simulate a GitHub
outage (every API and OAuth request answers 503). Only the provider boundary is faked. The git mirror, diff engine, database,
HTTP handlers, frontend and suggestion commits run normally. The fake supplies
OAuth identities and GitHub API responses; it is not a substitute for validating
GitHub's live permissions, merge protection, rate limits or webhook deliveries.
Fixture git commits use synthetic identities and disable signing only for those
disposable repositories.

Server child processes discard inherited `UNBOTTLE_*`, `GITHUB_*`, `GH_*` and git
configuration overrides. They receive fixture-only configuration that points at
the local fake. No real PRs are opened and no real GitHub tokens are required.

Compiled test binaries live under a unique `web/.cache/e2e-*` directory and are
removed by global teardown. All servers are stopped after each test. Successful
tests remove their fixture database, mirror and source; failing tests retain them
beside their logs. Set `TMPDIR` to disk-backed storage for tool/browser scratch
space when the operating system's default temporary directory is RAM-backed.

## Debugging and evidence

```sh
bun run test:e2e --grep "walkthrough"
bun run test:e2e --headed --workers=1
bunx playwright show-report
```

`web/playwright-report` contains the HTML report. `web/test-results` contains the
server, bootstrap and fake GitHub logs, plus screenshots, traces and videos for
failed tests. Reports, fixtures, caches and TypeScript build info are ignored by
git. A new Playwright run replaces its previous test output, so copy useful
failure evidence before rerunning it.

## CI

[`.github/workflows/ci.yml`](../.github/workflows/ci.yml) runs on pull requests,
pushes to `main` and manual dispatch. The first job checks out `deploy/ci` with
full history and tests [the selector](../deploy/ci/checks.py). It compares a PR's
merge commit with its base or a push with the previous tip, counting both sides
of a rename. Mixed changes run the union of the selected checks.

| Changed files | Checks after selection |
| --- | --- |
| `docs/`, README, license or root Git ignore file | None |
| Web source, assets or dependencies | Three browser shards and image smoke test |
| Browser or web unit tests, Playwright config, demo or CI media tools | Three browser shards |
| Server or CLI source | Five Go jobs, three browser shards and image smoke test |
| Go test files or Go CI tools | Five Go jobs |
| Production Dockerfile | Image smoke test |
| Docker ignore file | Five Go jobs and image smoke test |
| Compose files, example environment or Litestream config | Five Go jobs, recovery and image smoke test |
| Recovery tools in `deploy/ops/` | Recovery |
| Go module files, workflow, selector or unrecognized paths | All ten checks |

Manual runs and unavailable comparison bases run every check. New PR pushes
replace earlier runs on that PR. Pushes to `main` run independently so a later
docs change cannot cancel an earlier code check. Run the selector tests with
`python3 -B -m unittest discover -s deploy/ci -p test_checks.py` on Python 3.11+.

The Go jobs use
[`deploy/ci/go.Dockerfile`](../deploy/ci/go.Dockerfile): Go 1.26.6 and Alpine 3.24,
with git, ffmpeg/ffprobe and the C toolchain needed by the race detector. Tests,
vet and build run as UID 10001 with writable cache and disk-backed temporary
directories. This avoids the hosted runner's slow Ubuntu media-package mirror.
"Go tests and build" runs `deploy/ci/go-test.sh others`, and each "Go api tests"
job one partition of the `api` package, passed as the `GO_TESTS` build argument.
Run all of it locally with
`docker build --progress=plain --file deploy/ci/go.Dockerfile --tag unbottle:ci-go .`,
which runs `deploy/ci/go-test.sh all`, the same as no arguments.
The browser job installs
the locked Bun dependencies and Chromium headless shell, runs the web unit tests on shard 1, then
runs the same browser command as local development, including the production
frontend build. Video processing is required in CI: the browser job builds
`deploy/ci/media.Dockerfile` and puts `media-tool.sh` on PATH as ffmpeg/ffprobe.
Those tools run as the caller in a network-disabled Alpine container with only
the physical checkout and disk-backed temporary directory mounted. A real
H.264/AAC encode-and-probe preflight catches missing/nonworking media tools
before tests start. This uses the same package source as production without
the large Ubuntu media installation. The job uploads the browser report and
failure artifacts for seven days.

The 300,000-line PR test measures three openings. The targets are under 300 ms
for every opening, under 100 ms for at least one, and under 120 ms for the
longest animation frame. Hosted runs set `UNBOTTLE_LARGE_PR_TIMING=report`
to publish the measurements in the job summary and Playwright report and warn
on missed targets. Local runs enforce the same targets by default. From `web/`,
run `bun run test:e2e --grep '300,000-line PR' --workers=1` to investigate.
Missing measurements, unreadable or obstructed content, excessive hunk requests
and broken navigation still fail CI.

Actions are pinned to commit SHAs; the workflow requests only repository read
access and needs no application secrets.

The Go image also copies `deploy/compose.yml` and `deploy/.env.example` for
`TestTheComposeDeploymentPassesEverySettingTheServerReads` in
`server/cmd/unbottle`. It reads the `UNBOTTLE_*` names written as string
literals in that package (with `_FILE` for each `secretEnv` setting) and fails
when the Compose `unbottle` service doesn't receive one, gives it a value other
than an interpolation of that same setting (`${NAME}`, `${NAME:-default}` or
`${NAME:?message}`; `UNBOTTLE_ACCESS_LEASE` alone falls back to
`UNBOTTLE_ACCESS_GRACE`), or passes one `deploy/.env.example` doesn't show. It
also fails on any Compose merge tag (`!reset`, `!override`) in the file, which
it can't follow.
Names that are deliberately not passed are listed in the test with the reason.
It is a tripwire for a forgotten line, not proof that every setting reaches the
server: it misses a setting whose name is built at run time, read in another
package or written with lowercase letters, a second YAML document appended to
`compose.yml`, and anything an override file or `env_file` does to the
environment.
Catching those would need the server to report the settings it read.

Several gate runs share one machine, so a Go test waits for the event it depends
on rather than sleeping: a request reaching the repository's ref lock or a full Git
slot pool, the server reading a request body, an event stream's sentinel, or a job
in a queue (`server/internal/api/waits_test.go`). A time limit on such a wait only
stops a hang. One limit is deliberate: in `TestPublicTrafficCannotStarveMembers`
a request to the public Git address over the cap must be refused within 10 seconds, because
"refused at once instead of queued" has time in it and no hook can see a queue new
code might add. It is measured from the end of the request's public lookup, and
the test sets the lookup budget to an hour, so the limit measures only the refusal.

Hosted CI is verified when a pushed branch's Actions run passes. The configuration
and local commands alone do not establish that result. Branch protection and
required checks are repository settings and are not changed by this workflow.

## UI polish and functional coverage

`polish.spec.ts` checks long-line expansion and suggestion wrapping, responsive
document titles and forms, provider-aware empty states, a GitHub repository picker, accessible
tabs/popover focus (including View options and the phone's More actions), an inspector that
is closed on load and opens on the right tab for each case (media, conversation, author
without media), proposals, comparison filters and recoverable save/load errors,
including a failed title and description save from the Overview card, an unsaved
description surviving a failed PR reload, a late save keeping a newer draft, lost
write access closing the editor, and a comparison closing the open comment box. PR
text edits are checked against the text revision: a double-click sends one save; a
save whose answer was lost is saved once and saving again closes the editor; a
second session's edit shows the person what changed while keeping their text; a
save stuck before a reload is refused if it lands late; Edit is not offered while
the PR is being read again; a save that answers after access was lost and restored
leaves the draft opened since then open, an unanswered one doesn't hold it back,
and a late conflict stays with the editor that sent it; and a save that succeeds
after access was lost leaves the page on "not found".
`media-polish.spec.ts` covers multiple uploads, rejection/retry, comparisons,
diagrams (including invalid Mermaid), video chapters, walkthrough assignment by
menu/drag, the phone drawer, and diagram steps that link only to code on screen at
the click, never to a comment thread or a row that only grazes the edge, with a
relink or a chosen section replacing the whole link of a step or chapter. It also
covers a comparison placed in the Overview: no image requests before it is placed,
`n` reaching the first changed line with three placed and warning, the three shown on load on
a phone in a strip that scrolls sideways, with the slider used by touch and by keyboard,
focus returning to the Overview heading, scrolled back into view, after removing one of
several, a comparison placed again during the visit appearing there, a reader's keyboard slider without code links or removal, its warning
after Refresh shows a push that changed its code, including one that lands while the page
loads or while a media read is in flight, a note when that recheck fails and the warning
after a second Refresh, focus kept on a removal that fails,
and removal by the author even when the media list can't be read again.
A diagram placed beside a comparison is covered too: no diagram code loaded with only a
comparison placed, placement from the media panel, a step's line shown as not linked with the
reason and its file offered, a whole-file step and one outside the changes by keyboard, a
reader stepping through it without removal or placement, the inline warning after a push
changes a file a step names, the player moving to the last step when the diagram loses steps,
the diagram shown on load on a phone and stepped by touch and keyboard, and removal keeping the comparison; placing the diagram a writer is editing keeps their editor and
unsaved draft. `reading.spec.ts` checks where a placed diagram's file link and a line step's
file lead in a two-section PR, that a section step offers no jump, that stepping leaves the
diff where it is, and that in a range with no changes the steps offer no button and say why.
`server/internal/api/diagram_placement_test.go` covers diagram placement rights, mixed
ordering, edit, removal, deletion, the stale warning after a push, another PR's diagram
staying in its own Overview, and one moved to another PR while the request runs; and
`web/unit/evidence.test.ts` each link outcome.
A placed video is covered by placement from the media panel and not from its chapter editor,
no autoplay, inline playback on phones, no video data and no caption track before play,
captions loaded and shown once it plays, and captions that become ready after the first play
shown too, a chapter seeking and playing it while the diff stays put, a line chapter shown as not linked with its file offered, a section chapter and a
file outside the changes by keyboard, playback in the panel pausing the Overview's and back,
a whole-file link landing on its file, a reader seeking without removal or placement, the
inline warning after a push changes a chapter's file, a phone showing the player without
loading the video, seeking by touch, and removal returning focus to the Overview heading.
`server/internal/api/video_placement_test.go` covers video placement rights, refusal while
processing or failed, mixed ordering with a diagram, chapter edits, removal, deletion and
the stale warning after a push; `web/unit/evidence.test.ts` covers which videos are shown,
the fold's count and each chapter link outcome.
A comparison placed in a walkthrough section is covered by placement from the media panel,
no section evidence and no image requests before it is opened, a closed disclosure between
the section's explanation and its first file, a reader opening it by keyboard, using the slider
and closing it again with the opened disclosure still above the code, section keys and file
links still landing on the code, opening it by touch within a 390 px phone, renaming and
reordering in the walkthrough editor keeping it, deleting its section unplacing it with a note
while a new section with the same title stays empty, placing it again, showing it in the
Overview as well and removing it from there, removal in place returning focus to the
section's heading, and placing it again coming back closed. A second test checks that `v` on
the last hunk of a section lands the next section's first line below the dock, which names
its file, when that section has evidence.
`server/internal/api/section_placement_test.go` covers section placement rights, refusal of
another PR's section, of a video and of a second section, ordering within a section, an
item in the Overview and a section at once, an Overview removal leaving a section placement
alone, edits and reordering keeping it, removal of the section, an accepted proposal and a
return to the automatic walkthrough leaving it with no section, stale removals refused after
it was placed again, and placing or clearing it again;
`server/internal/db/migrate26_test.go` that a deleted section's id is never handed out again,
and `migrate27_test.go` that Overview placements survive the upgrade and that the previous
release's Overview removal leaves a section placement alone. `web/unit/evidence.test.ts`
covers which comparisons each section shows and how the panel names a placement.
A diagram placed in a walkthrough section is covered by placement from the media panel, no
diagram code loaded while its disclosure is closed, a reader opening it by keyboard and
stepping through it with the diff staying put, a line step and a file outside the changes
offering no jump, its whole-file step landing in its section, opening and stepping by touch
within a 390 px phone, the stale warning on the closed disclosure after a push, renaming,
reordering and deleting its section, placing it again beside an Overview placement, a
whole-file step naming a file only another section shows, and removal in place.
`reading.spec.ts` checks in a PR whose file is split across two sections that each section's
diagram opens that file's part in its own section, and that another section's file, a section
link and a line are never offered as jumps. `TestSectionPlacementOfDiagrams` covers rights,
refusal of HTML and videos, mixed order with a comparison, a second section, both placements
at once, edits, the stale warning, removal and recreation of its section, stale removals,
removal and deletion; `web/unit/evidence.test.ts` covers each section-scoped step link.
Evidence and demonstrations use synthetic data.

`follow-along.spec.ts` holds split follow-along: it is offered only on chaptered, processed
videos and on diagrams whose steps name code; on a desktop the player takes 42% of the page and
the diff 58%, without the rail or the inspector, on the step or second it was showing; choosing a
step, arrowing through the list or seeking into a chapter lands the diff on the line it names,
below the dock; Escape and Exit bring back the rail, the scroll position and focus; on a phone
the player sits above the diff; and the inline Overview player still offers only file links.

`studio-shell.spec.ts` holds the pull request page's shell: one 48 px bar, a 240 px rail and
a centred canvas with no inspector on load; a document title that scrolls away while the 48 px
dock sticks under the bar; the stuck dock naming the chapter and file being read, with working
Review and Merge buttons; file cards whose cap, lines and foot share their edges, 14 px apart;
the rail's `\` toggle and the inspector's triggers, Escape, pin and reload; the theme button
and the stored theme painted before the app runs, under the app's content security policy; and
no sideways scrolling in either theme on a desktop or a phone. It also holds the other pages:
the Inbox's cards, with their size, verdict, thread and media counts, and the view pills that
drive `?view=`; a top bar that stays on a page taller than the window; no sideways scrolling on a
phone in either theme; and the landing page's screenshots following the theme without moving
anything. `web/unit/contrast.test.ts`
checks the contrast of both themes' tokens, and `web/unit/diff-rows.test.ts` the order, cards
and estimated heights of the diff's rows.

`recording.spec.ts` uses a canvas screen and oscillator microphone with Chromium's
real recorder: start/stop/upload/reload, ended share, leaving mid-recording, late
picker resolution, duplicate starts, permission errors and unsupported browsers.
It also checks benign HTML report interaction in the existing opaque sandbox.
Real OS pickers/devices and Firefox/Safari codecs remain live-browser checks.

`mobile.spec.ts` adds ten phone/foldable regressions: on-screen popovers,
pinned chrome of at most 96 px at the top plus the 52 px bottom bar in portrait
(no bottom bar in short landscape), drawer focus, drafts surviving virtualized
row unmounts while staying scoped to one PR and viewer, touch targets and line
height alignment, outage notices, the suggestion batch bar above the bottom bar,
chapter editors, long titles shown in full in the document, and
the description card first under the title and dock with its wide tables and code
scrolling inside their own boxes.
Coarse pointers get visible comment controls and 26 px code rows; fine pointers
keep the 22 px desktop rows. Failed sends preserve text; Cancel, successful sends
and lost access clear it. Unsent text is held only in the current PR page's memory.

The mobile audit used 32 emulated viewport sizes, including common iPhone and
Galaxy presets, short landscape browser viewports, inferred Samsung 8-inch and
Apple foldable density variants, and the iPad mini. Remaining media, setup/claim,
picker, Access, audit and outage flows were checked at five representative sizes.
The default suite runs Chromium. Additional WebKit engine checks use a matching
Playwright container when host libraries are unavailable; they do not establish
real iOS Safari behavior. Fold/rotation and reduced-height keyboard scenarios
simulate viewport changes, not a physical hinge or an OS keyboard. Real safe
areas, capture prompts, touch dragging and hardware/browser chrome remain device
acceptance checks. Device-derived CSS sizes are estimates unless they come from
an identified browser preset.

`functional-edge.spec.ts` covers startup/degraded/error recovery, GitHub picker
empty/retry/pagination/Add UI, Access 404 and real transport persistence, suggestion
batch commits, clipboard failure, setup handoff and legacy account claiming.
Its simulated responses are named in the tests: picker Add success and a branch
update acknowledgement do not establish a real clone or branch update. Basic
registration/private fetching is covered independently by the Go proxy tests.

`functional.spec.ts` verifies token creation/use/revocation; PR title and description
edited from the Overview card,
labels, assignees and draft persistence; inline edits/replies/resolution/deletion;
stack navigation; auto-merge toggles and explicit head-pinned merge. It asserts
saved/server/provider effects, not only that a click succeeds. The merge fixture
deliberately allows an explicit override; real branch protection stays GitHub's
decision. None of these tests establish live provider approval or real-device
accessibility compliance.

`github_proxy_test.go` exercises real TLS-protected private git fetch without a bot,
runtime-only credentials, automatic incoming PR discovery and user-attributed
outgoing comments. `github_proxy_regression_test.go` adds read-only connection,
failed-fetch cleanup, membership/token/repository/local-grant revocation, no
credential borrowing or bot fallback, tenant registration isolation and renamed
or reused GitHub paths. `github_repositories_test.go` covers own-token discovery,
pagination, registration metadata, malformed requests and outage behavior.

## Native authority, audit and recovery regressions

`githttp_test.go` and `native_hosting_test.go` exercise real Git smart HTTP
clone/fetch/push with Unbottle API tokens and synthetic WorkOS users without
GitHub. They cover read/write and tenant denial, branch/tag rules, protection on
pushes and bundles, stale refs, native merge methods, current-head approvals,
unresolved threads and interrupted-merge recovery. `native_recovery_test.go`
adds concurrent merge/reconciliation and long-upload authorization-lease
regressions, including a paused HTTP upload. `native_recovery_atomic_test.go`
injects a temporary database failure during recovery and live merging, then
verifies that completion remains retryable and atomic. `mcp_repo_test.go` checks the
same repository reads through MCP. CLI repository/credential-helper tests are in
`cli/cmd/unbottle/repo_test.go`.

`repositories.spec.ts` adds a desktop and a 390 px phone workflow: native repo
creation, first push with a real Git client, pinned browsing/history, safe file
handling, branch creation/protection, stale deletion refusal, reader denial,
PR creation, another member's approval and a protected merge verified by Git
fetch. `repositories-mirror.spec.ts` covers read-only GitHub mirror pages,
keyboard folder navigation and layouts from 320 px to foldable widths. These
four repository tests and the publication-race test bring the Chromium suite to
76 tests. Native squash/fast-forward and
stale merge refusals are covered server-side, not by these browser scenarios.
No live WorkOS/GitHub, public TLS Git transport or real devices are implied.

`native_recovery_ownership_test.go` covers concurrent intents with the same
resulting commit: recovery must preserve the request that claimed the branch
update, including a crash after the ref moved but before the database record
committed. An ordinary push must not complete an unclaimed merge intent.
The concurrent HTTP merge test still requires exactly one successful
request and one completed intent.

`live-updates.spec.ts` holds the first PR response until publication and its
server events have completed, then delivers the stale response. The page must
show the GitHub copy without a reload and preserve an unsent review summary
across a later update. `unit/live-updates.test.ts` exercises a real QueryClient
with held reads: initial loading, unobserved route prefetch, preserved displayed
data and cancellation scoped to the event's keys. The unit suite has seven cases
(three identity and four live-update cases).

`repo_permissions_test.go` and `migrate12_test.go` cover native grants, last-admin
protection, admin recovery without self-appointment, native bundles, per-user
reading state, account claims and attributed bot delivery with destination and
actor checks. `ownership.spec.ts` exercises two no-GitHub accounts with the same
display name; `repo-access.spec.ts` covers management and live grant revocation.

`readiness_regression_test.go` preserves the independent review's four Go
scenarios: PR-copy transport after a policy toggle, forbidden reader resolution,
distinct same-name reviewer verdicts, and restored cookie/token/worker freshness.
`recovery_test.go` invokes the standalone preparation command and verifies
confirmation, retained native grants and revoked states, and audit rollback.

The audit package and API/CLI tests cover workspace-scoped exports, checksums,
private file handling, disabled/default retention, exact archive/database matching
and transactional prune guards. See [audit-operations.md](audit-operations.md).

Run the Docker/age safety suite with tools required (also a CI job):

```sh
UNBOTTLE_OPS_TESTS_REQUIRED=1 UNBOTTLE_AGE=/path/to/age \
  python3 -m unittest -v deploy/ops/test_unbottle_ops.py
```

These use real encrypted synthetic archives and owned disposable labelled Docker
volumes, including concurrent destination creation, failed decryption, malicious
archive entries and service-owned secrets. The production-image smoke job checks
non-root runtime and readiness. The longer optional upgrade/full/Litestream/
snapshot rehearsal and its prerequisites are in
[recovery-operations.md](recovery-operations.md#repeatable-synthetic-rehearsal).
