# Unbottle

A development and review platform for humans and agents. Unbottle is intended to
be the home for repositories, PRs, discussions and reviews. Connect GitHub for
existing repositories, or host Git repositories directly in Unbottle without a
GitHub account. GitHub can receive selected review records in the background.
The [three-phase roadmap](docs/architecture.md#stages-toward-an-independent-platform)
separates the review experience, Git repository platform and future continuous
versioning for agents.

**See it in five minutes:** with Go, Bun, Git and curl, `deploy/demo/demo.sh up` starts a
seeded local instance, and [the tour](docs/tour.md) walks through many agents' changes and their
overlaps, a review with checks, a land gated by a required check, a published branch and a secret file.

The review experience includes:

- **Walkthroughs**: code is read in a logical order (sections of hunks), not alphabetically. Every changed hunk must appear somewhere, so nothing can hide.
- **Video and animated diagrams**: video chapters and diagram steps link to code, so the diff follows along as they play.
- **Big diffs**: Unbottle computes diffs itself from a git mirror. Nothing is truncated, and the virtualized viewer loads hunk bodies as they are needed.
- **Moved code**: blocks moved between or within files show as moves (purple, linked to the other side), not as deletions and additions. Exact moves are dimmed so real changes stand out.
- **Review across force-pushes**: every head is pinned, so you can view "changes since your last review" even after history rewrites.
- **Durable review work**: comments, reviews, viewed state, and PR edits save in
  Unbottle together with a persistent synchronization job. GitHub receives the
  changes in the background; an outage does not turn a successful local save
  into lost review work. The UI and API expose pending and blocked delivery.
- **Review and merge**: approve or request changes with batched pending comments, threaded replies, and resolution synced with GitHub. CI checks show in the header, and failing-check annotations appear on the exact diff lines. Merges pin the head you reviewed.
- **Inbox**: PRs grouped by what you should do next: reviews requested from you, your PRs and what each is waiting on, and PRs that changed since you reviewed them.
- **GitHub PR integration**: reviewers (users and teams), assignees, labels, draft/ready, base branch, auto-merge, viewed files, comment edits and deletions. Reviewers can write `suggestion` blocks, and the author commits one or several as a single commit.
- **Stacked PRs**: a PR based on another PR's branch shows the whole stack, and warns when a lower layer changed and a layer needs a rebase.
- **WorkOS identity and tenant authorization**: each workspace maps to an
  approved WorkOS organization. GitHub authority requires membership and the
  user's own linked GitHub permission; native authority requires an explicit
  local grant. Stored GitHub permissions support
  bounded outage access. See the [security contract](docs/architecture.md#identity-tenants-and-repository-authorization).
- **Native repository permissions and bot copies**: repository administrators
  manage grants and can explicitly choose bot delivery for GitHub copies.
  Authorized WorkOS members can review without linking GitHub.
  See [repository permissions](docs/repository-permissions.md).
- **Git repository hosting**: browse code and history at a pinned revision,
  clone/fetch/push hosted repositories over authenticated HTTPS, administer branches
  and protection, and merge native PRs at their reviewed head. CLI and MCP reads
  use the same repository permissions. GitHub mirrors remain read-only source
  copies here. Administrators can make a hosted repository readable by its whole
  workspace, and writers publish and withdraw branches from the Branches page, seeing
  exactly what becomes readable. See [repository hosting](docs/repository-hosting.md).
- **Continuous Lab (experimental)**: an opt-in, independent versioning POC with
  private workspaces, immutable saves, exact shared checkpoints, concurrent
  development integration, explicit retained conflicts and checked release snapshots.
  It includes browser and agent interfaces; its configured declarative checks do not
  execute repository code. Off by default. See [the POC guide](docs/continuous-lab.md).
- **Changes (experimental)**: agents create a change on a hosted repository,
  read and edit its files through REST or MCP without a clone, see on every save
  whether it still merges and which other changes touch the same files, and land
  it as one ordinary commit, many agents at once. A repository's Changes tab
  shows them live: what can land, what conflicts, which files several changes
  touch, and each change's diff, with Land and Abandon for those allowed. Off by
  default (`UNBOTTLE_CHANGES`). See [changes](docs/changes.md).
- **Checks from agents**: anyone with write access reports what they found on
  an exact commit (a name, a status, a summary, details and findings at
  specific lines) over REST, MCP or `unbottle check`. The review page and the
  change page show the checks for the revision or head shown, with findings in
  the diff, and mark results for earlier revisions as earlier. They record
  results only: nothing runs them and they gate nothing. See [checks](docs/checks.md).
- **Secret files (experimental)**: a hosted repository's writers push and pull
  its `.env`-style files with the CLI, encrypted at rest, kept out of Git,
  never sent to a browser or through MCP, and nonexistent to everyone without
  `write` except workspace administrators reading the audit log. Off by default
  (`UNBOTTLE_SECRET_FILES`). See
  [secret files](docs/secret-files.md).
- **Media from CI**: CI uploads screenshots and recordings with an API token, tied to the commit they were made for and grouped per run. Before/after image comparisons are shown with a slider. Videos can be transcribed: captions, a clickable transcript, and search over what was said.
- **Agent-friendly**: an MCP server at `/mcp` gives agents a PR's full context in walkthrough order (with hunk IDs, review state, failing checks and video transcripts), plus comments, reviews, metadata and suggestions, and lets them propose walkthroughs for the author to accept. `unbottle pr context <id>` prints the same context. See [Agents](#agents).

Status: trial prototype. See [trial goals](docs/trial-goals.md) for feature scope,
[testing](docs/testing.md) for the automated coverage and local commands, and the
[backlog](docs/backlog.md) for the remaining work before a live pilot.
The WorkOS security layer has synthetic regression coverage. Company testing
still requires live identity, permission and recovery acceptance; GitHub-backed
repositories additionally need a real GitHub pilot. An older GitHub-only demo
does not establish that readiness. See [security setup and migration](docs/security.md).

## Self-hosting

A single image contains the server, the web app, the `unbottle` CLI, git and ffmpeg. [`deploy/compose.yml`](deploy/compose.yml) runs it with MinIO, plus an optional Litestream sidecar for continuous SQLite backups:

```sh
cp deploy/.env.example deploy/.env       # configure WorkOS, tenant bindings, GitHub and storage
docker compose -f deploy/compose.yml --env-file deploy/.env up -d --build
```

[docs/self-hosting.md](docs/self-hosting.md) covers the reverse proxy (Caddy with automatic TLS), webhooks, upgrades, backups and restore, and troubleshooting. `GET /healthz` (liveness) and `GET /readyz` (database, git and storage checks; 503 when a required check fails) need no authentication. `unbottle-server backup <path>` writes a consistent snapshot of the database while Unbottle runs.

## Layout

```
server/   Go API server (SQLite, git mirror, diff engine, media pipeline, GitHub sync)
web/      TanStack Router + Query + Virtual SPA (Vite, React)
cli/      Go CLI (`unbottle`)
```

## Requirements

Go 1.26+, Bun, `git`, `ffmpeg`/`ffprobe`, and an S3-compatible store (MinIO, Garage, SeaweedFS, R2, S3). Small setups can keep media on the local disk instead (`UNBOTTLE_STORAGE_DIR`).

## Running locally

```sh
docker compose -p unbottle up -d            # MinIO on :9000 (console :9001)
(cd web && bun install && bun run build)
go build -o bin/unbottle-server ./server/cmd/unbottle
go build -o bin/unbottle ./cli/cmd/unbottle
ln -sf unbottle bin/ub                   # optional short alias: ub pr create

UNBOTTLE_S3_ENDPOINT=127.0.0.1:9000 UNBOTTLE_S3_ACCESS_KEY=unbottle UNBOTTLE_S3_SECRET_KEY=unbottle-dev-secret \
  ./bin/unbottle-server
# open http://127.0.0.1:7420
```

For frontend development, run `bun run dev` in `web/` (it proxies `/api` and `/media` to the server).

## Tests and CI

`go test -timeout 20m ./...` runs the backend suite. `deploy/ci/go-test.sh` runs it
as CI does, with the race detector and the `server/internal/api` package split into
partitions that run at once, then vets and builds; `deploy/ci/go-test.sh api 2 4`
runs one partition of four. In `web/`, run `bun install --frozen-lockfile`,
`bun run test:unit` for browser identity and live-update races, `bunx playwright install chromium`,
then `bun run test:e2e` to build the frontend
and exercise the core review flows in Chromium. Each browser test starts isolated
Unbottle and fake GitHub servers with synthetic data; it needs no GitHub credentials
or existing development server. See [testing](docs/testing.md) for prerequisites,
coverage, debugging and retained failure evidence.

The [CI workflow](.github/workflows/ci.yml) runs Go tests/builds and the frontend
build/browser suite on pull requests and pushes to `main`.

### Reviewing during a GitHub outage

The Unbottle server must remain reachable. Already fetched code, PR records,
discussion, and review progress are stored on its side. Existing sessions and
API tokens keep working during a transient GitHub failure; initial sign-in and
access to a repository never verified for that user still require GitHub.

Comments, replies, edits, deletions, thread resolution, reviews, viewed state,
and PR text and review metadata save locally. Their outgoing work is committed
in the same transaction and survives a restart. Workers deliver it as the
originating user, preserving dependencies and checking for earlier successful
copies before retrying an ambiguous create. Transient failures retry with
backoff; definitive refusals become visible blocked jobs. Signing in again
resumes jobs blocked on that user's credentials.

The PR's sync indicator distinguishes saved work from its GitHub copy and shows
pending jobs, errors, retry actions, and incoming freshness. REST clients use
`GET /api/prs/{id}/sync` or `GET /api/sync`; agents can use `get_sync_status`.
`POST /api/sync/jobs/{jid}/retry` retries a job. An actor can manage their own
jobs; managing another user's job needs repository write access.

Previously verified GitHub repository access is available for up to 24 hours
since its last successful check by default (`UNBOTTLE_ACCESS_LEASE`). The UI
warns when access relies on stored verification. A definitive denial does not
use that fallback. WorkOS identity and membership have a separate one-hour
outage lease (`UNBOTTLE_IDENTITY_LEASE`), with normal revalidation every five
minutes. Set either lease to `0` to fail closed when that provider cannot
revalidate. Failures never extend the last successful verification time.

Webhooks record durable incoming work. Periodic reconciliation also refreshes
known GitHub PRs and lists linked repositories to discover new or reopened PRs
whose webhook was missed, by default every ten minutes. Without an App/bot,
reads use the member who explicitly connected the repository, with their access
rechecked; disconnecting that member pauses background reads. While a local operation is
pending or blocked, its intent takes precedence over incoming GitHub data;
concurrent external edits are not merged automatically. Discarding a sync job
stops delivery and lets later incoming data replace the affected local field.

GitHub-backed merging, auto-merge, suggestion commits, and branch updates require
live GitHub checks. Native repositories merge locally under Unbottle protection.
A locally saved review may not yet satisfy GitHub's merge rules;
the merge panel shows synchronization lag separately from merge readiness.

GitHub holds only selected mirrored records. Back up the Unbottle database,
source history, and media to preserve private drafts, walkthroughs, media, and
pending work. See [self-hosting](docs/self-hosting.md) and the
[architecture](docs/architecture.md).

Existing deployments need an explicit tenant migration. Old repositories are
quarantined, their immutable GitHub IDs must be bound, and existing people claim
their accounts after proving both WorkOS and GitHub identities. Review history,
private drafts and queued actors retain their local IDs. See
[the upgrade procedure](docs/self-hosting.md#first-upgrade-to-tenant-authorization).

Workspace administrators can download tenant audit archives, and operators can
export, verify and explicitly prune archived entries. Retention is disabled by
default; runtime audit records remain append-only. See
[audit operations](docs/audit-operations.md).

### Signing in

`UNBOTTLE_AUTH_MODE` selects the identity boundary:

- **`workos` — hosted tenant mode.** WorkOS AuthKit identifies the user, and an
  explicit organization allowlist binds tenants. GitHub OAuth links a code-host
  account after sign-in; it is not a second route around WorkOS. A WorkOS account
  can exist without GitHub. GitHub authority requires that user's verified GitHub
  access; native authority uses local grants. Partial WorkOS configuration fails startup.
- **`github-compat` — compatibility mode.** The older GitHub sign-in flow uses
  one separate workspace. Select it explicitly for a non-loopback listener;
  it is not the WorkOS tenant deployment for company testing.
- **`dev` — local single-user mode.** Loopback only, with loopback Host and Origin
  checks. It can use `GITHUB_TOKEN` (or `gh auth token`) or review local repositories
  without GitHub. It is not a hosted authorization model.

WorkOS uses `$UNBOTTLE_PUBLIC_URL/auth/workos/callback`. The GitHub App/OAuth App
uses `$UNBOTTLE_PUBLIC_URL/auth/callback`. Set a random `UNBOTTLE_SECRET` of at
least 32 characters to encrypt stored provider tokens. Background repository
reads can use the account that explicitly connected a repository in OAuth proxy
mode, or configured App installation credentials / `UNBOTTLE_GITHUB_BOT_TOKEN`.
Service access never grants another user permission to see repository contents.
For one-time account authorization without an App installation, see
[Connecting GitHub](docs/github-connection.md).

The CLI signs in with `unbottle auth login`, which opens the browser and receives
an Unbottle API token on a one-shot loopback port. CI uses a token created under
**Settings → API tokens** (`UNBOTTLE_TOKEN=unbottle_…`). Tokens belong to one
user and tenant, expire, and remain subject to membership and repository checks.

An unconfigured bootstrap instance can create the GitHub App through **`/setup`**
and GitHub's [manifest flow](https://docs.github.com/en/apps/sharing-github-apps/registering-a-github-app-from-a-manifest).
It answers only loopback clients or requests carrying `UNBOTTLE_SETUP_TOKEN`.
For WorkOS hosting, configure the providers before starting; do not remove a
working identity configuration to re-enable setup. See
[self-hosting](docs/self-hosting.md#3-connect-github).

GitHub App permissions: Pull requests (read/write), Contents (read/write, to apply suggestions and update branches), Issues (read, for conversation-comment webhooks), Checks (read), Commit statuses (read), Metadata (read), Members (read, for team reviewers). Subscribe the App's webhook to Push, Pull request, Pull request review, Pull request review comment, Pull request review thread, Issue comment, Check run and Status.

### Configuration

| Variable | Default | Purpose |
|---|---|---|
| `UNBOTTLE_ADDR` | `127.0.0.1:7420` | Listen address |
| `UNBOTTLE_DATA_DIR` | `./data` | SQLite DB, git mirrors, scratch space |
| `UNBOTTLE_PUBLIC_URL` | `http://$UNBOTTLE_ADDR` | Links written into GitHub PR bodies |
| `UNBOTTLE_WEB_DIR` | `./web/dist` | Built frontend |
| `UNBOTTLE_AUTH_MODE` | inferred locally; Compose uses `workos` | `workos`, `github-compat`, or loopback-only `dev`; partial WorkOS configuration never downgrades |
| `UNBOTTLE_SECRET` | – | Required with authentication; encrypts stored provider tokens |
| `UNBOTTLE_WORKOS_API_KEY` / `_API_KEY_FILE` | – | WorkOS server API key, inline or mounted from a private file |
| `UNBOTTLE_WORKOS_CLIENT_ID` | – | AuthKit application in the dedicated environment |
| `UNBOTTLE_WORKOS_TENANTS` | – | Approved `slug=org_ID` bindings, comma separated; required in WorkOS mode |
| `UNBOTTLE_WORKOS_WEBHOOK_SECRET` / `_WEBHOOK_SECRET_FILE` | – | Verify `/webhooks/workos` revocation events; polling remains available without webhooks |
| `UNBOTTLE_WORKOS_ISSUER` | SDK default | Trusted issuer for a custom AuthKit domain |
| `UNBOTTLE_WORKOS_BASE_URL` | WorkOS API | Protocol-fixture override; not needed for deployment |
| `UNBOTTLE_WORKOS_ALLOW_IMPERSONATION` | `false` | Refuse WorkOS impersonated sessions unless explicitly enabled |
| `UNBOTTLE_AUDIT_RETENTION_DAYS` | `0` | Keep audit entries forever by default; offline verified-archive pruning can opt into at least 30 days |
| `UNBOTTLE_GITHUB_CLIENT_ID` / `_CLIENT_SECRET` | – | Explicit account linking in WorkOS mode; sign-in in compatibility mode |
| `UNBOTTLE_GITHUB_CLIENT_SECRET_FILE` | – | Private file alternative to the inline OAuth client secret; never both |
| `UNBOTTLE_GITHUB_APP_SLUG` | – | Optional App URL slug for installation guidance; unset for OAuth-only proxy mode |
| `UNBOTTLE_GITHUB_APP_ID` / `_APP_PRIVATE_KEY_FILE` | – | GitHub App for background work (`UNBOTTLE_GITHUB_APP_PRIVATE_KEY` takes the PEM inline instead of a file) |
| `UNBOTTLE_GITHUB_BOT_TOKEN` | – | Alternative to the App for background work |
| `UNBOTTLE_GITHUB_WEB_URL` | `https://github.com` | GitHub Enterprise web URL (OAuth endpoints) |
| `GITHUB_TOKEN` | `gh auth token` | Dev mode only; without it Unbottle runs local-only |
| `UNBOTTLE_GITHUB_API_URL` | github.com | GitHub Enterprise (or the fake below) REST base URL |
| `UNBOTTLE_WEBHOOK_SECRET` | – | Enables `POST /webhooks/github` (subscribe to push, pull_request, reviews, comments, check_run, status) |
| `UNBOTTLE_ACCESS_LEASE` | `24h` | Maximum GitHub repository grant age during an outage; `0` disables fallback |
| `UNBOTTLE_ACCESS_GRACE` | – | Deprecated alias for the repository access lease; prefer `_ACCESS_LEASE` |
| `UNBOTTLE_IDENTITY_LEASE` | `1h` | Maximum WorkOS session/membership verification age during an outage; `0` disables fallback |
| `UNBOTTLE_IDENTITY_RECHECK` | `5m` | Normal WorkOS revalidation interval |
| `UNBOTTLE_SESSION_TTL` | `168h` WorkOS, `720h` compatibility | Absolute local session lifetime (Go duration) |
| `UNBOTTLE_API_TOKEN_TTL` | `2160h` | Maximum lifetime of tenant-bound API tokens (Go duration) |
| `UNBOTTLE_SYNC_PULL_INTERVAL` | `10m` | Refresh known PRs and discover missed new/reopened PRs through the explicit account connection or configured App/bot. `0` disables periodic reads while retaining webhooks and manual pulls |
| `UNBOTTLE_REPO_VISIBILITY` | `off` | `on` lets administrators make hosted repositories readable by their workspace, limited to explicitly published branches ([details](docs/repository-permissions.md#workspace-readable-repositories-and-published-branches)) |
| `UNBOTTLE_PUBLIC_REPOS` | `off` | With `UNBOTTLE_REPO_VISIBILITY=on`, `on` lets administrators make such repositories public: anyone, without an account, can read and clone their published branches ([details](docs/repository-permissions.md#public-repositories)) |
| `UNBOTTLE_S3_ENDPOINT` / `_ACCESS_KEY` / `_SECRET_KEY` / `_BUCKET` / `_REGION` / `_SSL` | – / – / – / `unbottle` / `us-east-1` / `false` | Media storage |
| `UNBOTTLE_STORAGE_DIR` | – | Store media on the local filesystem instead of S3 (used when `UNBOTTLE_S3_ENDPOINT` is unset) |
| `UNBOTTLE_SETUP_TOKEN` | – | Unlocks `/setup` (GitHub App creation) for non-loopback clients while sign-in is unconfigured |
| `UNBOTTLE_LOG_FORMAT` / `UNBOTTLE_LOG_LEVEL` | `text` / `info` | `json` for structured logs; level `debug`, `info`, `warn` or `error` |
| `UNBOTTLE_CHANGES` | `off` | `on` lets agents create, edit and land [changes](docs/changes.md) on hosted repositories; the server checks Git at startup and refuses to start if it lacks what changes need |
| `UNBOTTLE_SECRET_FILES` | `off` | `on` lets writers of hosted repositories push and pull encrypted [secret files](docs/secret-files.md) with API tokens |
| `UNBOTTLE_TRANSCRIBE_CMD` | – | Speech-to-text command for video transcripts, e.g. `whisper-cli -m model.bin -ovtt -of {out} {in}` ([details](docs/ci-media.md#transcripts)) |

## Using it

```sh
unbottle repo add owner/repo                 # or a GitHub URL or a local path
git push -u origin my-branch
unbottle pr create                           # opens the PR in Unbottle and on GitHub
unbottle media add 12 demo.mp4 -title "Walkthrough"
unbottle media add -repo app -github-pr 34 -commit $SHA -group "playwright run 7" video.webm   # from CI
unbottle diagram add 12 flow.json            # {"title": "...", "steps": [{"title", "caption", "source" (Mermaid), "filePath", "line"}]}
unbottle pr context 12 > context.md          # for agents
unbottle pr comment 12 -file a.go -line 3 -body "…" -pending   # add to your review
unbottle pr review 12 -approve | -request-changes -body "…"
unbottle pr status 12                        # reviews, checks, blockers
unbottle pr merge 12 -method squash
unbottle pr propose-walkthrough 12 order.json   # suggest a reading order; the author accepts or dismisses it
unbottle mcp                                 # MCP URL and client config for agents
unbottle change create notes -title "Add notes"           # a change, with UNBOTTLE_CHANGES=on (docs/changes.md)
unbottle change checkout notes ch_3k… work src docs/*.md  # only the files asked for, no clone
unbottle change watch work                   # saves edits as they settle; prints overlaps and conflicts at once
unbottle change status work | save work | sync work | land work
unbottle check report -repo app -commit $SHA -name tests -status failed -annotations findings.json   # docs/checks.md
unbottle check list -pr 12                  # checks per revision; inside a change directory, per head
unbottle secrets push notes -dir . config/.env   # with UNBOTTLE_SECRET_FILES=on (docs/secret-files.md)
unbottle secrets pull notes ../notes-secrets     # files readable by you only; values are never printed
```

### Trying the GitHub flow without GitHub

`unbottle-fakegh` is an in-memory fake of the GitHub API that Unbottle uses (PRs, reviews, threads, checks, merge):

```sh
go build -o bin/unbottle-fakegh ./server/cmd/unbottle-fakegh
./bin/unbottle-fakegh -head <sha> -annotate path/to/file.go:24 &
GITHUB_TOKEN=fake UNBOTTLE_GITHUB_API_URL=http://127.0.0.1:7421/api/v3 ./bin/unbottle-server
# or, to exercise sign-in (the fake's consent screen auto-approves):
UNBOTTLE_SECRET=$(openssl rand -hex 32) UNBOTTLE_GITHUB_CLIENT_ID=x UNBOTTLE_GITHUB_CLIENT_SECRET=x \
  UNBOTTLE_GITHUB_WEB_URL=http://127.0.0.1:7421 UNBOTTLE_GITHUB_API_URL=http://127.0.0.1:7421/api/v3 \
  UNBOTTLE_GITHUB_BOT_TOKEN=bot ./bin/unbottle-server
```

In the UI:
- `j`/`k` move between hunks, `n`/`p` between sections, and `v` marks the current hunk viewed.
- Click a line number to comment.
- **Edit** in the walkthrough panel lets you drag files between sections.
- **Record** in the media panel captures your screen and mic.
- **Edit chapters** links moments in a video to the code currently on screen.
- **Compare** in the media panel turns two attached images into a before/after slider.
- Media uploaded with a group (one per CI run, say) is collapsed under the group name; click it to expand.

### Media from CI

CI uploads with an API token, by Unbottle PR id or by repository plus branch or GitHub PR number, using `curl` or `unbottle media add`. See [docs/ci-media.md](docs/ci-media.md) for the API, GitHub Actions examples (Playwright videos and screenshots), before/after comparisons, and transcription setup.

## Agents

Unbottle serves an [MCP](https://modelcontextprotocol.io) server over Streamable HTTP at `$UNBOTTLE_PUBLIC_URL/mcp`. It authenticates exactly like the REST API: send an Unbottle API token as `Authorization: Bearer unbottle_…`. The agent acts as the token's owner, with that person's GitHub permissions, so it only sees repos they can read and needs write access for the same actions they would.

```sh
unbottle mcp        # prints the URL and a config snippet with your token
```

```json
{
  "mcpServers": {
    "unbottle": {
      "type": "http",
      "url": "https://unbottle.example.com/mcp",
      "headers": { "Authorization": "Bearer unbottle_…" }
    }
  }
}
```

Most clients (Claude Code's `.mcp.json`, Cursor, VS Code) accept this shape; in Claude Code you can also run `claude mcp add --transport http unbottle <url> --header "Authorization: Bearer unbottle_…"`. Create a dedicated token for each agent under **Settings → API tokens**, so you can revoke it on its own.

Tools:

| Tool | What it does |
|---|---|
| `list_prs(state, repo)` | PRs you can read, with their Unbottle IDs |
| `get_pr_context(pr, since?, include_generated?)` | The markdown context (same as `unbottle pr context`). Each hunk is fenced as ` ```diff id=<hunk id>` |
| `get_diff_hunks(pr, ids)` | Full hunks with old/new line numbers, for line comments |
| `list_comments(pr)`, `add_comment(pr, body, file?, line?, side?, reply_to?, pending?)` | Read and write comments, replies and pending review comments |
| `submit_review(pr, event, body)` | Save a verdict and publish draft comments in Unbottle; copy the review to GitHub in the background |
| `get_status(pr)` | Reviews, checks, auto-merge, blockers |
| `get_sync_status(pr)` | Pending and blocked delivery plus incoming freshness for a PR |
| `retry_sync(job)` | Retry an authorized queued or blocked synchronization job |
| `propose_walkthrough(pr, sections, rationale?)` | Suggest a reading order (see below) |
| `add_diagram(pr, title, steps)`, `set_chapters(media_id, chapters)` | Media, as in the UI (write access) |
| `create_pr(repo, title, body, base, head, publish, draft, reviewers?, assignees?, labels?)` | Save a PR from available Git refs and optionally queue GitHub publication; `githubNumber` is initially zero until published |
| `update_pr_meta(pr, add_reviewers?, remove_reviewers?, add_assignees?, remove_assignees?, labels?, draft?, base?)` | Save reviewers, assignees, labels, draft and base branch locally, then synchronize (write access) |
| `apply_suggestions(pr, items, message?)` | Commit ```` ```suggestion ```` blocks from comments as one commit (write access) |
| `report_check`, `list_checks`, `get_check`, `list_pr_checks`, `list_change_checks` | Report and read [checks](docs/checks.md) on an exact commit, per PR revision or per change head (reporting needs write access) |

### Walkthrough proposals

An agent's walkthrough never overwrites the author's. `propose_walkthrough` (or `unbottle pr propose-walkthrough <id> file.json`, or `POST /api/prs/{id}/walkthrough/proposals`) stores a proposal with its author, rationale and time:

```json
{ "rationale": "Read the test first.", "sections": [{ "title": "Intent", "body": "…", "hunks": ["455ff3a8644037e5"] }] }
```

Hunk IDs are checked against the current diff. Unknown or repeated IDs are dropped and returned in `dropped`; hunks left out are counted in `unassigned` and show under "Other changes". Anyone who can read the PR can propose.

In the walkthrough panel, each proposal shows as a banner ("@bot proposed a walkthrough"). **Preview** renders it in the outline and diff, as the editor does. **Accept** replaces the walkthrough (write access required). **Edit** opens it in the editor first. **Dismiss** deletes it. Over REST: `GET …/walkthrough/proposals`, `POST …/proposals/{pid}/accept`, `DELETE …/proposals/{pid}`. A proposal made before a later push is marked stale; on accept, hunks that changed are dropped and their new versions land in "Other changes".

## How it works

- **Diffs:** `git diff --find-renames` runs against a bare mirror and is parsed in a streaming pass (about 16 ms for 100k lines). Results are cached by commit pair. The client loads a manifest first and fetches hunk bodies lazily for whatever is on screen.
- **Moved code:** after parsing, deleted and added lines are hashed (trimmed, blank lines skipped), matched from lines that are rare on the added side, and chained across small edits; the longest blocks win and each line joins at most one move. It adds about 3 ms to the 100k-line parse.
- **Hunk IDs** are content hashes (file + changed lines), so viewed state and walkthrough assignments survive pushes that leave a hunk unchanged. When a push rewrites an assigned hunk, the file's new hunks take its place in the same section.
- **Media:** uploads stream straight to S3 (or a local directory). Videos are transcoded to H.264 MP4 with a poster frame and GIF preview, and are served through the API with Range support. HTML is served with a CSP sandbox and rendered in a sandboxed iframe. Media is flagged stale when the files it references change after the commit it was made for.
- **Transcripts:** when `UNBOTTLE_TRANSCRIBE_CMD` is set, the processor extracts 16 kHz mono audio after transcoding, runs the command, and parses the VTT, SRT or whisper JSON it writes into timed segments. The segments are indexed with SQLite FTS5 and served as a WebVTT caption track.
- **PR text:** a PR's title and description carry a `textRevision`. A database
  trigger raises it whenever either changes, whatever writes it (an edit, a
  rename imported from GitHub, a change review asked for again, or an older
  binary after a rollback), so a writer added later is covered too.
  `PATCH /api/prs/{id}` writes only the fields it names and answers with the
  revision it committed (`committedTextRevision`). With `expectedTextRevision`
  it is refused with 409 when the text changed since: the error carries
  `reason: "text_changed"` and the current `textRevision`, `title` and `body`,
  so an edit based on an older version can't replace a newer one. The web
  editor sends the revision it opened on and, on a 409, keeps the person's text
  and shows the current text before letting them replace it; a 409 whose current
  text is exactly what it was sending counts as saved. Each editor sends one save
  at a time, and Edit is not offered while the PR is being read again.
- **Reviews:** pending comments stay private until the reviewer submits a verdict.
  The verdict, reviewed revision, comments, and outgoing work are saved locally.
  Each pending line comment is published on the revision it was written on; the
  verdict is bound to the head submitted. On GitHub, the review for that head
  carries the comments written on it, and a comment written on an earlier
  revision is sent on its own with that revision's commit, as a line comment
  saved at once is; where GitHub can't place it there (the line, or the commit
  no longer in the PR), it becomes a linked conversation comment naming that
  revision. Discarding the review's sync job does not stop such a comment from
  reaching GitHub, as for a line comment saved at once.
- **Comments on earlier revisions:** every view of a PR shows its current head on
  the right. A line comment written on an earlier revision is drawn on a line only
  when that line's text is exactly the text it was written on: the server follows
  the line through the difference between the two revisions (renames included),
  and the comment says which revision it was written on. Otherwise it is not drawn
  at any line. Conversation marks it as written on an earlier version, names the
  revision, quotes the line it was written on when it has been read, and gives the
  reason: its line changed or was removed, its file is gone, its line is outside
  the diff on screen, it is on the old (left) side of an earlier version, its
  revision couldn't be read, or it hasn't been placed yet. Its file's header
  counts such comments. `GET /api/prs/{id}/comments` carries this as
  `placement` on each such comment (`revision`, then `path`, `line` and `side`
  when it maps, or `reason` when it doesn't, with `path` naming the file on
  screen when its line changed in a renamed file, and `writtenText`). A path that
  isn't valid UTF-8 is never placed (`unavailable`). Placing costs one cached
  diff per earlier revision and one file read per file quoted (a changed line is
  quoted from the diff when the diff holds its text, otherwise from one file
  read), at most 16 of these not already remembered per request.
  A comment whose diff is past that limit is `not_placed`, and the page reads the
  comments again, up to three times. A quote past it is left out until a later
  read of the comments.
  GitHub synchronization uses the original actor and stable operation markers;
  retries and restarts reconcile existing copies before creating new ones.
  Replies and thread resolution preserve their dependencies in the queue.
- **GitHub:** a managed PR-body block contains the summary, walkthrough outline,
  media preview, and link back; text outside it is preserved. Webhooks persist
  incoming tasks, and periodic reads recover missed updates. Incoming pulls
  preserve unsynced local work and only infer comment deletion from a complete
  listing. See [reviewing during an outage](#reviewing-during-a-github-outage).

## Current limits

- Automated integration tests use synthetic provider fixtures. Live WorkOS
  offboarding/webhook delivery and deployment/restore acceptance remain pilot
  gates. GitHub integration needs its own live OAuth pilot, and optional App/bot
  transport needs a separate installation-token pilot.
- Run a single Unbottle server process against each database. Sync recovery and
  worker coordination currently assume one process.
- Hosted repositories support Git smart HTTP, branch administration and native
  protected merges. GitHub mirrors still use GitHub for code writes and merges.
  SSH Git hosting, Git LFS, built-in CI runners, native auto-merge, code-owner
  and signed-commit policies, external code publication and social integration
  remain phase-two work (required checks can be reported by external CI via the
  checks API). Ordinary repositories use Git. The opt-in Continuous Lab
  is an experimental independent backend with bounded snapshots and no claim of
  production scale or arbitrary CI validation. See [hosting limits](docs/repository-hosting.md)
  and [Continuous Lab](docs/continuous-lab.md).
- Existing markerless comments that failed delivery before the durable queue was
  introduced are blocked for explicit review; automatically posting them could
  duplicate an earlier remote success.
- Review work on unpublished linked PRs is held locally until publication, then
  released in its original order. Older reviews saved before durable submission
  snapshots existed cannot recover those snapshots automatically; their existing
  comments use the legacy publication catch-up.
- GitHub placement errors that the integration recognizes use anchored comment
  copies. Unrecognized validation errors remain blocked for inspection. The
  classifier still needs validation against live GitHub responses.
- Browser coverage is a baseline for the core review flows; it does not cover every
  trial acceptance criterion, browser or viewport. See the [coverage list](docs/testing.md).
- MCP tools support diagrams and video chapters; recording/image uploads use the
  CLI or REST API. There is no MCP file-upload tool yet.
- The media worker uses two in-process workers backed by SQLite rows. Interrupted
  jobs resume after restart; failed jobs are marked failed without automatic retry.
- Video transcription requires an external speech-to-text command and model.
- There is no merge-queue integration or HLS adaptive streaming. Videos use MP4
  with faststart. These and performance work are tracked in the [backlog](docs/backlog.md).

Operational backups, fresh-volume restore and access revalidation are documented in [recovery operations](docs/recovery-operations.md). Complete the [live pilot checklist](docs/pilot-checklist.md) before company testing.

## Acknowledgements

Interface icons are from [Lucide](https://lucide.dev) (ISC licence, with portions from Feather under the MIT licence).
