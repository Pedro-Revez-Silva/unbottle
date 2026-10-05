# Self-hosting Lens

This guide takes you from an empty server to Lens running behind HTTPS, signed in with GitHub and receiving webhooks. It uses the Docker image and [`deploy/compose.yml`](../deploy/compose.yml), which run:

- **lens**: the server, web app and `lens` CLI, with git and ffmpeg. It listens on port 7420 and keeps its database, git mirrors and scratch space in the `/data` volume. It runs as UID 10001 under `tini`.
- **minio**: S3-compatible storage for media. Lens creates the bucket on first start.
- **litestream** (optional, `--profile backup`): continuously replicates `/data/lens.db` to S3.

All settings are environment variables, listed in the [README's configuration table](../README.md#configuration) and in [`deploy/.env.example`](../deploy/.env.example).

## 1. Requirements

- A Linux host with Docker Engine and the Compose plugin (v2.23+, for inline `configs`). 2 CPUs and 2 GB of RAM are enough for a team; video transcoding is what uses CPU.
- A DNS name for Lens (for example `lens.example.com`) pointing at the host, with ports 80 and 443 open for the reverse proxy.
- A GitHub account that can create Apps on your organization (organization owner or GitHub App manager). GitHub Enterprise Server works too.

## 2. Configure and start

```sh
git clone <lens repository> lens && cd lens
cp deploy/.env.example deploy/.env
chmod 600 deploy/.env
```

Edit `deploy/.env`:

- `LENS_PUBLIC_URL=https://lens.example.com` (the URL people will use).
- `LENS_S3_SECRET_KEY=$(openssl rand -hex 24)`. It is also MinIO's root password.
- `LENS_SETUP_TOKEN=$(openssl rand -hex 16)`, so you can reach `/setup` through the proxy in step 3.

Leave the GitHub settings empty for now. Build and start:

```sh
docker compose -f deploy/compose.yml --env-file deploy/.env up -d --build
curl -s http://127.0.0.1:7420/readyz
```

`/readyz` should report `"status":"ok"`. Until GitHub sign-in is configured, Lens serves only `/setup`, `/healthz` and `/readyz`; everything else returns 503.

Run the commands in this guide from the repository root. Defining a shell alias saves typing:

```sh
alias lensc='docker compose -f deploy/compose.yml --env-file deploy/.env'
```

### Reverse proxy with Caddy (automatic TLS)

Compose publishes Lens on `127.0.0.1:7420` only. Put a TLS-terminating proxy in front of it. With [Caddy](https://caddyserver.com) installed on the host, `/etc/caddy/Caddyfile`:

```caddyfile
lens.example.com {
	encode zstd gzip
	reverse_proxy 127.0.0.1:7420 {
		# Server-sent events (/api/events) must not be buffered.
		flush_interval -1
	}
	request_body {
		# Video uploads; raise if your recordings are larger.
		max_size 2GB
	}
}
```

Then run `sudo systemctl reload caddy`. Caddy obtains and renews a Let's Encrypt certificate automatically. If you use another proxy, disable response buffering for `/api/events`, allow large request bodies on `/api/prs/*/media`, and pass the `Host` header through. Lens accepts an incoming `X-Request-Id` and echoes it, so proxy and Lens logs can be correlated.

Lens sets the `Secure` flag on cookies when `LENS_PUBLIC_URL` starts with `https://`, so always reach it through the proxy once it is set up.

## 3. Create the GitHub App

Open `https://lens.example.com/setup?token=<LENS_SETUP_TOKEN>`. From the host itself, `http://127.0.0.1:7420/setup` works without the token, for example over `ssh -L 7420:127.0.0.1:7420 host`.

1. Enter your organization (or leave it empty for a personal account) and an App name, then click **Continue** and **Create the App on GitHub**.
2. GitHub shows the App's settings: permissions, webhook URL `$LENS_PUBLIC_URL/webhooks/github` and callback URL `$LENS_PUBLIC_URL/auth/callback`. Confirm with **Create GitHub App**.
3. GitHub returns you to `/setup/callback`. Lens exchanges the one-time code for the App's credentials and shows them **once**. Lens does not store them, and they never appear in its logs.
4. Save the private key as `deploy/secrets/github-app.pem`. The container user must be able to read it:
   ```sh
   sudo chown 10001 deploy/secrets/github-app.pem && sudo chmod 400 deploy/secrets/github-app.pem
   ```
5. Copy the displayed lines (`LENS_GITHUB_APP_ID`, `LENS_GITHUB_CLIENT_ID`, `LENS_GITHUB_CLIENT_SECRET`, `LENS_WEBHOOK_SECRET`, `LENS_GITHUB_APP_PRIVATE_KEY_FILE`, `LENS_SECRET`) into `deploy/.env`, and remove `LENS_SETUP_TOKEN`.
6. Click **Install the App** and choose the repositories Lens should work with.
7. Apply the configuration: `lensc up -d`. Once sign-in is configured, `/setup` is no longer served.

Open `https://lens.example.com`, sign in with GitHub, and add a repository (**Add repo** or `lens repo add owner/repo`).

The setup flow must be completed within an hour of starting it (GitHub's limit), in the same browser.

**GitHub Enterprise Server:** set `LENS_GITHUB_WEB_URL=https://github.example.com` and `LENS_GITHUB_API_URL=https://github.example.com/api/v3` before opening `/setup`. The App is then created on your Enterprise instance, and the displayed configuration includes both URLs.

**Doing it by hand:** create an App in GitHub's settings with the permissions and events listed in the [README](../README.md#signing-in), the callback URL `$LENS_PUBLIC_URL/auth/callback`, the webhook URL `$LENS_PUBLIC_URL/webhooks/github` and a random webhook secret. Then generate a client secret and a private key.

## 4. Webhooks

Webhooks keep Lens in sync with activity on github.com: pushes, reviews, comments, check runs and statuses. The App created by `/setup` already sends them to `$LENS_PUBLIC_URL/webhooks/github`, signed with `LENS_WEBHOOK_SECRET`. Lens rejects deliveries with a bad signature (401), and the endpoint answers 503 when `LENS_WEBHOOK_SECRET` is unset.

To check that they arrive, open the App's settings on GitHub, go to **Advanced → Recent Deliveries**, and look for `200` responses. Lens logs each delivery as an `http` line with path `/webhooks/github`. GitHub must be able to reach `LENS_PUBLIC_URL`; for a Lens instance that is reachable only privately, use a webhook relay or keep using **Pull from GitHub** in the UI.

## 5. Backups and restore

Lens's state is the SQLite database (`/data/lens.db`) and the media objects. Git mirrors under `/data/mirrors` are re-fetched from GitHub when missing, and `/data/work` is scratch space.

### Snapshots with `lens-server backup`

`lens-server backup <path>` writes a consistent copy of the database with SQLite's `VACUUM INTO` while Lens keeps running. It checks the copy's integrity and refuses to overwrite an existing file:

```sh
lensc exec lens lens-server backup /data/backup-$(date +%F).db
docker cp "$(lensc ps -q lens)":/data/backup-$(date +%F).db ./
lensc exec lens rm /data/backup-$(date +%F).db
```

Run it from cron for nightly snapshots and keep copies off the host.

### Continuous replication with Litestream

```sh
lensc --profile backup up -d
```

Litestream replicates every change within about a second, by default to `s3://lens/litestream/lens.db` in the bundled MinIO. That protects against a corrupted or deleted database, but not against losing the host. For disaster recovery, point `LITESTREAM_REPLICA_URL`, `LITESTREAM_ENDPOINT` and the `LITESTREAM_*` credentials at storage elsewhere (another provider, region or machine). The config is inline in `compose.yml`: snapshots every 6 hours, kept for 7 days, allowing point-in-time restores within that window.

### Restoring

Stop Lens, move the damaged database aside, and restore into the data volume:

```sh
lensc stop lens litestream
lensc run --rm --no-deps --entrypoint sh lens -c \
  'mkdir -p /data/old && mv /data/lens.db* /data/old/ 2>/dev/null; true'
# From Litestream (add -timestamp 2026-10-05T12:00:00Z for a point in time):
lensc --profile backup run --rm --no-deps litestream \
  restore -config /etc/litestream.yml /data/lens.db
# Or from a snapshot file:
#   docker cp backup.db "$(lensc ps -aq lens)":/data/lens.db
lensc --profile backup up -d
```

After a restore, check `/readyz` and sign in. If you restored to an older point, PRs and comments made since then are re-imported from GitHub by webhooks and **Pull from GitHub**; Lens-only data (walkthroughs, chapters) from after that point is lost. Clear Litestream's local state when you replace the database (`rm -rf /data/.lens.db-litestream` while it is stopped), so replication starts afresh.

### Media

Back up the media bucket with your storage provider's tools: versioning or replication on S3, or `mc mirror` for MinIO, for example:

```sh
lensc exec minio mc mirror --overwrite local/lens /backup/lens-media
```

With `LENS_STORAGE_DIR`, back up that directory. Media keys are written once and never changed, so incremental copies work well.

## Data retention

Product decision: **media is kept forever by default.** Deleting a media item in Lens removes it from the PR, but the stored objects stay in the bucket, and recordings remain available for old PRs. Nothing in Lens deletes data on a schedule. The knobs are outside Lens:

- **Media:** add a lifecycle rule to the bucket (S3/MinIO `mc ilm rule add --expire-days N local/lens`) if you want recordings to expire. Expired media shows as unavailable in the PR.
- **Database backups:** Litestream's `snapshot.retention` in `deploy/compose.yml` (7 days by default). Prune your own `lens-server backup` snapshots as you see fit.
- **Git mirrors and scratch:** `/data/mirrors` grows with the repositories you add. It can be deleted while Lens is stopped; Lens re-fetches mirrors as it needs them. Leftover `/data/work/media-*` directories are removed on start.
- **Sessions and sign-in state** expire on their own (30 days for sessions).

## 6. Upgrading

```sh
git pull
lensc build lens
lensc up -d
```

Take a `lens-server backup` first. Database migrations run automatically on start and are append-only; downgrading after a migration needs a restore from the backup. Shutdown is graceful: in-flight requests get 5 seconds to finish, and video jobs interrupted by the restart stay queued and are redone on start, so nothing is left half-written. Compose allows 30 seconds (`stop_grace_period`).

## 7. Operations

- **Health:** `GET /healthz` is liveness: it returns 200 whenever the process serves HTTP and touches nothing else. `GET /readyz` returns per-check JSON for the database, git, storage (when configured) and ffmpeg (informational), and returns 503 when a required check fails. Both need no authentication. The image's `HEALTHCHECK` runs `lens-server healthcheck`.
- **Logs:** compose sets `LENS_LOG_FORMAT=json`. Every request gets a `request_id` (also returned as `X-Request-Id`), which appears on the access line and on any error logged during the request. Only paths are logged, never query strings, headers, cookies or tokens, and anything that looks like a GitHub or Lens token is redacted from messages. `LENS_LOG_LEVEL=debug` adds detail.
- **CLI in the container:** the image includes `lens`, for example `docker run --rm lens:latest lens pr list` with `LENS_URL` and `LENS_TOKEN` set.

## 8. Troubleshooting

| Symptom | Cause and fix |
|---|---|
| Every page says "Lens is not configured yet" | GitHub sign-in isn't set. Finish [step 3](#3-create-the-github-app), then `lensc up -d`. |
| `/setup` returns 403 | You're not on loopback; add `?token=<LENS_SETUP_TOKEN>`, and check the variable is set in `deploy/.env`. |
| `/setup` returns 404 | Sign-in is already configured, so setup is disabled. To start over, clear the `LENS_GITHUB_*` values. |
| "This setup link is invalid or has expired" | The callback opened in another browser, more than an hour passed, or Lens restarted mid-flow. Start again at `/setup`. |
| GitHub says the redirect URL or callback doesn't match | `LENS_PUBLIC_URL` differs from the URL in your browser. Fix it, restart, and run `/setup` again (or edit the App's URLs on GitHub). |
| Sign-in loops back to the sign-in page | The cookie is `Secure` but you're browsing over `http://`, or the proxy changes the host. Use the `https://` URL in `LENS_PUBLIC_URL`. |
| `/readyz` shows `storage: fail` | MinIO/S3 is unreachable or the credentials are wrong. Check `lensc logs minio` and the `LENS_S3_*` values. Lens retries for about 30 seconds on start, then runs with media disabled until it is restarted. |
| `/readyz` shows `database: fail` | The `/data` volume is full or not writable by UID 10001: `lensc exec lens df -h /data`. |
| Videos stay "Processing" | Check `lensc logs lens` for `media processing failed`. ffmpeg must be present (`/readyz` reports it). Jobs resume after a restart. |
| Webhook deliveries fail with 401 | `LENS_WEBHOOK_SECRET` differs from the App's webhook secret. Set the same value in both. |
| Webhook deliveries fail with 503 | `LENS_WEBHOOK_SECRET` is unset, so the endpoint is off. |
| Private repositories don't fetch | The App isn't installed on that repository, or the private key isn't readable: check the `GitHub App installation token` warnings in the logs. |
| Live updates don't arrive | The proxy is buffering `/api/events`. Use `flush_interval -1` (Caddy) or `proxy_buffering off` (nginx). |
| Litestream says `permission denied` | Its user (10001) must be able to read `/data`. The bundled compose config already handles this. |
| A file under `deploy/secrets` is unreadable in the container | `chown 10001` the file, as in step 3. |
