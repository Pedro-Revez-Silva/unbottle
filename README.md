# Lens

A PR review platform that sits on top of GitHub. Developers push to GitHub as usual, then open and review PRs in Lens. Lens creates the GitHub PR, keeps comments in sync, and adds what GitHub lacks:

- **Walkthroughs**: code is read in a logical order (sections of hunks), not alphabetically. Every changed hunk must appear somewhere, so nothing can hide.
- **Video and animated diagrams**: video chapters and diagram steps link to code, so the diff follows along as they play.
- **Big diffs**: Lens computes diffs itself from a git mirror. Nothing is truncated, and the virtualized viewer stays smooth at 100k+ lines.
- **Moved code**: blocks moved between or within files show as moves (purple, linked to the other side), not as deletions and additions. Exact moves are dimmed so real changes stand out.
- **Review across force-pushes**: every head is pinned, so you can view "changes since your last review" even after history rewrites.
- **Review and merge**: approve or request changes with batched pending comments, threaded replies, and resolution synced with GitHub. CI checks show in the header, and failing-check annotations appear on the exact diff lines. Merges pin the head you reviewed.
- **Inbox**: PRs grouped by what you should do next: reviews requested from you, your PRs and what each is waiting on, and PRs that changed since you reviewed them.
- **The whole GitHub PR page**: reviewers (users and teams), assignees, labels, draft/ready, base branch, auto-merge, viewed files, comment edits and deletions, all synced both ways with GitHub. Reviewers can write `suggestion` blocks, and the author commits one or several as a single commit.
- **Stacked PRs**: a PR based on another PR's branch shows the whole stack, and warns when a lower layer changed and a layer needs a rebase.
- **Sign in with GitHub**: everyone acts on GitHub as themselves, and only sees repositories they can read on GitHub.
- **Media from CI**: CI uploads screenshots and recordings with an API token, tied to the commit they were made for and grouped per run. Before/after image comparisons are shown with a slider. Videos can be transcribed: captions, a clickable transcript, and search over what was said.
- **Agent-friendly**: an MCP server at `/mcp` gives agents a PR's full context in walkthrough order (with hunk IDs, review state, failing checks and video transcripts), plus comments, reviews, metadata and suggestions, and lets them propose walkthroughs for the author to accept. `lens pr context <id>` prints the same context. See [Agents](#agents).

Status: trial-ready prototype. See [docs/trial-goals.md](docs/trial-goals.md) for what the trial covers.

## Self-hosting

A single image contains the server, the web app, the `lens` CLI, git and ffmpeg. [`deploy/compose.yml`](deploy/compose.yml) runs it with MinIO, plus an optional Litestream sidecar for continuous SQLite backups:

```sh
cp deploy/.env.example deploy/.env       # set LENS_PUBLIC_URL and LENS_S3_SECRET_KEY
docker compose -f deploy/compose.yml --env-file deploy/.env up -d --build
# then open $LENS_PUBLIC_URL/setup?token=$LENS_SETUP_TOKEN to create the GitHub App
```

[docs/self-hosting.md](docs/self-hosting.md) covers the reverse proxy (Caddy with automatic TLS), webhooks, upgrades, backups and restore, and troubleshooting. `GET /healthz` (liveness) and `GET /readyz` (database, git and storage checks; 503 when a required check fails) need no authentication. `lens-server backup <path>` writes a consistent snapshot of the database while Lens runs.

## Layout

```
server/   Go API server (SQLite, git mirror, diff engine, media pipeline, GitHub sync)
web/      TanStack Router + Query + Virtual SPA (Vite, React)
cli/      Go CLI (`lens`)
```

## Requirements

Go 1.26+, Bun, `git`, `ffmpeg`/`ffprobe`, and an S3-compatible store (MinIO, Garage, SeaweedFS, R2, S3). Small setups can keep media on the local disk instead (`LENS_STORAGE_DIR`).

## Running locally

```sh
docker compose -p lens up -d            # MinIO on :9000 (console :9001)
(cd web && bun install && bun run build)
go build -o bin/lens-server ./server/cmd/lens
go build -o bin/lens ./cli/cmd/lens

LENS_S3_ENDPOINT=127.0.0.1:9000 LENS_S3_ACCESS_KEY=lens LENS_S3_SECRET_KEY=lens-dev-secret \
  ./bin/lens-server
# open http://127.0.0.1:7420
```

For frontend development, run `bun run dev` in `web/` (it proxies `/api` and `/media` to the server).

### Signing in

Lens has three modes:

- **GitHub sign-in (team use).** Each person signs in with GitHub, and Lens acts on GitHub as them, with their permissions. Create a GitHub App (recommended) or an OAuth App with the callback URL `$LENS_PUBLIC_URL/auth/callback`, then set `LENS_GITHUB_CLIENT_ID`, `LENS_GITHUB_CLIENT_SECRET` and a random `LENS_SECRET` (32+ characters; it encrypts stored GitHub tokens). Background work (fetching, webhooks, importing PRs) uses the App's installation tokens (`LENS_GITHUB_APP_ID` plus `LENS_GITHUB_APP_PRIVATE_KEY_FILE`) or a service account's `LENS_GITHUB_BOT_TOKEN`.
- **Single-user dev mode.** Without a client ID, Lens uses `GITHUB_TOKEN` (or `gh auth token`) for everything and needs no sign-in. Only on a loopback address: on any other address, an unconfigured Lens serves nothing but `/setup` and the health checks.
- **Local only.** No GitHub at all; review local repositories.

