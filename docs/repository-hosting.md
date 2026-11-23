# Git repositories hosted by Unbottle

The first phase-two milestone adds repository browsing, native Git smart HTTP,
branch administration and protected native PR merges. Git is the only versioning
backend implemented. GitHub mirrors can be browsed here; their source branches
are still managed on GitHub. No GitHub account, bot or OAuth connection is needed
for repositories hosted entirely by Unbottle.

## Create, clone and push

Sign in to the approved workspace, create a hosted repository from the inbox or
repository directory, and open its **Code** page. The creator receives a native
administrator grant. Use **Access** to grant other active workspace members
read, write or admin permission. Workspace membership alone gives no access.

An empty repository shows the first-push instructions. Its clone URL uses the
stable repository ID, for example:

```sh
git clone https://unbottle.example.com/git/7.git notes
cd notes
# Add files and commit normally, then:
git push -u origin HEAD:main
```

Use any username and an Unbottle API token as the password when Git prompts.
Create the token under **Settings → API tokens**, and use a suitable system Git
credential helper. Do not put tokens in URLs, command arguments or Git config.
Tokens are workspace-bound, expire, and stop working when revoked or when the
person loses the required membership or repository grant. Browser session
cookies do not authenticate Git requests.

The Unbottle CLI can supply its saved token through its credential helper:

```sh
unbottle auth login
unbottle repo create notes
unbottle repo info notes
unbottle repo clone notes
```

The clone URL contains no credentials. The CLI helper answers only for the
configured Unbottle server. It does not transfer GitHub credentials to Git.
The existing `unbottle repo push` command uploads a bundle; it is not an alias
for standard Git push. Standard Git supports clone, fetch, pull and push over
HTTPS. There is no SSH Git endpoint in this milestone.

## Browse a particular version

The repository directory links to code, history, branches, settings and access.
Choose a branch or tag, navigate directories, and open a file. Each result
identifies the exact commit used. **Permalink** pins that commit in the URL,
so a later push does not change the linked content. History pagination also
stays pinned to its initial revision; path history does not follow renames.

Files are shown as text, not rendered as HTML or Markdown. Binary files have
download links. Symlinks and submodules are described without following them.
Only byte-identified PNG, JPEG, GIF and WebP files can preview inline; raw
downloads otherwise use attachment disposition and a sandbox policy.

Repository reads have explicit bounds: 5,000 entries per directory, 1 MiB of
text per file, 20 MiB per raw download, 1,000 branches and tags each, and at most
100 commits per history page. Truncation is reported. The browser initially
renders 3,000 file lines; files over 4,000 lines are not syntax-highlighted.

Agents can browse without a checkout through MCP tools `get_repo`,
`list_repo_refs`, `list_repo_tree`, `read_repo_file` and `repo_history`. Pass a
response's `revision.id` to later reads to keep them on the same state. Revision
objects are `{ "backend": "git", "id": "<full commit SHA>" }`; this does not
claim support for another versioning engine. The CLI also offers:

```sh
unbottle repo ls notes src --rev main
unbottle repo cat notes src/main.go --rev main
unbottle repo log notes src/main.go --rev main
```

## Branches and protection

Writers can create branches and delete non-default branches when protection
allows. Deletion names the exact commit the user saw; a concurrent push causes
a refusal instead of deleting the new work. Administrators can change the
description, default branch and protection rules. The default branch cannot
be deleted.

A rule names an exact branch or a glob (`release/*`; `*` matches within one
path segment). Exact names take precedence; otherwise the first matching rule
by ID applies. Available rules include:

- require a PR instead of direct updates;
- require 0–10 approvals at the current PR head from other active members with
  repository access;
