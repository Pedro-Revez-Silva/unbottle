# Repository permissions, hosted repositories and the GitHub bot

This page covers who can use a repository in Unbottle, how that is managed, and whose
GitHub credentials send review work to GitHub. It adds to [security.md](security.md),
which describes identity, tenants, sessions and revocation.

Status: implemented and covered by synthetic tests (Go: `server/internal/api/repo_permissions_test.go`,
`server/internal/api/published_branches_test.go`, `server/internal/db/migrate12_test.go`,
`server/internal/db/migrate19_test.go`; browser: `web/e2e/repo-access.spec.ts`). It has not been
tested against a live WorkOS project or a live GitHub App.

## Three separate decisions

| Decision | Values | Who changes it | Default |
| --- | --- | --- | --- |
| **Authority**: who may access the repository | `github`: each person's own linked GitHub permission. `local`: grants made in Unbottle | A repository administrator, after typing the repository name to confirm | `github` for GitHub repositories, `local` for repositories hosted by Unbottle |
| **Grants** (local authority only) | `read`, `write`, `admin` per workspace member | Repository administrators | The person who switched the repository, or who created it, is its administrator |
| **Transport**: whose credentials copy review work to GitHub | `user`: each person's own linked account. `bot`: the server's GitHub App or bot token | A repository administrator, after typing the repository name to confirm | `user` |
| **Visibility** (hosted repositories with local authority only) | `private`: grants only. `workspace`: every active member of the workspace can also read the branches that were published | A repository administrator, after typing the repository name to confirm, when the server enables it | `private` |

Each decision is independent. The transport never grants access, and the bot's access to
GitHub never makes a repository visible to anyone. A WorkOS workspace role grants no
repository content either.

Existing deployments are unchanged until an administrator acts. Every repository keeps
GitHub permissions, user transport and private visibility.

## Effective access

Access requires all of the following:

1. an active, recently verified membership of the repository's workspace, as described in [security.md](security.md);
2. one of these, depending on the repository's authority:
   - `github`: the caller's own linked GitHub account has permission, verified with GitHub. This is unchanged;
   - `local`: a `local` grant for the caller. No GitHub account is needed.