The CLI signs in with `lens auth login`, which opens the browser and receives a Lens API token on a one-shot loopback port. CI uses a token created under **Settings → API tokens** (`LENS_TOKEN=lens_…`).

The easiest way to create the App is **`/setup`**: while sign-in isn't configured, it registers a correctly configured GitHub App through GitHub's [manifest flow](https://docs.github.com/en/apps/sharing-github-apps/registering-a-github-app-from-a-manifest) (on github.com or GitHub Enterprise) and shows the values for your `.env`. It answers only loopback clients, or requests carrying `?token=$LENS_SETUP_TOKEN`. See [docs/self-hosting.md](docs/self-hosting.md#3-create-the-github-app).

GitHub App permissions: Pull requests (read/write), Contents (read/write, to apply suggestions and update branches), Issues (read, for conversation-comment webhooks), Checks (read), Commit statuses (read), Metadata (read), Members (read, for team reviewers). Subscribe the App's webhook to Push, Pull request, Pull request review, Pull request review comment, Pull request review thread, Issue comment, Check run and Status.

### Configuration

| Variable | Default | Purpose |
|---|---|---|
| `LENS_ADDR` | `127.0.0.1:7420` | Listen address |
| `LENS_DATA_DIR` | `./data` | SQLite DB, git mirrors, scratch space |
| `LENS_PUBLIC_URL` | `http://$LENS_ADDR` | Links written into GitHub PR bodies |
| `LENS_WEB_DIR` | `./web/dist` | Built frontend |
| `LENS_SECRET` | – | Required with sign-in; encrypts stored GitHub tokens |
| `LENS_GITHUB_CLIENT_ID` / `_CLIENT_SECRET` | – | Enables GitHub sign-in |
| `LENS_GITHUB_APP_ID` / `_APP_PRIVATE_KEY_FILE` | – | GitHub App for background work (`LENS_GITHUB_APP_PRIVATE_KEY` takes the PEM inline instead of a file) |
| `LENS_GITHUB_BOT_TOKEN` | – | Alternative to the App for background work |
| `LENS_GITHUB_WEB_URL` | `https://github.com` | GitHub Enterprise web URL (OAuth endpoints) |
| `GITHUB_TOKEN` | `gh auth token` | Dev mode only; without it Lens runs local-only |
| `LENS_GITHUB_API_URL` | github.com | GitHub Enterprise (or the fake below) REST base URL |
| `LENS_WEBHOOK_SECRET` | – | Enables `POST /webhooks/github` (subscribe to push, pull_request, reviews, comments, check_run, status) |
| `LENS_S3_ENDPOINT` / `_ACCESS_KEY` / `_SECRET_KEY` / `_BUCKET` / `_REGION` / `_SSL` | – / – / – / `lens` / `us-east-1` / `false` | Media storage |
| `LENS_STORAGE_DIR` | – | Store media on the local filesystem instead of S3 (used when `LENS_S3_ENDPOINT` is unset) |
| `LENS_SETUP_TOKEN` | – | Unlocks `/setup` (GitHub App creation) for non-loopback clients while sign-in is unconfigured |
| `LENS_LOG_FORMAT` / `LENS_LOG_LEVEL` | `text` / `info` | `json` for structured logs; level `debug`, `info`, `warn` or `error` |
| `LENS_TRANSCRIBE_CMD` | – | Speech-to-text command for video transcripts, e.g. `whisper-cli -m model.bin -ovtt -of {out} {in}` ([details](docs/ci-media.md#transcripts)) |

## Using it

```sh
lens repo add owner/repo                 # or a GitHub URL or a local path
git push -u origin my-branch
lens pr create                           # opens the PR in Lens and on GitHub
lens media add 12 demo.mp4 -title "Walkthrough"
lens media add -repo app -github-pr 34 -commit $SHA -group "playwright run 7" video.webm   # from CI
lens diagram add 12 flow.json            # {"title": "...", "steps": [{"title", "caption", "source" (Mermaid), "filePath", "line"}]}
lens pr context 12 > context.md          # for agents
lens pr comment 12 -file a.go -line 3 -body "…" -pending   # add to your review
lens pr review 12 -approve | -request-changes -body "…"
lens pr status 12                        # reviews, checks, blockers
lens pr merge 12 -method squash
lens pr propose-walkthrough 12 order.json   # suggest a reading order; the author accepts or dismisses it
lens mcp                                 # MCP URL and client config for agents
```

### Trying the GitHub flow without GitHub

`lens-fakegh` is an in-memory fake of the GitHub API that Lens uses (PRs, reviews, threads, checks, merge):

```sh
go build -o bin/lens-fakegh ./server/cmd/lens-fakegh
./bin/lens-fakegh -head <sha> -annotate path/to/file.go:24 &
GITHUB_TOKEN=fake LENS_GITHUB_API_URL=http://127.0.0.1:7421/api/v3 ./bin/lens-server
# or, to exercise sign-in (the fake's consent screen auto-approves):
LENS_SECRET=$(openssl rand -hex 32) LENS_GITHUB_CLIENT_ID=x LENS_GITHUB_CLIENT_SECRET=x \
  LENS_GITHUB_WEB_URL=http://127.0.0.1:7421 LENS_GITHUB_API_URL=http://127.0.0.1:7421/api/v3 \
  LENS_GITHUB_BOT_TOKEN=bot ./bin/lens-server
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

CI uploads with an API token, by Lens PR id or by repository plus branch or GitHub PR number, using `curl` or `lens media add`. See [docs/ci-media.md](docs/ci-media.md) for the API, GitHub Actions examples (Playwright videos and screenshots), before/after comparisons, and transcription setup.

## Agents

Lens serves an [MCP](https://modelcontextprotocol.io) server over Streamable HTTP at `$LENS_PUBLIC_URL/mcp`. It authenticates exactly like the REST API: send a Lens API token as `Authorization: Bearer lens_…`. The agent acts as the token's owner, with that person's GitHub permissions, so it only sees repos they can read and needs write access for the same actions they would.

```sh
lens mcp        # prints the URL and a config snippet with your token
```

```json
{
  "mcpServers": {
    "lens": {
      "type": "http",
      "url": "https://lens.example.com/mcp",
      "headers": { "Authorization": "Bearer lens_…" }
    }
  }
}
```

Most clients (Claude Code's `.mcp.json`, Cursor, VS Code) accept this shape; in Claude Code you can also run `claude mcp add --transport http lens <url> --header "Authorization: Bearer lens_…"`. Create a dedicated token for each agent under **Settings → API tokens**, so you can revoke it on its own.

Tools:

| Tool | What it does |
|---|---|
| `list_prs(state, repo)` | PRs you can read, with their Lens IDs |
| `get_pr_context(pr, since?, include_generated?)` | The markdown context (same as `lens pr context`). Each hunk is fenced as ` ```diff id=<hunk id>` |
| `get_diff_hunks(pr, ids)` | Full hunks with old/new line numbers, for line comments |
| `list_comments(pr)`, `add_comment(pr, body, file?, line?, side?, reply_to?, pending?)` | Read and write comments, replies and pending review comments |
| `submit_review(pr, event, body)` | Approve, request changes or comment, posting pending comments as one GitHub review |
| `get_status(pr)` | Reviews, checks, auto-merge, blockers |
| `propose_walkthrough(pr, sections, rationale?)` | Suggest a reading order (see below) |
| `add_diagram(pr, title, steps)`, `set_chapters(media_id, chapters)` | Media, as in the UI (write access) |
| `create_pr(repo, title, body, base, head, publish, draft, reviewers?, assignees?, labels?)` | Open a PR from a pushed branch |
| `update_pr_meta(pr, add_reviewers?, remove_reviewers?, add_assignees?, remove_assignees?, labels?, draft?, base?)` | Reviewers, assignees, labels, draft and base branch, on GitHub (write access) |
| `apply_suggestions(pr, items, message?)` | Commit ```` ```suggestion ```` blocks from comments as one commit (write access) |

### Walkthrough proposals

An agent's walkthrough never overwrites the author's. `propose_walkthrough` (or `lens pr propose-walkthrough <id> file.json`, or `POST /api/prs/{id}/walkthrough/proposals`) stores a proposal with its author, rationale and time:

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
- **Transcripts:** when `LENS_TRANSCRIBE_CMD` is set, the processor extracts 16 kHz mono audio after transcoding, runs the command, and parses the VTT, SRT or whisper JSON it writes into timed segments. The segments are indexed with SQLite FTS5 and served as a WebVTT caption track.
- **Reviews:** comments marked pending stay private until the reviewer submits a verdict. They are then posted as one GitHub review; any GitHub can't place on its diff are posted separately with a link. Replies use GitHub's reply endpoint, and resolving a thread calls GitHub's GraphQL `resolveReviewThread`. Checks are cached for 20 seconds and refreshed by `check_run`/`status` webhooks.
- **GitHub:** Lens writes a managed block (summary, walkthrough outline, video preview, link back) into the PR body. Anything written outside that block is preserved. Comments are mirrored to GitHub as line comments when GitHub can place them; otherwise they're posted as conversation comments linking to the exact spot in Lens. Webhooks and "Pull from GitHub" import comments made on github.com.

## Known gaps (PoC)

- No reviewer requests, labels or assignees yet.
- Comments edited on github.com aren't re-synced; only new ones are imported.
- No auto-merge or merge queue.
- The media worker uses an in-process queue backed by SQLite rows, not a general job system.
- No HLS adaptive streaming yet. MP4 with faststart covers typical recording lengths.
