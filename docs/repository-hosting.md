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
- explicitly allow force pushes or deletion.

There is no administrator bypass of the active rule. An administrator can
change the rule, which is audited. Creating a not-yet-existing branch is allowed
even when its name matches a PR-only rule; protect an initialized integration
branch before opening routine write access.

Every ref write checks the same policy: Git push, bundle upload, branch API and
native merge. Tags can be created by writers; moving or deleting one requires
admin. Internal namespaces such as `refs/unbottle/` cannot be written through
Git. They are omitted from advertisements, but hidden refs are not an object
confidentiality boundary: repository readers can read that repository's source
objects. Private future workspaces need a separate authorization design.

Bundles now respect branch protection. Non-fast-forward bundle updates require
`force=1` and a policy that allows them. Optional repeated
`expect=<branch>:<old SHA>` parameters assert the expected previous values.
Bundle imports are atomic across their branch updates. Git pushes support
`--atomic`; ordinary multi-ref pushes can accept some refs and refuse others.

## Review and merge

Push a feature branch, choose **New PR**, and select the hosted repository and
its base and head branches. Other authorized members review through the same
discussion and diff UI. Native merge supports merge commits, squash and
fast-forward when applicable; rebase merge is not supported.

The merge dialog identifies its head and base. The server rechecks permissions,
current refs and target protection before moving the base. A changed head or
expected base requires a refresh. Approvals name the exact head they reviewed;
a later push needs new approvals when the rule requires them. Native merges
have a durable recovery intent for an interrupted ref/database update.

There is no native CI runner, required external-check registration, native
auto-merge, signed-commit policy, code-owner policy or merge queue yet. Approval
and thread rules are not a claim that tests have run. Approvals exclude the PR
author, but do not exclude every contributor or the last person who pushed;
stricter reviewer-independence policies remain future work. Existing GitHub-backed
merges and GitHub protection remain separate and unchanged.

## Serving and operating Git

`UNBOTTLE_GIT_HTTP=on` (default) enables `/git/{repoId}.git`. Set it to `off` to
disable Git transport. Repository browsing and bundle imports remain available;
turning transport off does not make a repository read-only through other APIs.
The proxy must route `/git/` to the app and preserve `Authorization` and Git
content types. Use HTTPS outside loopback development.

Only smart HTTP discovery, upload-pack and receive-pack routes exist. There are
no dumb HTTP object paths, archive service, client hooks or arbitrary remote
helpers. Incoming packs are verified in quarantine. Before refs move, the server
rechecks the actor's token/session, current local grant, membership and protection.

Server limits are 512 MiB per incoming pack/bundle, 30 minutes per Git request,
and eight concurrent Git operations. Proxies and tunnels may impose smaller
body or duration limits; the server limit does not override those. The staging
tunnel's maximum successful push size has not been measured. Shallow pushes
are not supported; partial-clone filtering and Git LFS are not implemented.
Repository storage quotas and automatic source-object garbage collection remain
future work; monitor disk space and keep writes limited to trusted members.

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
