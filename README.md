# Lens

A PR review platform that sits on top of GitHub. Developers push to GitHub as usual, then open and review PRs in Lens. Lens creates the GitHub PR, keeps comments in sync, and adds what GitHub lacks:

- **Walkthroughs**: code is read in a logical order (sections of hunks), not alphabetically. Every changed hunk must appear somewhere, so nothing can hide.
- **Video and animated diagrams**: video chapters and diagram steps link to code, so the diff follows along as they play.
- **Big diffs**: Lens computes diffs itself from a git mirror. Nothing is truncated, and the virtualized viewer stays smooth at 100k+ lines.
- **Review across force-pushes**: every head is pinned, so you can view "changes since your last review" even after history rewrites.
- **Review and merge**: approve or request changes with batched pending comments, threaded replies, and resolution synced with GitHub. CI checks show in the header, and failing-check annotations appear on the exact diff lines. Merges pin the head you reviewed.
- **Agent-friendly**: one call returns a PR's full context in walkthrough order, including review state and failing checks (`lens pr context <id>`).

Status: proof of concept.

## Layout

```
server/   Go API server (SQLite, git mirror, diff engine, media pipeline, GitHub sync)
web/      TanStack Router + Query + Virtual SPA (Vite, React)
cli/      Go CLI (`lens`)
```

## Requirements

Go 1.26+, Bun, `git`, `ffmpeg`/`ffprobe`, and an S3-compatible store (MinIO, Garage, SeaweedFS, R2, S3).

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
- **Single-user dev mode.** Without a client ID, Lens uses `GITHUB_TOKEN` (or `gh auth token`) for everything and needs no sign-in. It refuses to listen on a non-loopback address.
- **Local only.** No GitHub at all; review local repositories.

The CLI signs in with `lens auth login`, which opens the browser and receives a Lens API token on a one-shot loopback port. CI uses a token created under **Settings → API tokens** (`LENS_TOKEN=lens_…`).

GitHub App permissions: Pull requests (read/write), Contents (read/write, to apply suggestions and update branches), Checks (read), Commit statuses (read), Metadata (read), Members (read, for team reviewers). Subscribe the App's webhook to Push, Pull request, Pull request review, Pull request review comment, Pull request review thread, Issue comment, Check run and Status.

### Configuration

| Variable | Default | Purpose |
|---|---|---|
| `LENS_ADDR` | `127.0.0.1:7420` | Listen address |
| `LENS_DATA_DIR` | `./data` | SQLite DB, git mirrors, scratch space |
| `LENS_PUBLIC_URL` | `http://$LENS_ADDR` | Links written into GitHub PR bodies |
| `LENS_WEB_DIR` | `./web/dist` | Built frontend |
| `LENS_SECRET` | – | Required with sign-in; encrypts stored GitHub tokens |
| `LENS_GITHUB_CLIENT_ID` / `_CLIENT_SECRET` | – | Enables GitHub sign-in |
| `LENS_GITHUB_APP_ID` / `_APP_PRIVATE_KEY_FILE` | – | GitHub App for background work |
| `LENS_GITHUB_BOT_TOKEN` | – | Alternative to the App for background work |
| `LENS_GITHUB_WEB_URL` | `https://github.com` | GitHub Enterprise web URL (OAuth endpoints) |
| `GITHUB_TOKEN` | `gh auth token` | Dev mode only; without it Lens runs local-only |
| `LENS_GITHUB_API_URL` | github.com | GitHub Enterprise (or the fake below) REST base URL |
| `LENS_WEBHOOK_SECRET` | – | Enables `POST /webhooks/github` (subscribe to push, pull_request, reviews, comments, check_run, status) |
| `LENS_S3_ENDPOINT` / `_ACCESS_KEY` / `_SECRET_KEY` / `_BUCKET` / `_REGION` / `_SSL` | – / – / – / `lens` / `us-east-1` / `false` | Media storage |

## Using it

```sh
lens repo add owner/repo                 # or a GitHub URL or a local path
git push -u origin my-branch
lens pr create                           # opens the PR in Lens and on GitHub
lens media add 12 demo.mp4 -title "Walkthrough"
lens diagram add 12 flow.json            # {"title": "...", "steps": [{"title", "caption", "source" (Mermaid), "filePath", "line"}]}
lens pr context 12 > context.md          # for agents
lens pr comment 12 -file a.go -line 3 -body "…" -pending   # add to your review
lens pr review 12 -approve | -request-changes -body "…"
lens pr status 12                        # reviews, checks, blockers
lens pr merge 12 -method squash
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

## How it works

- **Diffs:** `git diff --find-renames` runs against a bare mirror and is parsed in a streaming pass (about 16 ms for 100k lines). Results are cached by commit pair. The client loads a manifest first and fetches hunk bodies lazily for whatever is on screen.
- **Hunk IDs** are content hashes (file + changed lines), so viewed state and walkthrough assignments survive pushes that leave a hunk unchanged. When a push rewrites an assigned hunk, the file's new hunks take its place in the same section.
- **Media:** uploads stream straight to S3. Videos are transcoded to H.264 MP4 with a poster frame and GIF preview, and are served through the API with Range support. HTML is served with a CSP sandbox and rendered in a sandboxed iframe. Media is flagged stale when the files it references change.
- **Reviews:** comments marked pending stay private until the reviewer submits a verdict. They are then posted as one GitHub review; any GitHub can't place on its diff are posted separately with a link. Replies use GitHub's reply endpoint, and resolving a thread calls GitHub's GraphQL `resolveReviewThread`. Checks are cached for 20 seconds and refreshed by `check_run`/`status` webhooks.
- **GitHub:** Lens writes a managed block (summary, walkthrough outline, video preview, link back) into the PR body. Anything written outside that block is preserved. Comments are mirrored to GitHub as line comments when GitHub can place them; otherwise they're posted as conversation comments linking to the exact spot in Lens. Webhooks and "Pull from GitHub" import comments made on github.com.

## Known gaps (PoC)

- No reviewer requests, labels or assignees yet.
- Comments edited on github.com aren't re-synced; only new ones are imported.
- No auto-merge or merge queue.
- The media worker uses an in-process queue backed by SQLite rows, not a general job system.
- No HLS adaptive streaming yet. MP4 with faststart covers typical recording lengths.
