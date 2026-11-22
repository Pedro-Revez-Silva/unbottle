# Security, identity and tenancy

This describes who can see and change what in Unbottle, how that is enforced, how to
configure the secure hosted mode with WorkOS, how existing data is migrated, and what
must still be verified against a live WorkOS project before company use.

Status: implemented and covered by synthetic tests (see [testing.md](testing.md)).
A successful live sign-in does not establish the complete isolation, offboarding,
transport and recovery matrix. Record the applicable live acceptance results
before company use (see [Live verification](#live-verification-required-before-company-use)).

## Experimental Continuous Lab

The [Continuous Lab](continuous-lab.md) is disabled by default and uses the same
tenant membership and native repository grants as its host repository. A change's
unsent browser draft and private saved revisions belong to its owner; repository
administration does not expose another user's private workspace. Sharing or
integrating makes one exact snapshot available to authorized repository readers.
Revision IDs and object hashes confer no access. Lab file downloads are served
as source data, and configured validation rules never execute repository code.

Each agent should have a separate change and managed directory. Agents using one
person's token share that person's authority; this POC does not issue independent
agent identities or reduced delegated scopes. Keep tokens out of source files.
The managed checkout stores no credentials, but its source and pending journals
can contain private data. Browser drafts remain in memory until acknowledged;
closing or reloading a page can lose unsent work. Follow the lab's complete-data
backup procedure: a database-only restore cannot recover its source objects.

Use synthetic data first. The lab is a single-process POC with bounded manifests,
no object garbage collection or global storage quota, and no independent approval
or executable CI attestation requirement. It does not change ordinary Git branch
protection or imply that a passing declarative check proves code is safe.

## Workspace-readable repositories

`UNBOTTLE_REPO_VISIBILITY` is `off` by default. When an operator turns it on, an
administrator of a repository hosted by Unbottle with Unbottle permissions can make it
readable by its workspace. Active members without a grant can then read the branches that
were explicitly published, each at the exact commit someone published, served from a
separate, verified object store that holds only those commits' objects, and nothing else
of that repository. Pushing to a published branch does not publish the new commits. To them, private branches,
commits, PRs and settings answer exactly as things that do not exist, and pushes are
refused before any ref is read. Grants, other workspaces, GitHub repositories and live
events are unchanged: the tenant-wide `repos` event a member receives after any change
carries no repository, branch or commit, only a request to reload the list. Workspace
administrators keep their audit log and inventory, which name private branches of pushes.
A published store is served only after the running server has verified that it holds
exactly the publications.
Turning the setting off serves every repository as private again. See
[repository permissions](repository-permissions.md#workspace-readable-repositories-and-published-branches).
Anonymous readers exist only for public repositories, below.

## Secret files

`UNBOTTLE_SECRET_FILES` is `off` by default. When it is on, writers of a repository hosted
by Unbottle can push and pull its secret files with the CLI. Contents are encrypted with
AES-256-GCM under a key derived from `UNBOTTLE_SECRET` with its own label, are sent to and
accepted from API tokens only (a session cookie is refused on those routes, so the web app
never receives a value), never pass through MCP, and every read, write and removal is
audited without its content. To everyone without `write` on the repository, readers
included, they answer exactly as a repository that does not exist. The one exception is
the workspace audit log: its readers, workspace administrators, see the paths and versions
of secret files read and written, as they see private branch names. Paths, sizes and
versions are stored in the clear. A signed-in session can still create an API token that
reads them, as for every other API; token scopes are not built. See
[secret files](secret-files.md).

## Public repositories

`UNBOTTLE_PUBLIC_REPOS` is `off` by default and has no effect unless
`UNBOTTLE_REPO_VISIBILITY` is also `on`. With both on, a repository administrator can set
a workspace-readable repository to `public`. This is the first surface that serves content
without authentication.

**What it reaches.** Only the published store of a `public` repository: its published
branches at their published commits, through seven read routes under
`/api/public/repos/{id}` and Git upload-pack at `/git/{id}.git`. Nothing else of that
repository, and nothing of any other repository, user or workspace.

**Why it can't reach more.**

- The public routes are their own subtree with their own handlers, mounted beside the
  authenticated API instead of through it. They never authenticate, read a cookie or a
  token, or attach an identity, so no handler behind them can act as anyone, and a
  signed-in caller gets byte for byte the anonymous answer.
- Each request loads the repository by ID and serves it only if it is `public`, hosted by
  Unbottle with Unbottle permissions, and both settings are on; anything else, including a
  repository that doesn't exist, gets one identical `404`. They can only read the published
  store, which holds no object outside the closure of the published commits, so an
  unpublished branch, tag, commit or file is absent, not hidden. Git serves only
  advertised refs and never an unadvertised object ID.
- Only `GET` and `HEAD` exist there. Anonymous Git requests are limited to upload-pack;
  pushes and push advertisements get the same `401` as before. Writes, live events, MCP,
  changes, PRs, media, the Continuous Lab and every other route stay behind sign-in;
  a test sweeps every route the server registers, with no credentials and with another
  workspace's, to keep it that way.
- Nothing an answer takes from accounts, workspaces, grants, publication records or storage
  names a person, workspace, grant or path (`publishedBy` and `publishedAt` are omitted).
  Published commits keep all the attribution recorded in them, author and committer names
  and emails, including the display names and `user-<id>@users.noreply.unbottle` addresses
  that Unbottle records in the merges it writes (the merging member) and the changes it
  lands (the owner as author, whoever landed it as committer), so publishing a commit makes
  those public.
  Answers set no cookie and are `Cache-Control: no-store`, so a
  withdrawal or a switch back to `workspace` or `private` applies to the next request,
  also through shared caches. Content already fetched stays with whoever fetched it.
- Public reads never verify, rebuild or lock anything; they are served only from a
  published store the running server has already verified, so anonymous traffic can't
  make the server repeat a rebuild or hold a repository's lock. Each request reads the
  repository's visibility and its published store in one query, so a request that
  overlaps a change of audience never serves a store built for the workspace alone.

**Capacity.** Public REST reads have 16 concurrent slots and public Git requests 4,
separate from the 8 Git slots members share; over the cap a request answers `503` at once
with `Retry-After`. Public REST reads and the public-path lookups of Git requests use a
separate read-only database handle with its own 2 connections, so credential-free
traffic can never take one of the 8 connections members use; each lookup has half a
second to get a connection and run. Credential-free Git requests do no lookup at all while public
repositories are off, and when a lookup runs out of time they get the usual `401`
(another workspace's token gets a retryable `503`). A Git request with credentials,
another workspace's included, is first authenticated and looked up in the caller's own
workspace on the members' database handle, as it always was, and tries the public path
only when no repository with that ID exists there. Credentialed traffic is therefore not
isolated the way credential-free traffic is: enough of it, from any workspace, competes
with members for the same connections, as before public repositories existed. The read-only handle opens the same WAL database
after the main handle has migrated it, refuses writes, and doesn't checkpoint, so
backups (`VACUUM INTO`) and Litestream replication are unaffected. Public
connections have request read deadlines (2 minutes for REST, the 30-minute Git limit for
Git) and 10 more seconds to write the answer, so a stalled body or reader frees its slot. These
caps keep members served, not the public: one client can still occupy every public slot,
for example by sending a Git request body slowly for up to 30 minutes.

In loopback development mode every request that passes its loopback check is the local
developer, so Git there serves
the developer's full view without credentials; development mode never listens beyond
loopback.

**Pages that render without a session.** The web app's public pages,
`/public/repos/{id}` and `/public/repos/{id}/history`, are the only screens that render
for someone who isn't signed in. The server serves them the same `index.html` as every
other app path, with the same headers and no session check; what keeps them inside the
public surface is the app's structure, not the document:

- Every address under `/public/` is outside the signed-in application, including ones
  no route matches or whose ID can't be decoded (those show the public not-found page),
  and so is any address the public routes match; the routes match case-sensitively and
  the layout uses the same test, so `/Public/...` is an ordinary unknown address,
  so the layout that asks `/api/me`, opens the live event stream and watches the
  sign-in never mounts on them.
- Their data source can only build `/api/public/repos/{id}` URLs, for the five public
  reads the pages use (the repository, refs, tree, blob and history), and calls `fetch`
  with `credentials: "omit"` and `cache: "no-store"`; downloads and image previews use
  the `rawUrl` of the public blob answer, which is in the same namespace (being
  same-origin image and link requests, those carry the browser's cookies, which the
  public routes never read); nothing read is kept in the page's cache, so a withdrawal
  also applies to going back or forward; it doesn't use the member API client, so a `401` there can never
  end a session or redirect. The Code and History screens take their data and their
  links from that source, so the same screens can't reach a member endpoint from a
  public route.
- The only other requests are the app's own static files, and the only way out is the
  Sign in link to `/auth/login`.
- File content follows the rules for every page: text is rendered as text, Markdown and
  HTML are never rendered, and only images whose bytes identify them are shown inline
  from a sandboxed, `nosniff` raw answer.

A browser test watches every request on every public page and interaction, for a
visitor and for a signed-in member, and fails on anything outside the public namespace
and the static files.

**What to put in front of it.** The server does no per-address rate limiting and no bot
detection. Before turning the setting on, put a reverse proxy in front that rate-limits
`/api/public/` and anonymous `/git/` requests per address, limits request and idle time,
and, if needed, caps clone bandwidth. Don't cache these paths. Choosing `public` publishes the default branch to everyone at
once when the repository was private, and every published commit's author and committer
names and email addresses become readable by anyone; review what is published first.

## Modes

`UNBOTTLE_AUTH_MODE` selects how people sign in. Configuration problems stop the server
instead of falling back to a weaker mode.

| Mode | Use | Tenants | Sign-in |
| --- | --- | --- | --- |
| `workos` | Secure hosted, multi-tenant deployment | One per configured WorkOS organization | WorkOS AuthKit; an explicit GitHub link when the repository or operation needs it |
| `github-compat` | Compatibility with the earlier GitHub-only deployment | One fixed tenant (`github`) | GitHub OAuth |
| `dev` | One developer on a loopback address; tests and demos | One fixed tenant (`local`) | None |

- Any non-empty `UNBOTTLE_WORKOS_*` variable selects `workos` when the mode is unset;
  WorkOS mode then requires an API key, client ID, tenant bindings, `UNBOTTLE_SECRET`
  and an `https://` public URL (loopback is allowed for local testing).
- GitHub-only sign-in is inferred only on a loopback address. On a public address it
  must be chosen with `UNBOTTLE_AUTH_MODE=github-compat`; it is not the secure hosted
  mode (GitHub is the identity provider and there is a single tenant).
- `dev` refuses non-loopback listen addresses and answers only requests whose `Host`
  (and `Origin`, when present) is a loopback address, which blocks DNS rebinding.
- With nothing configured on a public address the server serves only `/setup` and
  health checks, as before.

## Contract

### Identity

- A **local user** is a stable Unbottle account (`users.id`). In WorkOS mode it is
  found by WorkOS user ID only; email addresses are stored for display and never used
  to match or merge accounts. Any sign-in method enabled in AuthKit can be used, but
  each method may produce a different WorkOS user (for example GitHub versus an invited
  email address). Only that WorkOS user's own active membership admits it.
- A **GitHub account link** is separate: the user starts it from a browser session and
  completes GitHub OAuth; Unbottle records the numeric GitHub ID it verified. One GitHub
  account links to at most one local user, and a user must disconnect before linking a
  different one. Nothing is linked automatically.
- WorkOS sign-in alone grants no repository access. Without a linked GitHub account a
  user sees no GitHub-authority repository. Native authority uses explicit local
  grants, so a granted member can review without GitHub. Transport is a separate
  decision; see [repository permissions](repository-permissions.md).
- Security-relevant authorship (comment and draft ownership, reviews, proposals, media
  uploads, sync job actors) is recorded by local user ID. GitHub logins are kept for
  display.
- Comments, reviews and PRs imported from GitHub record their author's numeric GitHub ID
  and belong to the local account that linked (verified) that GitHub account, now or when
  it links later. Content by GitHub accounts nobody linked stays unowned. Logins and emails
  are never used for this.

### Moving accounts from GitHub sign-in to WorkOS

An account from the GitHub sign-in mode keeps its GitHub account, history, drafts and
queued work. When the same person signs in with WorkOS and links that GitHub account,
Unbottle asks whether to **use the existing account**: they have just proved control of
the GitHub account (OAuth) and are signed in with WorkOS. Confirming (a separate,
single-use step bound to the same browser and session) moves the WorkOS identity onto the
old account, which keeps its ID; anything the interim WorkOS account had moves with it and
that account is retired. The old account's GitHub sign-in sessions and API tokens end, and
repository access is re-verified. Accounts already tied to a WorkOS user can't be claimed.
It is audited as `account.claimed`.

Continuous Lab ownership, private event visibility, attribution and request-history
ownership move with the account too. Source revisions, validation receipts and
releases keep their identities and contents. Saved retry responses retain the
original acknowledged bytes, including historical account IDs. If both accounts
recorded the same request key in one lab, the claim stops atomically for operator
review: both accounts and their histories stay intact.

Where the person can't do that, an operator can, with the server stopped:

```sh
unbottle-server claim-account --github-id 1234567 --workos-user user_01H… \
  --confirm-owner "Jane Doe confirmed in person, IT ticket 123, 2026-10-24"
```

(`gh api users/<login> --jq .id` gives the numeric ID; the WorkOS user ID is in the
WorkOS dashboard.) It works whether or not that person has signed in with WorkOS yet.

### Tenants

- A tenant is a WorkOS organization bound in configuration
  (`UNBOTTLE_WORKOS_TENANTS=slug=org_…`). Only configured organizations can sign in;
  arbitrary AuthKit sign-ups get no tenant. A slug or organization already bound
  differently is refused at start-up rather than re-pointed; removing a binding disables
  that tenant (its data stays, unreachable).
- Every repository belongs to exactly one tenant, and a GitHub repository can be
  registered in only one tenant. PRs, comments, reviews, media, revisions, diffs, sync
  jobs, grants and events derive their tenant from the repository.
- Each repository has its own mirror directory, never shared with another repository
  (enforced by a unique index): repositories from before tenancy keep their old, globally
  unique name; newer ones get a random storage ID under `store/`, which no repository name
  can reach. In-memory caches (diffs, check results, permissions) are keyed by tenant and
  repository ID, never by name, and a diff is only computed from revisions present in the
  repository's own mirror.

### GitHub repository identity

A GitHub repository is identified by its immutable numeric ID, recorded when it is
registered (verified with the registering user's own GitHub access). `owner/name` is only
how it is currently reached:

- Every permission refresh, fetch, inbound pull and discovery compares the ID GitHub
  reports for `owner/name` with the recorded one. A same-ID answer under another name (a
  rename GitHub redirects) updates the stored path. A different ID (the repository was
  deleted or renamed away and the name reused) is an **identity conflict**: access, git
  fetches, pulls and queued GitHub work for that repository stop, its grants are dropped,
  and it is audited. Nothing is guessed: an operator resolves it with `bind-github-repo`.
- Outgoing jobs confirm the destination ID and the actor's permission with GitHub before
  sending, even when the local permission cache is fresh. A transport outage leaves work
  queued and reports GitHub as unavailable; it does not prevent saving reviews locally.
  Git fetches use the current verified source, including after a rename, rather than an
  old mirror's stored remote URL.
- GitHub webhooks are matched by repository ID.
- Repositories from before IDs were recorded (the legacy tenant) have no ID and stay
  inaccessible until an operator records one: `adopt-repo --github-repo-id N` or
  `bind-github-repo`. Verify the ID independently first, for example
  `gh api repos/OWNER/NAME --jq .id`, and that the repository's PRs match the ones Unbottle
  holds (titles, numbers, head commits).
- A session or API token is bound to one tenant. The tenant comes from the session or
  token, never from a request parameter. Switching workspace re-authenticates with
  WorkOS for the target organization and issues a new session and CSRF token.
- A WorkOS role grants no repository content. The role `admin` can read the tenant's
  audit log (`GET /api/audit`), export it, and see the repository inventory. For
  an orphaned native repository it can appoint another active member as repository
  administrator; it cannot appoint itself or take over a GitHub-authority repository.

### Effective repository access

Access to a repository requires all of:

1. an authenticated user in the repository's tenant;
2. an active, recently verified membership of that tenant (WorkOS mode);
3. the repository's authority granting it:
   - `github`: the user's **own linked GitHub account's** permission on the repository;
   - `local`: an explicit local grant (`repo_grants` with `source='local'`),
     managed by repository administrators through the API and access screen.

Changing an existing GitHub repository to native authority requires its current
administrator and a typed repository-name confirmation. Grant changes, transport
changes and orphan recovery are audited. Last-admin protection prevents accidental
loss of management access. New hosted repositories use generated server storage
paths and accept branch content only through verified Git bundles, not client-named
server paths. Full Git hosting and protected branches are separate work. See
[repository permissions](repository-permissions.md) for the exact policies and routes.

No bot token, GitHub App installation or other user's credentials ever confer access.
Requests without an identity get nothing (they are not treated as administrators);
background work that may touch any repository runs with an explicit system scope.
Reads need read permission; writes need write, except review actions GitHub allows to
readers (comments, reviews, viewed state, media, proposals). Another person's pending
draft does not exist for anyone else: reading, replying, editing, resolving, deleting
or applying its suggestion all answer "not found".

### Freshness, leases and revocation

| What | Re-verified | Honoured without confirmation for | Definitive refusal |
| --- | --- | --- | --- |
| GitHub repository permission | every 5 minutes on use | `UNBOTTLE_ACCESS_LEASE` (default 24h; `0` = never) | 404/401 from GitHub deletes the grant at once |
| WorkOS session | `UNBOTTLE_IDENTITY_RECHECK` (default 5m) by refreshing it | `UNBOTTLE_IDENTITY_LEASE` (default 1h; `0` = never) | refused refresh ends the session |
| WorkOS membership | same recheck, on use and by the reconciler | same identity lease | removed, inactive or pending ends sessions, tokens and grants in that tenant |

Membership changes are ordered. Each recorded change bumps a version; a WorkOS read is
applied only if nothing changed while it was in flight, and never if WorkOS's `updated_at`
is older than the state already applied (on a tie, a restriction wins). Callers act on
the state recorded afterwards, so a read that started before a revocation can't undo it,
on any path (requests, the reconciler, sign-in, queued work). A revoked member regains
access only through a later authoritative read, when they sign in again.

- Leases bridge outages only. An expired or never-verified grant is never used, and a
  user Unbottle never verified gets no access during an outage.
- Grants are stored per tenant, local user, repository and GitHub account; a re-linked
  GitHub account starts from nothing.
- WorkOS webhooks (`POST /webhooks/workos`) are verified with the official SDK
  (HMAC signature and a three-minute timestamp window) and recorded by event ID, so a
  replay or duplicate applies once. Restrictive changes in a payload apply unless older
  than the state already applied; access is never restored from a payload, only from an
  authoritative membership read. A reconciler polls the WorkOS events API and
  re-verifies the memberships of everyone holding a session or token every recheck
  interval, so a lost webhook still takes effect within that interval (or the lease, if
  WorkOS is down).
- `/api/me` and the UI show when access is being served from an older verification.

### Sessions, tokens and sign-in flows

- Browser sessions: an opaque random cookie (`__Host-unbottle_session` over HTTPS),
  `HttpOnly`, `Secure` over HTTPS, `SameSite=Lax`; only its SHA-256 is stored. Writes
  need the per-session CSRF token and, when the browser sends `Origin`, the server's
  own origin. Absolute lifetime `UNBOTTLE_SESSION_TTL` (default 7 days in WorkOS mode).
  A new sign-in or workspace switch ends the browser's previous session in the same
  transaction.
- Open pages follow the browser's identity: an event stream whose session ended is told
  so (`signed-out`) within 30 seconds; the page then cancels its requests, drops all
  cached data and reloads to the sign-in page (which says why). Tabs tell each other when
  the identity may have changed (sign-in, sign-out, switch) and re-check on focus; a
  different user or workspace, or none, clears the page the same way.
- WorkOS refresh tokens and GitHub tokens are stored encrypted with AES-GCM under a key
  derived from `UNBOTTLE_SECRET`; WorkOS access tokens are verified and discarded.
- API tokens are stored hashed, bound to one user and tenant, expire
  (`UNBOTTLE_API_TOKEN_TTL`, default 90 days) and stop working with every revocation
  of that user or membership. Tokens from the compatibility tenant are refused in
  WorkOS mode. Tokens can't start a GitHub link or switch workspace.
- Every sign-in and link flow (WorkOS, GitHub) uses a single-use, ten-minute state bound
  to the initiating browser by a flow cookie; WorkOS sign-in also uses PKCE. A callback
  opened in another browser is refused. A GitHub link must return to the same session.
- A refused WorkOS sign-in (no active membership of a served workspace, a disabled local
  account or impersonation) creates no session, membership or grant. When WorkOS issued
  a session, the refusal page offers **Sign out and use another account**, a form post to
  `POST /auth/workos/denied-signout` carrying a single-use, ten-minute state bound to the
  same flow cookie. Only the WorkOS session and user IDs are stored, and they are sealed.
  Another browser, a cross-site `Origin`, an expired state or a replay is refused. The post
  ends this browser's own earlier Unbottle session, if it has one, and clears the
  session and flow cookies. It then shows a same-site page that continues to the
  WorkOS logout URL for the refused session, with the same `return_to` as
  `POST /auth/logout`. That page uses a meta refresh plus a link, because the pages' CSP
  `form-action 'self'` blocks redirecting a form post to another origin. The refused
  session is not revoked through the API first. A refusal at organization selection has
  no WorkOS session, so the page offers no provider sign-out and says so. `POST /auth/logout`
  is unchanged.
- WorkOS access tokens are verified by the SDK (RS256 against the client's JWKS,
  issuer, audience when present, expiry); Unbottle also requires the subject to be the
  returned user, the `client_id` claim (when present) to be this application, and the
  organization claim to match. Impersonated sessions are refused unless
  `UNBOTTLE_WORKOS_ALLOW_IMPERSONATION=true`.
- Post-sign-in redirects are same-site paths only.

### GitHub work done later (the sync queue)

Each queued change records the local user, the GitHub account and the tenant. Right
before anything is sent to GitHub, the worker re-checks that the repository is still
in that tenant, the user is still an active member, the linked GitHub account is still
the recorded one, and the user still has the permission the change needs. A revocation
blocks the job (`denied` or `auth`); unverifiable access makes it wait. Retrying or
discarding needs the job's author, or write access for other people's jobs, and is
audited. Jobs of quarantined repositories wait without running.

The default transport acts as the user's own linked GitHub account. A repository
administrator can explicitly choose bot transport, independently of the access
authority. Each saved job records its transport and immutable destination; a later
policy change or rebinding cannot redirect it. The bot rechecks the real local
actor's membership and permission before delivery, and attributes external copies
to that actor without exposing their email. Native verdicts are mirrored as
attributed `COMMENT` reviews, never as human approvals satisfying GitHub branch
protection. Personal viewed state stays local in bot mode. Live merges, suggestion
commits and branch updates still use the person's own GitHub account.

Media processed in the background updates the GitHub description only as the uploader,
and only when the uploader is the PR's author or had write access; nobody else's
credentials are used.

### Content served from Unbottle's origin

Every authenticated response, including errors and content endpoints, is
`Cache-Control: no-store` (enforced for the whole authenticated surface). All media
responses are `Cache-Control: private, no-store`, `nosniff` and carry a CSP
`sandbox` without `allow-same-origin`. Images and video keep their type and run no
script; SVG runs no script; HTML reports run scripts only in an opaque-origin sandbox
with no network (`connect-src 'none'`) or forms; any other stored type, including
legacy objects with inconsistent metadata, is served as a sandboxed download. Uploads
are typed by their canonical declared type and must match their content (an HTML
document can't be stored as an image). Object keys are generated by the server.
Authenticated API responses are `no-store`. Internal errors return only a request ID.
The public `/readyz` reports coarse status only.

### Audit log

`audit_log` records sign-ins and refusals, GitHub links and refusals, membership
changes, grant changes, token creation and revocation, workspace switches, sync job
retries/discards/denials, repository registration and operator adoptions, with tenant,
actor and request ID. It holds identifiers and outcomes, never tokens or review
content. Triggers make it append-only for the application; that does not protect it
from someone who can write the database file. Ship logs elsewhere if you need tamper
evidence against host administrators.

Workspace administrators can download a tenant-scoped archive through
`GET /api/audit/export`. Operators can export and verify complete archives, then
explicitly prune verified archived rows under an opt-in retention policy. Runtime
audit writes remain append-only; retention is disabled by default. See
[audit export and retention](audit-operations.md) for the format, pagination,
permissions and offline procedure.

### Storage boundary

Source mirrors, the SQLite database and media are stored unencrypted by Unbottle; in
WorkOS mode new data directories are created `0700`. Disk and backup encryption and
host-administrator trust are deployment responsibilities. WorkOS does not encrypt
repository content.

## Configuration reference

| Variable | Modes | Meaning |
| --- | --- | --- |
| `UNBOTTLE_AUTH_MODE` | all | `workos`, `github-compat` or `dev` |
| `UNBOTTLE_WORKOS_API_KEY` or `UNBOTTLE_WORKOS_API_KEY_FILE` | workos | WorkOS API key (secret) |
| `UNBOTTLE_WORKOS_CLIENT_ID` | workos | AuthKit client ID |
| `UNBOTTLE_WORKOS_TENANTS` | workos | `slug=org_ID[,slug=org_ID…]`; slugs are lower-case; `legacy`, `github`, `local` are reserved |
| `UNBOTTLE_WORKOS_WEBHOOK_SECRET` or `…_FILE` | workos | webhook signing secret; without it only polling reconciles (warned) |
| `UNBOTTLE_WORKOS_ISSUER` | workos | exact trusted access-token issuer (SDK default `https://api.workos.com/`); configure it for client-scoped issuers and custom auth domains |
| `UNBOTTLE_WORKOS_BASE_URL` | workos | API base override, for fixtures only |
| `UNBOTTLE_WORKOS_ALLOW_IMPERSONATION` | workos | `true` to accept WorkOS dashboard impersonation (default refused) |
| `UNBOTTLE_IDENTITY_LEASE` | workos | default `1h`; `0` = refuse as soon as WorkOS can't confirm |
| `UNBOTTLE_IDENTITY_RECHECK` | workos | default `5m`; must be positive |
| `UNBOTTLE_ACCESS_LEASE` | workos, compat | default `24h`; `0` = refuse when GitHub can't confirm. `UNBOTTLE_ACCESS_GRACE` is a deprecated alias |
| `UNBOTTLE_SESSION_TTL` | workos, compat | default `168h` (WorkOS), `720h` (compat) |
| `UNBOTTLE_API_TOKEN_TTL` | workos, compat | default `2160h`; must be positive |
| `UNBOTTLE_SECRET` | workos, compat | at least 32 characters; encrypts stored tokens |
| `UNBOTTLE_GITHUB_CLIENT_ID` / `_CLIENT_SECRET` or `_CLIENT_SECRET_FILE` | workos (linking), compat (sign-in) | OAuth App or GitHub App user authorization; callback `/auth/callback` |
| `UNBOTTLE_GITHUB_APP_ID` + key, or `UNBOTTLE_GITHUB_BOT_TOKEN` | workos, compat | background fetches, webhooks, discovery only |
| `UNBOTTLE_PUBLIC_URL` | all | must be `https://…` in WorkOS mode except on loopback |

## Setting up WorkOS

Use a **separate WorkOS project/environment** for Unbottle, starting with staging
for trials. Applications in one environment share users and organizations;
separate environments isolate that directory between products. Unbottle also
enforces its explicit organization allowlist. Configure this in the WorkOS
dashboard; Unbottle never creates WorkOS resources.

1. Create (or choose) the environment and note its API key and the AuthKit **client
   ID**. Store the API key as a secret file (`UNBOTTLE_WORKOS_API_KEY_FILE`).
2. AuthKit → Redirects: add the redirect URI `https://<host>/auth/workos/callback` and
   set the sign-out redirect to `https://<host>/`. Choose the sign-in methods (SSO,
   Google, email) the organization should use.
3. Create one organization per tenant and note each `org_…` ID. Add people by
   invitation, directory sync or SSO; their membership must be **active**. Give
   administrators the `admin` role slug if they should read the audit log (it grants
   no repository access).
4. Webhooks: add `https://<host>/webhooks/workos`, subscribe to
   `organization_membership.created`, `organization_membership.updated`,
   `organization_membership.deleted`, `user.deleted`, `session.revoked` and
   `organization.deleted`, and store the signing secret
   (`UNBOTTLE_WORKOS_WEBHOOK_SECRET_FILE`).
5. Leave impersonation disabled unless support access is intended.
6. Set `UNBOTTLE_WORKOS_ISSUER` to the exact issuer configured for this environment
   when it differs from the SDK default `https://api.workos.com/`. Client-scoped
   environments can use `https://api.workos.com/user_management/<default-client-id>`;
   custom authentication domains use their configured issuer. Applications in one
   environment share the issuer of the default application. Verify the expected
   value from trusted WorkOS configuration; do not accept an arbitrary issuer just
   because a token contains it. A mismatch is refused with a non-secret operator
   diagnostic, without skipping signature or identity checks.
7. Configure `UNBOTTLE_WORKOS_TENANTS`, e.g. `acme=org_01H…`, start Unbottle and check
   the log line `WorkOS sign-in enabled`. `unbottle-server tenants` lists them.

Basic GitHub account-proxy mode uses an OAuth App with callback
`https://<host>/auth/callback`, without an installation or bot token. Background
reads use only the repository's explicitly recorded connector, after membership
and live repository-permission checks. Other members still need their own access.
See [Connecting GitHub](github-connection.md). An optional GitHub App (from
`/setup` or created by hand) uses the same callback; enable expiring user tokens
and configure its installation credentials separately for service transport.

## Migrating existing data

The tenancy migration (database version 10) runs automatically at start-up:

- every existing repository, with its PRs, discussion, media and queued work, moves to
  the quarantined `legacy` tenant, which nobody can sign in to. Nothing is assigned to
  the first person who signs in;
- existing GitHub users become compatibility users; their sessions and API tokens are
  bound to the compatibility tenant (API tokens get a 90-day expiry from creation) and
  are refused in WorkOS mode;
- the old repository access cache is dropped, so access is re-verified;
- authorship recorded by GitHub login is bound to the account that had that login only
  where exactly one account has it; otherwise it stays unbound and nobody can act on it
  as its author. A GitHub login renamed and re-used by someone else before the upgrade
  can't be detected: review legacy pending drafts before adopting if that matters;
- GitHub comment and review IDs become unique per PR instead of globally.

Moving a legacy repository into a tenant is an explicit operator action, after the
destination's owner confirms the data is theirs. Stop the server first (one process per
database):

```sh
unbottle-server tenants
unbottle-server adopt-repo --repo web --to acme --github-repo-id 123456789 \
  --confirm-owner "Jane Doe (CTO) confirmed by email on 2026-10-24"
unbottle-server audit --tenant acme --limit 20
```

The confirmation is recorded in the audit log. Adoption moves data only; every member
still needs their own GitHub permission (or a local grant) to see it. `--from local`
moves a repository registered in development mode (used by the browser tests).

Replace the example repository ID only after verifying the original repository and
its retained PR history. Migration 11 adds stable mirror identities, imported author
IDs, membership ordering and immutable GitHub repository binding. Back up before
upgrading (`unbottle-server backup <path>`). Each migration is a transaction with
foreign-key checks; a failure leaves the last successfully committed version.
Downgrading requires restoration of the pre-upgrade backup.

Migration 12 keys reading progress by stable local user ID, drops ambiguous legacy
rows with an audited count, and adds native grant management and pinned transport
choices for queued work. It cannot reconstruct historical login reuse for viewed
rows. Migration 13 adds a persistent database identity for audit archives and an
append-only prune ledger. Neither migration assigns repository content to a new
WorkOS account merely because it signs in. See
[repository permissions](repository-permissions.md#per-user-review-state) and
[audit operations](audit-operations.md).

## Live verification required before company use

The automated tests run the official WorkOS Go SDK against a protocol fixture. Before
company data is loaded, verify the relevant flows against the real (staging)
WorkOS environment. GitHub integration additionally needs its real OAuth pilot;
installation/bot transport needs a separate GitHub App pilot. Hosted-only
repositories need no GitHub connection.

For hosted-only deployments, also verify API-token Git clone/push, read/write
grants, revocation during uploads, protected PR merges and a consistent restore
of the database and source storage through the actual HTTPS/proxy route.

Provider acceptance:

1. Start with incomplete WorkOS settings and confirm the server refuses to start.
2. Sign in as an active member: the session shows the workspace and the "link your
   GitHub account" state with no repositories. Link GitHub; only repositories that
   account can read appear.
3. Sign in as a WorkOS user with no membership, with an inactive membership, and as a
   member of an organization not in `UNBOTTLE_WORKOS_TENANTS`: each is refused.
   From the refusal, **Sign out and use another account** returns to Unbottle's sign-in
   page (the sign-out redirect must land on `https://<host>/`, and the environment needs a
   working app homepage URL), and the next sign-in offers the hosted page again rather than
   the refused account.
4. Confirm a real access token's claims (`iss`, `sub`, `sid`, `org_id`, `client_id`)
   verify (sign-in succeeds) and that the issuer matches `UNBOTTLE_WORKOS_ISSUER` if a
   custom domain is used.
5. With a member signed in (browser and API token): deactivate the membership in the
   dashboard and confirm both stop within seconds (webhook). Disable the webhook,
   repeat with another user and confirm access ends within `UNBOTTLE_IDENTITY_RECHECK`.
6. Revoke a session in the dashboard and confirm it ends.
7. A member of two organizations: confirm the workspace chooser and switching.
8. Confirm a webhook with a wrong secret is refused (401) and the audit log records the
   above without secrets.
9. Revoke a user's GitHub repository access and confirm their queued GitHub work blocks
   instead of posting.
10. With a pre-WorkOS (GitHub sign-in) account: sign in with WorkOS, link the same GitHub
    account, confirm "use my existing account", and check its history and drafts.
11. Rename a test repository and confirm the same immutable ID remains accessible and
    fetches use its new source, even if the old name is reused. Separately replace the
    object at a registered path and confirm retained data and queued delivery are denied,
    with an identity conflict reported by `unbottle-server tenants`.

Record the results with the deployment evidence; until then, treat WorkOS mode as
unverified against the live service.

## Operator commands

| Command | Use |
| --- | --- |
| `unbottle-server tenants` | tenants, members and repositories (flags unbound or conflicting GitHub identities) |
| `unbottle-server adopt-repo --repo R --to T --confirm-owner "…" [--from legacy\|local] [--github-repo-id N]` | move quarantined (or dev-mode) data into a tenant |
| `unbottle-server bind-github-repo --repo R --tenant T --github-repo-id N --confirm-owner "…" [--github-owner O --github-name N]` | record or correct which GitHub repository a repository is |
| `unbottle-server claim-account --github-id N --workos-user U --confirm-owner "…"` | give a WorkOS user the pre-WorkOS account holding a GitHub account |
| `unbottle-server audit [--tenant T] [--limit N]` | read the audit log |
| `unbottle-server prepare-recovery --confirm-restored-copy` | clear restored provider-verification freshness before reopening an isolated restored copy; retain native grants and recorded revocations |

Run them with the server stopped. Each records its confirmation in the audit log.

Recovery preparation resets WorkOS session/membership check times, bumps membership
versions and clears cached GitHub grants. The first restored request must revalidate
with the providers; an outage cannot reuse freshness inherited from the backup.
Ordinary server restarts keep their outage leases. Preparation retains native grants,
so operators must separately review permission changes made after the backup point
before exposing the restored instance. External systems cannot reconstruct lost local
revocations or other native policy changes.

## Known limitations

- Hosted repositories use tenant-bound API tokens for Git smart HTTP. Pushes,
  bundle imports, branch APIs and native merges share permission and protection
  checks. Repository reads and transport grant access to that repository's source
  objects; hidden Git refs are not a private-workspace boundary. See
  [hosting and protection](repository-hosting.md). SSH, native CI/required checks,
  signed-commit requirements and directory-level source permissions are not implemented.
- Reading state uses stable local user IDs. Pre-upgrade viewed rows have no
  timestamp or historical login record; migration can drop ambiguous rows but
  cannot detect every rename/reuse that happened before the upgrade.
- After a GitHub outage, Unbottle waits up to 30 seconds before asking GitHub again, so
  a revocation made during that window takes effect on the next check after it.
- Ordinary repository permission checks use a five-minute cache. Each outgoing
  delivery and incoming fetch/pull separately confirms the immutable repository
  identity before transport; a cached grant alone cannot authorize that transport.
- Authenticated responses are never cached by the browser, so diff hunks are re-fetched
  on each page load.
- Audit archives are exported locally; forwarding, off-host custody and archive
  retention remain operator responsibilities. Pruned rows can remain in older
  backups until those expire.
- Webhooks from GitHub remain authenticated by `UNBOTTLE_WEBHOOK_SECRET`; they only
  schedule reads and never grant access.

The [recovery procedure](recovery-operations.md) covers encrypted full backups, fresh-volume restores, provider freshness invalidation and native policy review before reopening access. Provider refresh tokens may require fresh sign-in after rollback; they are never bypassed.
