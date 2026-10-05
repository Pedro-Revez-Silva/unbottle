# Lens

A PR review platform that sits on top of GitHub. Developers push to GitHub as usual, then open and review PRs in Lens. Lens creates the GitHub PR, keeps comments in sync, and adds what GitHub lacks:

- **Walkthroughs**: code is read in a logical order (sections of hunks), not alphabetically. Every changed hunk must appear somewhere, so nothing can hide.
- **Video and animated diagrams**: video chapters and diagram steps link to code, so the diff follows along as they play.
- **Big diffs**: Lens computes diffs itself from a git mirror. Nothing is truncated, and the virtualized viewer stays smooth at 100k+ lines.
- **Review across force-pushes**: every head is pinned, so you can view "changes since your last review" even after history rewrites.
- **Agent-friendly**: one call returns a PR's full context in walkthrough order (`lens pr context <id>`).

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

### Configuration

| Variable | Default | Purpose |
|---|---|---|
| `LENS_ADDR` | `127.0.0.1:7420` | Listen address |
| `LENS_DATA_DIR` | `./data` | SQLite DB, git mirrors, scratch space |
| `LENS_PUBLIC_URL` | `http://$LENS_ADDR` | Links written into GitHub PR bodies |
| `LENS_WEB_DIR` | `./web/dist` | Built frontend |
| `GITHUB_TOKEN` | `gh auth token` | GitHub access; without it Lens runs local-only |
| `LENS_WEBHOOK_SECRET` | – | Enables `POST /webhooks/github` |
| `LENS_S3_ENDPOINT` / `_ACCESS_KEY` / `_SECRET_KEY` / `_BUCKET` / `_REGION` / `_SSL` | – / – / – / `lens` / `us-east-1` / `false` | Media storage |

## Using it

```sh
lens repo add owner/repo                 # or a GitHub URL or a local path
git push -u origin my-branch
lens pr create                           # opens the PR in Lens and on GitHub
lens media add 12 demo.mp4 -title "Walkthrough"
lens diagram add 12 flow.json            # {"title": "...", "steps": [{"title", "caption", "source" (Mermaid), "filePath", "line"}]}
lens pr context 12 > context.md          # for agents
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
- **GitHub:** Lens writes a managed block (summary, walkthrough outline, video preview, link back) into the PR body. Anything written outside that block is preserved. Comments are mirrored to GitHub as line comments when GitHub can place them; otherwise they're posted as conversation comments linking to the exact spot in Lens. Webhooks and "Pull from GitHub" import comments made on github.com.

## Known gaps (PoC)

- Auth trusts an `X-Lens-User` header; this needs GitHub OAuth sessions and a GitHub App.
- No approvals, merging or checks yet (the next GitHub-backed features to add).
- Comment replies and resolution aren't synced back to GitHub.
- The media worker uses an in-process queue backed by SQLite rows, not a general job system.
- No HLS adaptive streaming yet. MP4 with faststart covers typical recording lengths.