- block while a reviewer's latest verdict requests changes;
- require submitted line-comment threads to be resolved;
- require named [checks](checks.md#required-checks) (at most 20) to have passed
  on exactly the content that moves the branch;
- explicitly allow force pushes or deletion.

There is no administrator bypass of the active rule. An administrator can
change the rule, which is audited. Creating a not-yet-existing branch is allowed
even when its name matches a PR-only rule; protect an initialized integration
branch before opening routine write access.

Every ref write checks the same policy: Git push, bundle upload, branch API,
native merge and the land of a change. A change lands on a branch whose rule
needs a pull request or approvals only through its review, with the same
readiness rules as a native merge; see
[review of a change](changes.md#review-of-a-change). Required checks are decided
in the transaction that moves the branch, for every one of those writes,
including the creation of a branch the rule matches; a push, bundle or branch
that does not meet them is refused with `checks_required`, naming each check
and its state. Approvals and required checks are for the content that was
examined, not for the merged result: a merge or land onto a target that moved
since is that content merged onto the new tip. A required check today proves
only that someone with `write` access reported it as passed on that commit; see
[who may report](checks.md#who-may-report-a-required-check). Tags can be created by writers; moving or deleting one requires
admin. Internal namespaces such as `refs/unbottle/` cannot be written through
Git. They are omitted from advertisements, but hidden refs are not an object
confidentiality boundary: repository readers can read that repository's source
objects. That is why the published view of a workspace-readable repository is
served from a separate object store, described below, and not from hidden refs.

Bundles now respect branch protection. Non-fast-forward bundle updates require
`force=1` and a policy that allows them. Optional repeated
`expect=<branch>:<old SHA>` parameters assert the expected previous values.
Bundle imports are atomic across their branch updates. Git pushes support
`--atomic`; ordinary multi-ref pushes can accept some refs and refuse others.

## Published branches

A repository administrator can make a hosted repository readable by its whole
workspace (`UNBOTTLE_REPO_VISIBILITY=on`, then **visibility** `workspace`; see
[repository permissions](repository-permissions.md#workspace-readable-repositories-and-published-branches)).
Members without a grant then read and clone only the publications: branch names at
the exact commits someone published. With `UNBOTTLE_PUBLIC_REPOS=on` as well,
**visibility** `public` also lets anyone outside the workspace, with or without an
account, read and clone the same publications from the same published store (see
[public repositories](repository-permissions.md#public-repositories)). They read them in
the web app at `/public/repos/{id}`, where members with the full view find the address
on the Access page and in the repository header: Code and History of the published
branches, raw downloads and previews without signing in. Git has two addresses, one for
anyone and one for members; their contract is in
[public repositories](repository-permissions.md#public-repositories). These pages
don't update live; a withdrawal or a switch away from `public` applies on the visitor's
next request.

The publications in the database are the only source of truth. Readers never touch
the repository's own store: they read a **published store**, an immutable bare
repository derived from the publications.

- Every publish, withdrawal or visibility switch builds a complete new published
  store in a fresh server-generated directory under `published/` in the mirror
  root. It holds one pack with the objects reachable from the published commits
  (`git pack-objects` from the repository's own store into `git index-pack
  --strict`), exactly one ref per publication, no tags, no other refs, no alternates, and a
  `HEAD` naming the default branch if it is published, otherwise a published
  branch, or `main` when nothing is published. No Git transport is used and
  `protocol.allow` stays `never`.
- The new store is verified before use: its complete ref listing, symbolic refs
  included, must equal the publications, `HEAD` must name a published branch, and
  `git fsck --connectivity-only` must pass. Then one database transaction, under the
  repository's ref lock, rechecks the caller and the current publications and
  switches the publications and the store path together. A store is never changed
  after it is in use.
- If the build or the transaction fails, the request fails, the previous
  publications and store stay in place and the new directory is removed.
- The superseded store is removed right after the switch. A request already
  streaming from it, such as a clone in progress, either finishes from the store
  it started with (its open files survive the removal) or fails mid-stream. A
  request that selected it but hasn't started answers an error status
  (`503 published_view_unavailable` over Git). A retry succeeds against the new
  store. No request ever reads another store's content, because store
  directories are never reused.
- Every `workspace` or `public` repository has its own store, including one with nothing
  published: a store with no refs, which clones as an empty repository.
- A store is served only after the running server has verified it against the
  publications, once per store. If a store is missing or doesn't match, the request
  takes the repository's lock and verifies or rebuilds it once. If that fails, the
  published view of that repository (REST, MCP and Git) answers
  `503 {"reason":"published_view_unavailable"}` and nothing is served from it; the
  full view is unaffected, and the repository still appears in the list (with an
  empty `defaultBranch`), because the list reads the database.
- Public requests (no credentials, or another workspace's) never take the lock,
  verify or rebuild: they are served only from a store this process has already
  verified, otherwise they answer `503 published_view_unavailable`. A broken store
  can't be made to rebuild over and over by anonymous traffic.
- At start, with the setting on, the server verifies or rebuilds the store of every
  `workspace` and `public` repository, then deletes every directory under `published/` that no
  repository references. With the setting off it does neither and serves nothing.
- Ref writes (Git push, bundle import, the branch API, branch deletion,
  default-branch changes and native merges) never touch publications or published
  stores. A failed audit write, an older version of Unbottle, or a branch deleted
  and recreated cannot publish anything.

Every change rebuilds the whole store, so it takes time proportional to the
published history. On this repository's own history (47 commits, 1,225 objects,
1.2 MiB packed), building and verifying a store takes about 0.14 s on a 24-thread
workstation.

A build copies only from the repository's own store. The server never prunes that
store, so a published commit stays there even after its branch is deleted or
rewritten. If an operator prunes it by hand (for example with `git gc --prune`),
the published store in use keeps serving the publication, but any change that
needs a new build answers `409 {"reason":"published_commit_missing","publications":[…]}`
naming the affected publications. Withdrawing them, or publishing their branches
again at commits the repository has, resolves it; that request itself goes
through. Until then the published store holds the only copy of those commits, and
a lost published store can't be rebuilt: back up `published/` together with the
rest of the repository storage. `public` needs no migration: the value is checked
in code, and an older server that doesn't know it serves such a repository as it
serves any other non-`workspace` value, as private, and refuses to switch it until the
server is upgraded again. Migration 019
adds the `visibility` and `published_store` columns and the `published_branches`
table (repository, name, commit, who, when); every existing repository stays
`private`. Code from before this migration ignores them and serves every
repository as private. After rolling back to it and forward again, the
publications are exactly as they were before the rollback.

## Review and merge

Push a feature branch, choose **New PR**, and select the hosted repository and
its base and head branches. Other authorized members review through the same
discussion and diff UI. Native merge supports merge commits, squash and
fast-forward when applicable; rebase merge is not supported.

The review page offers a verdict, a merge or a land only once every changed
line of the range on screen has loaded (lines still load lazily for reading;
opening one of those dialogs loads the rest). If a batch of lines or the
walkthrough fails to load, the page says so and offers Retry, and a verdict draft
is kept. Each of those requests names the head on screen, so a push meanwhile is
refused rather than acted on; enabling auto-merge takes the same
`expectedHeadSha`. The revision on screen is the one whose every hunk, or every
file without text hunks, the walkthrough places; the checks pill and inline
findings are shown only for it. When a writer's first status read fails, the
review bar says merging or landing waits for it and offers Check again. When the
merge dialog's status is for an earlier revision than the one shown, its Check
again reads the status again; when it is for a newer revision than the page
shows, the dialog says so and points at the page's Refresh. These controls read
only the status.

The merge dialog identifies its head and base, and lists each check the
target's rule requires with its state on the head. The server rechecks
permissions, current refs and target protection, required checks included,
before moving the base. A changed head or
expected base requires a refresh. Approvals name the exact head they reviewed;
a later push needs new approvals when the rule requires them. Native merges
have a durable recovery intent for an interrupted ref/database update.

A pull request that reviews a change has no branch: its head is a hidden ref,
`refs/unbottle/review/<change>`, and its merge control lands the change through
the change queue instead of merging (see
[review of a change](changes.md#review-of-a-change)). Approvals there cover the
change's content at the reviewed revision; when the target moved since, the
landed commit is that content merged onto the new tip.

Agents and tools can report [checks](checks.md) on any commit of a hosted
repository, and the review page shows them for the revision shown. They record
results; a protection rule can require some of them to have passed (above).
There is no native CI runner, no native auto-merge, signed-commit policy,
code-owner policy or merge queue yet. Approval and thread rules are not a claim that tests have
run. Approvals exclude the PR
author, but do not exclude every contributor or the last person who pushed;
stricter reviewer-independence policies remain future work. Existing GitHub-backed
merges and GitHub protection remain separate and unchanged.

## Serving and operating Git

`UNBOTTLE_GIT_HTTP=on` (default) enables `/git/{repoId}.git` and, for `public`
repositories, `/public/git/{repoId}.git`. Set it to `off` to
disable Git transport. `UNBOTTLE_REPO_VISIBILITY=on` (default `off`) allows
administrators to make repositories readable by their workspace, as described in
[Published branches](#published-branches), and `UNBOTTLE_PUBLIC_REPOS=on` (default
`off`) additionally allows `public` repositories, whose published branches can be
cloned from `/public/git/{repoId}.git` (see
[public repositories](repository-permissions.md#public-repositories)). Repository browsing and bundle imports remain available;
turning transport off does not make a repository read-only through other APIs.
The proxy must route `/git/` and `/public/git/` to the app and preserve `Authorization` and Git
content types. Use HTTPS outside loopback development.

Only smart HTTP discovery, upload-pack and receive-pack routes exist. There are
no dumb HTTP object paths, archive service, client hooks or arbitrary remote
helpers. Incoming packs are verified in quarantine. Before refs move, the server
rechecks the actor's token/session, current local grant, membership and protection.

Server limits are 512 MiB per incoming pack/bundle, 30 minutes per Git request,
and eight concurrent Git operations for members. Clones and fetches through the
public Git address, and another workspace's reads of a `public` repository, have their own
four (see [public repositories](repository-permissions.md#public-repositories)). Proxies and tunnels may impose smaller
body or duration limits; the server limit does not override those. The staging
tunnel's maximum successful push size has not been measured. Shallow pushes
are not supported; partial-clone filtering and Git LFS are not implemented.
Repository storage quotas and automatic source-object garbage collection remain
future work; monitor disk space and keep writes limited to trusted members. The
server's Git commands never start Git's background maintenance or automatic `gc`:
those that could (its fetches into mirrors) run with `gc.auto=0` and
`maintenance.auto=false`, as do the commands it runs through its hardened wrapper.
Repacking and garbage collection of repository storage are therefore the operator's
job until a maintenance job exists (source-storage maintenance is in the
[backlog](backlog.md#p3-evaluate-after-the-pilot)); only what the Git configuration
in effect (the repository's own, or the server user's global or system configuration)
asks a command to do itself, such as `fetch.writeCommitGraph`, still happens during
that command.

Migration 024 adds each protection rule's required checks
(`required_checks`, a JSON list); existing rules require none.

Migration 020 links a pull request to the change it reviews (`change_id`,
unique) and records the change head and save count its current revision was
captured from; existing pull requests are left unlinked.

Migration 014 adds descriptions, branch protection and native merge intents.
Migration 015 records which intent claimed a merge's branch update, so recovery
can distinguish concurrent requests that compute the same commit.
Pending intents saved before that migration retain the earlier commit-based
recovery; their original update ownership cannot be reconstructed.
Back up the database, complete repository storage and media consistently before
upgrading. Hosted code has no upstream copy to reconstruct it from. Litestream
replicates SQLite only. Use the stopped-writer full backup/restore procedure in
[recovery operations](recovery-operations.md) and store an encrypted copy off-host.
Rolling back the database alone can separate source refs from their review and
permission records; do not discard hosted work received after the backup point.

The server still assumes a single process per database and repository store.
WorkOS live offboarding, deployment encryption and live-provider recovery gates
remain in [security](security.md) and [the pilot checklist](pilot-checklist.md).