A `workspace` repository adds one exception, described in
[Workspace-readable repositories](#workspace-readable-repositories-and-published-branches):
an active member without a grant can read its published branches and nothing else.

Reads need `read`. Changes need `write`. GitHub-style review actions need only `read`:
comments, reviews, viewed state, media and walkthrough proposals. Resolving a thread needs
`write` unless the caller started the thread or authored the PR. This is refused before
anything changes in Unbottle, whatever the transport. Access settings need `admin`.
Development mode still treats its single local user as an administrator of everything.

Local grants are read from the database on every check. They are not cached, so a
revocation applies to the next request, to live events and to queued work.

## Moving a GitHub repository to Unbottle permissions

`PUT /api/repos/{repo}/access/authority` with
`{"authority":"local","confirm":"<repo name>"}`. In the UI, use **Access → Switch to Unbottle permissions…**.

- The caller must be an administrator under the current authority. For a GitHub repository, that means the caller's own GitHub permission is `admin`. Write access, the WorkOS `admin` role and the bot's access do not qualify.
- One transaction switches the authority, removes the repository's GitHub-verified grants and makes the caller a local `admin`. From then on, other people need a grant, including GitHub collaborators.
- Switching back (`"authority":"github"`) needs a local administrator and the same confirmation. It removes every local grant, so a later switch starts again from the administrator who makes it. A repository can return to GitHub permissions only if it has a verified GitHub repository ID and no identity conflict.
- Both directions are audited as `repo.authority_changed`.

GitHub still enforces its own permissions, branch protection and required reviews for
anything Unbottle sends to GitHub. Local authority decides only who uses the repository in Unbottle.

## Managing grants

| Endpoint | Who | Notes |
| --- | --- | --- |
| `GET /api/repos/{repo}/access` | Anyone who can read the repository | Shows the authority, transport, visibility, whether the server allows visibility changes (`visibilityAvailable`) and the caller's permission. Administrators also see grants and workspace members. The published view gets `404` |
| `PUT /api/repos/{repo}/access/grants/{userId}` `{"permission":"read\|write\|admin"}` | Repository admin | Only for local authority. The target must be an active member of this workspace |
| `DELETE /api/repos/{repo}/access/grants/{userId}` | Repository admin | Only for local authority |

- **No self-escalation:** only administrators can change grants.
- **Last administrator:** the last administrator who is still an active member can't be demoted or removed (`409`). Another administrator must be appointed first.
- **Membership:** grants can't name users outside the workspace or inactive users (`422`). When WorkOS ends someone's membership, their grants in that workspace are deleted, as before.
- **Effects:** every change is audited (`grant.local_set`, `grant.local_revoked`). Lists refresh across the workspace. The affected person's open pages receive an `access` event, reload their data, and drop a review they can no longer read without any click.

### Workspace administrators

People with the WorkOS role `admin` get these endpoints:

- `GET /api/admin/repos`: the workspace's repository inventory. It shows names, authority, transport, whether a repository is hosted, and the number of active administrators. It shows no content.
- `POST /api/admin/repos/{repo}/recover-admin` `{"userId":N,"confirm":"<repo>"}`: appoint an administrator for a local-authority repository that has no active administrator left. The appointee must be another active member, never the workspace administrator themselves. This never applies to a GitHub-permission repository. It is audited as `repo.admin_recovered`.

The Settings page shows the inventory and the audit-log download to workspace administrators.

## Workspace-readable repositories and published branches

A repository hosted by Unbottle with local authority can be made readable by its whole
workspace while keeping work in progress private. Readers without a grant see only
**publications**: a branch name and one exact commit that a person chose to publish.

- People with a grant (`read`, `write` or `admin`) keep the **full view**, unchanged. They
  see every branch, PR and setting their grant allows, and branch listings show each
  branch's publication.
- An active member of the workspace without a grant gets the **published view**. They can
  list the repository, read its detail, list the published branches, browse trees, read and
  download files and read history at a published branch or at a commit reachable from one,
  through REST, the MCP repository tools and Git clone or fetch with their API token. They
  see each published branch at its published commit, never at a later one.
- Everything else answers exactly as for a branch, commit or repository that does not
  exist: unpublished branches and commits, tags, PRs and their lists, inbox entries,
  stacks, comments, media, the Continuous Lab, the access and settings pages, protection
  rules, branch administration and bundle imports. A push, or a request for the push
  advertisement, is refused with the usual "you need write access" answer before any ref
  or command is read, so the answer is the same whether or not the target branch exists.
- People in other workspaces see nothing, as before.
- Workspace administrators (the WorkOS `admin` role) still see the workspace audit log and
  repository inventory, which name private branches and commits of pushes. That is
  unchanged by this feature.

### What publishing means

- **Publishing is explicit and per commit.** Only the publish action, the withdraw action
  and the visibility switch change what the published view shows.
- **Pushing to a published branch does not publish.** A push, force-push, bundle import,
  branch deletion or recreation, default-branch change or merge into a published branch
  leaves its publication exactly as it was. To show newer work, publish the branch again
  at its new commit. There is no automatic following yet.
- **Withdrawing does not recall what was already fetched.** A clone or a downloaded file
  that a reader already has stays with them.
- A publication outlives its branch: if the branch is deleted, the published commit stays
  readable until someone withdraws it.
- Merged commits become readable only when someone publishes the branch they landed on.
  At that point everything reachable from the published commit is readable, including the
  messages of merged commits.

### Turning it on

The server must allow it: `UNBOTTLE_REPO_VISIBILITY=on` (default `off`; also `1`/`true`
and `0`/`false`; any other value stops the server). While it is `off`, the three endpoints
below answer `404 {"reason":"repo_visibility_disabled"}`, every repository is served as
private, and recorded visibility and publications are kept for when it is turned back on.

### Contract

**Switch visibility**: repository administrator, rechecked inside the transaction that
makes the change.

```http
PUT /api/repos/notes/access/visibility
{"visibility":"workspace","confirm":"notes"}
→ 204
```

- `visibility` is `private`, `workspace` or, when [public repositories](#public-repositories)
  are on, `public` (otherwise `400`; `public` while they are off is
  `400 {"reason":"public_repos_disabled"}`). `confirm` must be the repository name (`400`),
  as for the authority switch.
- `409` when the repository already has that visibility, or for `workspace` or `public`
  when it isn't hosted by Unbottle with Unbottle permissions.
- Before switching a repository to `public`: the authors' and committers' names and email
  addresses in every published commit become readable by anyone (see
  [public repositories](#public-repositories)).
- From `private` to `workspace` or `public` publishes the default branch at its current
  commit if it exists, and nothing else. Between `workspace` and `public` the publications
  and the published copy stay as they are; only the audience changes. To `private` removes
  every publication and the published copy. A repository can be switched from `public`
  to `workspace` or `private` while `UNBOTTLE_PUBLIC_REPOS` is off.
- `expectedBranch` and `expectedRevision` (optional, given together) name what the switch
  publishes: the branch and commit a switch away from `private` would publish, or `""` and
  `""` for nothing (as from `workspace` or `public`, which publishes nothing new). When
  given, the server first rechecks after the request takes its lock that the caller is
  still an administrator of the repository (otherwise it answers exactly as to any
  non-administrator, `403` or `404`, saying nothing about the repository), then re-reads
  the repository and checks
  them against what the switch would publish from the level it has then: `409
  {"reason":"first_publication_changed","branch":…,"revision":…}` (what it would publish
  now), changing nothing, if either differs; the switch is then decided on that fresh read
  and publishes exactly the branch and commit it checked. If what it would
  publish can't be read, it fails with nothing changed. Without them, the request is
  decided exactly as before.
- Audited as `repo.visibility_changed`: `{"from":"private","to":"workspace","published":["main"]}`,
  `{"from":"workspace","to":"public"}` or `{"from":"public","to":"private","withdrawn":2}`.

**Publish a branch at the commit you saw**: `write`.

```http
POST /api/repos/notes/published-branches
{"name":"feature","expectedRevision":"5ee1d2eacbf9fddaefe47e90774d2637bbb5b629"}
→ 201 (first publication) or 200 (moved, or already at that commit)
{"name":"feature","ref":"refs/heads/feature","revision":{"backend":"git","id":"5ee1d2eacbf9fddaefe47e90774d2637bbb5b629"},
 "published":true,"publishedBy":7,"publishedAt":"2026-11-22T10:00:00Z"}
```

- Allowed only when `expectedRevision` is the branch's current commit:
  `409 {"reason":"stale_ref","expected":…,"actual":…}` otherwise. A missing branch is
  `404 revision_not_found`. Other errors: `400 invalid_input`, `400 expected_revision_required`,
  `400 invalid_revision`, `409 not_workspace_visible` (the repository is private).
- In a `public` repository, while both settings are on, a publication is readable by
  anyone at once; publish and withdraw work exactly as in a `workspace` repository.
- Publishing an already published branch moves its publication to the new commit.
- If an operator pruned a published commit from the repository's store by hand, a
  publish or withdrawal that needs a new published copy answers
  `409 {"reason":"published_commit_missing","publications":["old"]}`, unless the request
  itself withdraws those publications or publishes their branches again; see
  [repository hosting](repository-hosting.md#published-branches).
- Git can't hold two refs where one name is a directory of the other, so `feature` and
  `feature/v2` can't both be published: `409 {"reason":"publication_conflict","conflictsWith":"feature"}`.
  Withdraw the other publication first.
- The caller's credential and write grant are rechecked after the request takes the
  repository's lock and again in the transaction that records the change. Every change is
  recorded with its audit entry or not at all.
- Audited as `branch.published`: `{"branch":"feature","revision":"<sha>"}`, plus
  `"previous":"<sha>"` when it moved.

**Preview what publishing makes readable**: `write`, with the same refusals as publishing
(`404 repo_visibility_disabled`, `409 not_workspace_visible`, `404 revision_not_found`,
`400 invalid_input`).

```http
GET /api/repos/notes/published-branches/preview?name=feature
→ {"name":"feature","revision":{"backend":"git","id":"<branch tip>"},"publication":null,
   "level":"workspace","audience":"workspace","conflictsWith":null,"wholeHistory":42,
   "becomesReadable":{"total":12,"commits":[…the newest 10…],"oldest":{"sha":"…","subject":"…","authorName":"…","authorDate":"…", …}}}
```

- `becomesReadable` counts the commits reachable from the branch's current tip that no
  publication makes readable yet, computed against every current publication, also one
  whose commit was pruned from the repository's store (it is still in the published
  copy). `commits` are the newest ten of them, and `oldest` the last one when there are
  more than ten, otherwise `null`. Commits are shaped as in `history`.
- `wholeHistory` is the number of commits reachable from the tip; `publication` is the
  branch's current publication, if any; `conflictsWith` names a publication that makes the
  name unpublishable (see `publication_conflict`).
- `level` is the stored level and `audience` the level in effect: who can read
  publications.

**Preview a visibility switch**: `admin`, with the same refusals as the switch.

```http
GET /api/repos/notes/access/visibility/preview?to=public
→ {"level":"private","audience":"private","target":"public",
   "firstPublication":{"branch":"main","revision":{"backend":"git","id":"<sha>"}},"published":[]}
```

- `firstPublication` is what switching away from `private` publishes (the branch `HEAD`
  names, at its current commit), or `null` when nothing would be, or when the repository
  isn't private. `published` names the current publications, which a switch to `public`
  makes public as they are and a switch to `private` removes.

**What a confirmation guarantees.** What gets published is exactly the branch, at exactly
the commit, that the confirmation named. Everything else a confirmation shows is a snapshot
taken when it was opened, and says so. Both previews are information computed when asked:
they reserve nothing and bind no later request. A publish names its branch and
`expectedRevision`; a switch away from `private` names `expectedBranch` and
`expectedRevision`; a branch that moved, or a switch that would now publish another branch
or commit, is refused with nothing changed.

Two things are kept apart:

- *Information that doesn't bind the confirmation:* the commits listed and their counts,
  the previous publication and who made it, the other publications, and who can read
  them. A change to any of these between the preview and the request doesn't, by itself,
  refuse it.
- *Conditions the action itself still requires,* checked when it runs whatever the
  preview said: for publishing, that the feature is on, the caller can still write, the
  repository is still workspace-readable or public (`not_workspace_visible` otherwise), no
  publication blocks the name, and the published copy can be rebuilt; for the switch, that
  the caller is still an administrator and the level asked for is still a change.

**Withdraw a publication**: `write`. A name with slashes is written as is, as for branch
deletion.

```http
DELETE /api/repos/notes/published-branches/team/feature
→ 204
```

- `404 {"reason":"not_published"}` when there is no such publication. A publication whose
  branch was deleted can still be withdrawn.
- Audited as `branch.withdrawn`: `{"branch":"team/feature","revision":"<sha>"}`.

**Full-view additions.** `GET /api/repos/{repo}` and each full-view item of
`GET /api/repos` gain `"visibility"`, `"view":"full"` and `"visibilityInEffect"`: the stored
level as it applies now, which is `private` while `UNBOTTLE_REPO_VISIBILITY` is off or the
repository isn't hosted by Unbottle with Unbottle permissions, and `workspace` for a
`public` repository while `UNBOTTLE_PUBLIC_REPOS` is off. `GET /api/repos/{repo}/access`
gains `"visibility"`, `"visibilityAvailable"` (whether the server setting is on) and
`"publicAvailable"` (whether `public` can be chosen).
`GET /api/repos/{repo}/refs` gains, per branch, `published` and `publication`, and lists
publications whose branch no longer exists:

```json
{"branches":[{"name":"feature","ref":"refs/heads/feature","revision":{"backend":"git","id":"<branch tip>"},
  "default":false,"protected":false,"protectionId":null,"published":true,
  "publication":{"revision":{"backend":"git","id":"<published commit>"},"moved":true,
                 "publishedBy":7,"publishedAt":"2026-11-22T10:00:00Z"},
  "updatedAt":"…"}],
 "publishedWithoutBranch":[{"name":"old","ref":"refs/heads/old","publication":{…,"moved":true}}],
 "defaultBranch":"main","head":{…},"tags":[…],"truncated":false}
```

`publication` is `null` for unpublished branches. `moved` is true when the branch's
current commit differs from the published one, or the branch is gone.

**Published-view shapes.** A member without a grant gets reduced shapes without
permissions, protection rules, authority, transport or GitHub linkage:

```json
GET /api/repos → [{"id":3,"name":"notes","description":"","visibility":"workspace","view":"published",
                   "defaultBranch":"main","clone":{"http":"https://unbottle.example.com/git/3.git","enabled":true}}]
GET /api/repos/notes → the same fields plus "backend":"git","head":{"backend":"git","id":"<sha>"},"empty":false
GET /api/repos/notes/refs → {"branches":[{"name","ref","revision","default","published":true,"updatedAt"}],
                             "tags":[],"defaultBranch":"main","head":{…},"truncated":false}
```

`defaultBranch` is the repository's default branch when it is published, otherwise a
published branch or `main`. If the repository's published copy can't be served, its
published-view requests answer `503 {"reason":"published_view_unavailable"}`, and its
list item has an empty `defaultBranch`. Existing clients keep working: every added field is new, and
only members without a grant, who previously got `404`, receive the reduced shapes.

How published copies are built and served is described in
[repository hosting](repository-hosting.md#published-branches).

### Public repositories

A `public` repository is everything a `workspace` repository is, and its published view is
also readable by anyone who isn't a member of its workspace: people with no account, and
people signed in to another workspace. They see exactly the publications, at their
published commits, from the same published copy, and nothing else. Members of the
repository's own workspace are unaffected and keep using the routes above.

**Turning it on.** `UNBOTTLE_PUBLIC_REPOS=on` (default `off`; same values as
`UNBOTTLE_REPO_VISIBILITY`, which must also be `on`). While either is `off`, the public
namespace answers for every repository as for one that doesn't exist (for Git, see
[Git](#public-repositories)), and
nothing can be switched to `public`. With only `UNBOTTLE_PUBLIC_REPOS` off, a `public`
repository behaves exactly as `workspace` for its members, and it can still be switched to
`workspace` or `private`. With `UNBOTTLE_REPO_VISIBILITY` off, it is served as private and
the visibility endpoint is disabled, as for every repository.

**Public namespace.** Addressed by the repository's ID, read-only, and limited to the
published view's read routes, with the same reduced shapes, parameters and bounds:

```http
GET /api/public/repos/3                  → the published detail (see above)
GET /api/public/repos/3/refs             → published branches only; tags is always []
GET /api/public/repos/3/resolve?revision=main
GET /api/public/repos/3/tree?revision=main&path=src
GET /api/public/repos/3/blob?revision=main&path=README.md
GET /api/public/repos/3/raw?revision=<sha>&path=logo.png
GET /api/public/repos/3/history?revision=main&path=src&limit=30
```

- These rules apply to canonical paths. The router first answers a path that isn't
  canonical, such as one with a doubled slash, with a `301` to the canonical path, without
  repository content and without these headers.
- `HEAD` works on each of them. Any other method on any path under `/api/public/` is
  `405 {"reason":"method_not_allowed"}` with `Allow: GET, HEAD`, whatever the repository.
  Other paths under `/api/public/` are `404 {"reason":"not_found"}`.
- A repository that is private, `workspace`, `public` while a setting is off, or doesn't
  exist answers the identical `404 {"error":"repository not found","reason":"repo_not_found"}`,
  as does an ID that isn't a canonical positive number. Unpublished branches, tags, commits
  and paths answer exactly as missing ones, because they aren't in the published copy.
- `blob`'s `rawUrl` points into the public namespace.
- The public namespace never reads a cookie or token, so a signed-in caller, whatever their
  workspace or grant, gets byte for byte the anonymous answer. It sets no cookie, and
  nothing its answers take from accounts, workspaces, grants, publication records or
  storage names a person, workspace, grant or path. `publishedBy` and `publishedAt` are not
  in any published-view shape, so a public reader doesn't learn who published a branch or
  when.
- Published commits are served exactly as they were made, so all the attribution recorded
  in them is public: `history` shows the author and committer names, and a clone also
  carries the email addresses, as in any Git repository. That includes commits Unbottle
  writes itself, which record members by display name and the address
  `user-<id>@users.noreply.unbottle`, containing their Unbottle user ID: a native merge or
  squash names the member who merged it, and a landed change names the change's owner as
  author and whoever landed it as committer. Publishing a commit publishes all of this;
  check it before publishing.
- Every answer, errors included, carries `Cache-Control: no-store`,
  `X-Content-Type-Options: nosniff` and `Referrer-Policy: same-origin`; `raw` keeps its
  sandboxing `Content-Security-Policy` and download disposition. Nothing is cacheable, so
  withdrawing a branch or closing the repository takes effect for the next request, also
  through shared caches.
- There is no listing or search of public repositories: a reader needs the ID.

**Git.** A public repository has two Git addresses: `/public/git/{id}.git` for anyone,
and `/git/{id}.git`, the ordinary address that members' pages and `unbottle repo clone`
show. This section is the contract for both; other pages link here instead of restating
it. It holds while Git over HTTP is on (`UNBOTTLE_GIT_HTTP`), in deployments that
authenticate by token. Loopback development mode is the exception: there the local
developer is authenticated without a token (see the loopback paragraph below).

No decision made before a repository is looked up depends on whether the ID names an
existing repository, or on any property of that repository.

What a caller can learn about a repository at the public address is whether it is
`public` and, if so, its published copy; at the ordinary address, a caller without a
token learns nothing about any repository.

| Public address, `/public/git/{id}.git` (a token, if sent, is never read) | Answer |
| --- | --- |
| A valid read (`info/refs?service=git-upload-pack`, `git-upload-pack`) of a `public` repository, without credentials | Served from the repository's published copy, and from nothing else |

| Ordinary address, `/git/{id}.git` | Answer |
| --- | --- |
| A valid smart HTTP request without a token, whatever the ID | `401`, `WWW-Authenticate: Basic realm="Unbottle", charset="UTF-8"` |

Every other answer at either address, including busy, unavailable and malformed requests,
tells a caller nothing about any repository beyond what the rule above allows. A request
to the ordinary address with credentials the Git handler recognizes (`Bearer <token>`
with that spelling, or Basic with the token as the password) is answered as before this
change.

This changed in one step, as a deliberate exception to extending contracts rather than
changing them: before it, the ordinary address served a `public` repository's reads to
any request without a token, so a member whose Git waited to be asked for credentials got
the visitor's copy. That answer existed only behind `UNBOTTLE_PUBLIC_REPOS`, which is off
by default, and keeping it is what gave members the visitor's copy.

```http
Before: GET /git/3.git/info/refs?service=git-upload-pack       (no token, 3 is public)
        → 200, the published copy's advertisement
After:  GET /git/3.git/info/refs?service=git-upload-pack       (no token)
        → 401 WWW-Authenticate: Basic realm="Unbottle", charset="UTF-8"
        GET /public/git/3.git/info/refs?service=git-upload-pack (no token, 3 is public)
        → 200, the published copy's advertisement
        GET /public/git/3.git/info/refs?service=git-receive-pack
        → 403 this public address serves clone and fetch only; members push to the repository's own Git address with an Unbottle API token
GET /api/public/repos/3 → "clone":{"http":"https://unbottle.example.com/public/git/3.git","enabled":true}
GET /api/repos/notes    → "clone":{"http":"https://unbottle.example.com/git/3.git","enabled":true,
                                   "publicHttp":"https://unbottle.example.com/public/git/3.git"}
```

`publicHttp` is a new field of a full-view detail, present only while `public` is in
effect and Git over HTTP is on; everything else in the members' shapes is unchanged.

In loopback development mode (`UNBOTTLE_AUTH_MODE=dev`) every request to the ordinary
address that passes its loopback check is the one local developer, so it serves their full
view without a token; the public REST namespace and the public Git address behave as in
the other modes.

**Capacity.** Public traffic, the public namespace and the public Git address with or
without credentials, has its own allowances and never takes a member's:

- at most 16 public REST reads at a time; a read over that answers at once
  `503 {"reason":"busy"}` with `Retry-After: 10`. Each read must finish reading within
  2 minutes and writing its answer within 10 seconds after that, or its connection is
  closed;
- at most 4 public Git operations at a time, the public Git address's and another
  workspace's reads of the ordinary address together, apart from the 8 members share (see
  [Git](#public-repositories)). Each must finish reading its request within
  the 30-minute Git limit, and answering within 10 seconds after it, or its connection is
  closed and its slot freed;
- public REST reads and the public-path lookup of a Git request look their repository up
  through their own read-only database handle with 2 connections, never through the 8
  that members use. Each
  lookup has half a second to get a connection and run; after that a REST read answers
  `503 {"reason":"busy"}` with `Retry-After: 10` (for Git, see
  [Git](#public-repositories)).
- Git traffic with a token to the ordinary address shares the members' database
  connections, as it always has, so it isn't isolated the way the public Git address's
  traffic is (see [Git](#public-repositories)).

Public requests never verify or rebuild a published copy: they are served only from a
copy this process has already verified. Each request picks the repository and its
published copy in one read, so it serves the copy that was public at that moment. If that
copy is unavailable it answers `503 {"reason":"published_view_unavailable"}` over REST
until a member's read or a restart repairs it (for Git, see
[Git](#public-repositories)).
Per-address rate limiting is the reverse proxy's job; see [security](security.md).

### In the web app

- **Access page, "Who can read it":** the repository's level in effect in words (Private,
  Readable by the workspace, or Public) and what it means, for everyone who can open the
  page, and the recorded level when a server setting keeps it from applying. For
  administrators, one switch per other level in the pattern of the authority switch: what
  becomes readable and to whom (for `public`, anyone with or without an account, including
  the authors' and committers' names and addresses), what stays invisible, and for the
  switch back to private that every publication is removed and clones can't be recalled,
  confirmed by typing the repository's name. Everything the confirmation says comes from
  the switch preview fetched when it opened, as of that moment, which it states: the
  exact branch and commit opening publishes and the branches already published. The
  switch names that branch and commit, so if it would now publish something else it is
  refused. After any refusal nothing can be confirmed until a fresh preview has loaded,
  and if that fails the confirmation says so and offers Try again. When the server has the feature off, the
  repository isn't hosted by Unbottle with Unbottle permissions, or (for `public`)
  `UNBOTTLE_PUBLIC_REPOS` is off, the switch is shown disabled with that reason.
- **Badges:** the repository header, the repositories list and the Inbox's list say the
  level in effect, and "published view" for a member without a grant, whose Inbox entry
  offers no Fetch or Access.
- **Branches page (full view, while the repository is workspace-readable or public in
  effect):** each branch says whether it is published, at which commit, and whether the
  branch moved since; publications whose branch is gone are
  listed below so they can be withdrawn. Writers get **Publish…**, **Publish latest…** on
  a published branch that moved, and **Withdraw…**. The publish confirmation names the
  branch and commit and lists what becomes readable: the commits not readable yet (all of
  them when ten or fewer; otherwise the count, the newest ten and the oldest), for a first
  publication the size of the whole history at that commit, and that authors' and
  committers' names and addresses become readable, and who can then read it. Every value
  comes from the one preview fetched when the confirmation opened, never from the
  branch list, and the confirmation says it is as of opening it; it doesn't follow live
  changes; each opening fetches its own preview and ignores a late answer for an earlier
  one. Publish sends that preview's branch and commit: if the branch moved, nothing is
  published. After any refusal the refusal stays shown and nothing can be published until
  a fresh preview has loaded; if that fails, the confirmation says so and offers Try
  again.
  Each refusal (`stale_ref`, `publication_conflict`, shown before
  submitting, `published_commit_missing` with a recovery that works for one or several
  missing commits, `not_workspace_visible`, the feature off, a branch that's gone) has its
  own message saying what to do.
- **Published view (member without a grant):** the repository is listed as a published
  view; it opens with Code and History of the published branches, the clone address and
  a line saying it is the published view, and no other tabs, also while it loads or can't
  be served. An unpublished or missing branch, commit or path shows the same not-found
  page, also once nothing is published, when the plain Code and History pages say
  "Nothing is published"; a store that can't be served shows "Temporarily unavailable"
  with Try again. A withdrawal or a switch to private reaches an open page through the
  live event stream, which ends on not-found without the withdrawn content. A branch named
  like a full commit ID is browsed through its `refs/heads/` name.
- **Public address (full view, while `public` is in effect):** the Access page shows the
  public page's address under "Who can read it", and the public Git address beside it
  while Git over HTTP is on (`UNBOTTLE_GIT_HTTP`), each with Copy, and the repository header
  links to it ("Public page ↗"). Neither appears while the repository is private,
  workspace-readable, or recorded as public with `UNBOTTLE_PUBLIC_REPOS` off, nor for a
  member who has only the published view. Both are read when the page loads: after a
  deployment turns public repositories off they stay shown until a reload, and the
  address then leads to the not-found page.
- **Public pages (anyone, signed in or not):** `/public/repos/{id}` (Code) and
  `/public/repos/{id}/history` (History) show a public repository's name, description
  and published branches; the tree and files at a published branch or a commit reachable
  from one, with raw downloads and the same inline previews as everywhere else (text as
  text, Markdown and HTML never rendered, images inline only when their bytes identify
  them as PNG, JPEG, GIF or WebP); history; the public Git address to clone from, while Git over HTTP is on; and a line
  saying it is the public view. The header has only the product name and Sign in; there
  is no Inbox, list, other tab or control. They are the same Code and History screens
  members use, fed by a data source that only builds `/api/public/repos/{id}` requests
  and sends no credentials, under a route that sits outside the signed-in application,
  so opening one never checks or starts a sign-in, opens no live event stream and asks
  nothing of the member API; a signed-in person gets exactly the same page, with no link
  into the workspace. A private, workspace-readable, switched-off or missing repository,
  and an unpublished or missing branch, commit or path, all render one identical
  not-found page, as does any other address under `/public/`. Once any read answers that
  the repository isn't there, the whole page becomes that not-found page. Nothing a
  public page reads is kept for later: going back, forward or to an earlier permalink
  asks the server again, the published branches are read again on every navigation, and
  a read that finds the branch on screen no longer published reads them again at once.
  Only the lower-case addresses are public pages; `/Public/...` in any other case is an
  unknown address like any other. A `503` shows "Temporarily unavailable" with Try again: "Unbottle is
  busy right now" when every public slot is taken, and the published-view wording when
  the published store can't be served. Public pages don't update live: a withdrawal or a
  switch away from `public` takes effect on the visitor's next request, such as opening
  another file or reloading, and what is already on screen stays until then.

### Not built yet

There is no listing or search of public repositories, no automatic
following of a branch ([where it stands](backlog.md#published-branches-that-follow-their-branch)), no PR visibility for the published view, no published tags, no rate
limiting of anonymous callers in the server, and no copy of published branches to GitHub.

## Repositories hosted by Unbottle

These repositories don't need GitHub. They suit members without a GitHub account and work that doesn't belong on GitHub.

- `POST /api/repos/native` `{"name":"notes"}` (UI: **Repositories → New repository hosted by Unbottle**; CLI: `unbottle repo create notes`) creates an empty bare repository. Any active member can create one and becomes its administrator in the same transaction. Its storage path is generated by the server under `store/`. Clients never name a path, URL or remote, so registration can't read server files or make the server fetch anything. Registering local paths through `POST /api/repos` is still possible only in loopback development mode.
- **Git transport:** clone, fetch and push through `/git/{repoId}.git` with a
  tenant-bound Unbottle API token. Reads need `read`; pushes need `write` and
  must satisfy branch protection. GitHub mirrors are not served by this endpoint.
- **Bundles:** `POST /api/repos/{repo}/bundle` takes a verified bundle (`write`
  needed, at most 512 MiB). The CLI equivalent is `unbottle repo push notes main
  my-branch`; the access page also has an upload. Only `refs/heads/*` are imported.
  Updates use the same policy as Git pushes, and a non-fast-forward needs explicit
  force and policy permission. Open PRs refresh; imports are audited.
- PRs, comments, reviews, walkthroughs, media and viewed state work as usual. Nothing is queued for GitHub.

Administrators manage default branches and protection; writers can merge native
PRs at their exact reviewed head when policy passes. See
[repository hosting](repository-hosting.md) for setup, rules and limits. Alternative
versioning remains phase three in [architecture.md](architecture.md).

## Bot transport

`PUT /api/repos/{repo}/access/transport` with `{"transport":"bot","confirm":"<repo>"}`.
This needs a repository administrator, a GitHub-linked repository and a GitHub App
installation or bot token that can reach it.

### What the bot does

- It copies PRs, comments, replies, edits, deletions, thread resolutions, reviews and reviewer, assignee and label changes. This lets members without GitHub, who have a local grant, take part in a GitHub-backed repository.
- Each copy starts with an attribution line: `<sub>Posted in Unbottle by Jane Doe (jdoe on GitHub) · Unbottle user 42</sub>` (`Reviewed` or `Opened` for reviews and PRs). The name is the display name or GitHub login, stripped of markup, mentions and emails. `Unbottle user N` is the stable local reference. Emails, tokens and secrets are never included. In Unbottle, the real local author, the authorization decision and the audit record remain authoritative. The GitHub author is only the transport author.

### What the bot never does

- **Verdicts:** the bot never casts a GitHub verdict. An Unbottle approval or change request is sent as a `COMMENT` review whose text states the local verdict, reviewed commit and reviewer: `verdict: approved at <sha> (an Unbottle review, not a GitHub approval)`. Bot copies therefore never count toward GitHub's required human reviews or branch protection. GitHub also refuses approval by a PR's author, and the bot is the author of PRs it opens. The fixture enforces that rule too. Unbottle's own review state keeps the real verdict.
- **Viewed files:** GitHub's per-user viewed state is personal and can't be impersonated. With bot transport, viewed state stays in Unbottle and is neither sent to nor read from GitHub.
- **Code-changing operations:** merges, auto-merge, suggestion commits and branch updates are never sent by the bot. They stay live operations with the caller's own linked GitHub account. They also need Unbottle `write` under the repository's authority. For local authority, that is the local grant; it can't be bypassed by having GitHub access alone. GitHub's own permission and branch protection apply on top. A member without GitHub can't run them.

### Saved work keeps its destination

When a change is saved, its queued job records its transport and the destination's
immutable GitHub repository ID.

- Changing the transport or relinking a GitHub account doesn't redirect work already saved.
- A change to an existing GitHub copy uses the credentials that own that copy (`github_via`), whatever the repository's transport is now:
  - a PR's title, description, state, reviewers and labels follow the PR's copy;
  - a comment's edit, deletion and resolution follow the comment's copy.

  A PR the bot opened is still edited and closed by the bot after switching back to user transport, so its author needs no GitHub account. PR changes held while a publication was withdrawn take the owner of the copy that the next publication creates.
- If an operator rebinds the repository to another GitHub repository, earlier jobs are blocked (`denied`) instead of being sent there. Jobs from before this version record the binding in effect at upgrade.

### Checks immediately before the bot sends

Each attempt, including retries and recovery after a restart, checks all of these again:

- the repository is still in the job's workspace;
- the actor is still an active member;
- the actor still has the permission the change needs under the repository's authority. For local authority this is the local grant, and their GitHub permission isn't required;
- the bot confirms that `owner/name` still resolves to the recorded repository ID.

A revocation blocks the job (`denied`). A missing bot installation leaves the job waiting with
a visible reason.

GitHub sees only the bot, so Unbottle applies GitHub's own limits locally. Resolving another
person's thread, editing another person's PR, or changing reviewers or labels needs `write`.
Publishing a PR always needs `write`.

### Inbound reconciliation

Pulls from GitHub recognise bot copies by their hidden marker. They remove the attribution
line, keep the local author, and never replace a review's local verdict with the bot's
`COMMENT` state. A copy adopted after an unknown outcome inherits its creating job's transport,
so later edits use the correct credentials.

## Ownership in the UI

PR detail responses include the current viewer's repository `permission`. Editing
PR text/metadata/walkthroughs, applying proposals and code-changing controls follow
write/admin permission; linking GitHub alone enables none of them. Native writers
can edit local review content without GitHub. Suggestion commits additionally need
a linked account and an open, published, writable PR branch. Resolve controls match
the server's thread-author, PR-author or writer rule. Server gates remain enforced
independently on every mutation.

PRs, comments, reviews and walkthrough proposals carry `authorId`, the author's stable account. Sync jobs carry `actorId`. Content no account owns has neither, such as an import from a GitHub account nobody linked.

The UI uses only these IDs and `/api/me`'s `userId` to decide what is yours:
- edit and delete controls on comments;
- the pending-comment count;
- the PR author's "Comment" button and disabled verdicts;
- retry on your own blocked sync work;
- the "sign in again" hint;
- "Withdraw" on your own walkthrough proposal.

It never matches by display name or login, and never matches a missing ID. Two members who share a name don't see each other's controls. The server still checks ownership and permission on every change.

## Per-user review state

Viewed hunks and "last reviewed" are keyed by stable local user ID.

- Previously, members without GitHub shared one empty key, and the state followed GitHub logins. Disconnecting or relinking GitHub, a login rename, or someone else taking an old login now moves nothing.
- An account claim merges the interim account into the claimed one: viewed hunks are combined, the newest last-reviewed head wins, the higher local grant wins, and queued per-user work is re-keyed.

### Migration 12

Migration 12 moves existing rows only where the current data supports one plausible owner. Exactly one account must record the login, and it must be an active account with a verified GitHub link. The account must also belong to the repository's workspace, or be a pre-WorkOS account. For "last reviewed", the review can't be older than that account's current GitHub link. In development tenants, rows move to the development account. Everything else is dropped, including the shared empty key, ambiguous or unknown logins and other workspaces. Kept and dropped counts are audited as `review_state.migrated`.

The schema holds no history of logins. A login renamed and reused by another account before
the upgrade can't be detected for viewed rows, which have no timestamp. The same limitation
applies to the authorship binding in migration 10. This state is for display only and grants
no access.

## Limitations

- Hosted repositories support authenticated Git smart HTTP, branch administration,
  protection and local PR merges; see [repository hosting](repository-hosting.md).
  Git is the only versioning backend, and native CI/required checks and SSH are
  not implemented.
- GitHub-backed merges, suggestion commits and branch updates still need the
  person's own GitHub account and permission, and are never sent by the bot.
- Ending a WorkOS membership deletes that person's local grants, as before. If they were a repository's last administrator, a workspace administrator must appoint someone else.
- With bot transport, GitHub shows every copy as written by the bot. People reading GitHub rely on the attribution line, and notifications and mentions on GitHub reach the bot, not the author.
- Nothing has been run against a live GitHub App. Installation-token scoping per repository is exercised only with the fixture's single bot token.
