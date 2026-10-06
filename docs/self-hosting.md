# Self-hosting Unbottle

This guide takes you from an empty server to Unbottle running behind HTTPS, signed in with GitHub and receiving webhooks. It uses the Docker image and [`deploy/compose.yml`](../deploy/compose.yml), which run:

- **unbottle**: the server, web app and `unbottle` CLI, with git and ffmpeg. It listens on port 7420 and keeps its database, git mirrors and scratch space in the `/data` volume. It runs as UID 10001 under `tini`.
- **minio**: S3-compatible storage for media. Unbottle creates the bucket on first start.
- **litestream** (optional, `--profile backup`): continuously replicates `/data/unbottle.db` to S3.

All settings are environment variables, listed in the [README's configuration table](../README.md#configuration) and in [`deploy/.env.example`](../deploy/.env.example).

## 1. Requirements

- A Linux host with Docker Engine and the Compose plugin (v2.23+, for inline `configs`). 2 CPUs and 2 GB of RAM are enough for a team; video transcoding is what uses CPU.
- A DNS name for Unbottle (for example `unbottle.example.com`) pointing at the host, with ports 80 and 443 open for the reverse proxy.
- A GitHub account that can create Apps on your organization (organization owner or GitHub App manager). GitHub Enterprise Server works too.

## 2. Configure and start

```sh
git clone <unbottle repository> unbottle && cd unbottle
cp deploy/.env.example deploy/.env
chmod 600 deploy/.env
```

Edit `deploy/.env`:

- `UNBOTTLE_PUBLIC_URL=https://unbottle.example.com` (the URL people will use).
- `UNBOTTLE_S3_SECRET_KEY=$(openssl rand -hex 24)`. It is also MinIO's root password.
- `UNBOTTLE_SETUP_TOKEN=$(openssl rand -hex 16)`, so you can reach `/setup` through the proxy in step 3.

Leave the GitHub settings empty for now. Build and start:

```sh
docker compose -f deploy/compose.yml --env-file deploy/.env up -d --build
curl -s http://127.0.0.1:7420/readyz
```

`/readyz` should report `"status":"ok"`. Until GitHub sign-in is configured, Unbottle serves only `/setup`, `/healthz` and `/readyz`; everything else returns 503.

Run the commands in this guide from the repository root. Defining a shell alias saves typing:

```sh
alias ubc='docker compose -f deploy/compose.yml --env-file deploy/.env'
```

### Reverse proxy with Caddy (automatic TLS)

Compose publishes Unbottle on `127.0.0.1:7420` only. Put a TLS-terminating proxy in front of it. With [Caddy](https://caddyserver.com) installed on the host, `/etc/caddy/Caddyfile`:

```caddyfile
unbottle.example.com {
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

Then run `sudo systemctl reload caddy`. Caddy obtains and renews a Let's Encrypt certificate automatically. If you use another proxy, disable response buffering for `/api/events`, allow large request bodies on `/api/prs/*/media`, and pass the `Host` header through. Unbottle accepts an incoming `X-Request-Id` and echoes it, so proxy and Unbottle logs can be correlated.

Unbottle sets the `Secure` flag on cookies when `UNBOTTLE_PUBLIC_URL` starts with `https://`, so always reach it through the proxy once it is set up.

## 3. Create the GitHub App

Open `https://unbottle.example.com/setup?token=<UNBOTTLE_SETUP_TOKEN>`. From the host itself, `http://127.0.0.1:7420/setup` works without the token, for example over `ssh -L 7420:127.0.0.1:7420 host`.

1. Enter your organization (or leave it empty for a personal account) and an App name, then click **Continue** and **Create the App on GitHub**.
2. GitHub shows the App's settings: permissions, webhook URL `$UNBOTTLE_PUBLIC_URL/webhooks/github` and callback URL `$UNBOTTLE_PUBLIC_URL/auth/callback`. Confirm with **Create GitHub App**.
3. GitHub returns you to `/setup/callback`. Unbottle exchanges the one-time code for the App's credentials and shows them **once**. Unbottle does not store them, and they never appear in its logs.
4. Save the private key as `deploy/secrets/github-app.pem`. The container user must be able to read it:
   ```sh
   sudo chown 10001 deploy/secrets/github-app.pem && sudo chmod 400 deploy/secrets/github-app.pem
   ```
5. Copy the displayed lines (`UNBOTTLE_GITHUB_APP_ID`, `UNBOTTLE_GITHUB_CLIENT_ID`, `UNBOTTLE_GITHUB_CLIENT_SECRET`, `UNBOTTLE_WEBHOOK_SECRET`, `UNBOTTLE_GITHUB_APP_PRIVATE_KEY_FILE`, `UNBOTTLE_SECRET`) into `deploy/.env`, and remove `UNBOTTLE_SETUP_TOKEN`.
6. Click **Install the App** and choose the repositories Unbottle should work with.
7. Apply the configuration: `ubc up -d`. Once sign-in is configured, `/setup` is no longer served.

Open `https://unbottle.example.com`, sign in with GitHub, and add a repository (**Add repo** or `unbottle repo add owner/repo`).

The setup flow must be completed within an hour of starting it (GitHub's limit), in the same browser.

**GitHub Enterprise Server:** set `UNBOTTLE_GITHUB_WEB_URL=https://github.example.com` and `UNBOTTLE_GITHUB_API_URL=https://github.example.com/api/v3` before opening `/setup`. The App is then created on your Enterprise instance, and the displayed configuration includes both URLs.

**Doing it by hand:** create an App in GitHub's settings with the permissions and events listed in the [README](../README.md#signing-in), the callback URL `$UNBOTTLE_PUBLIC_URL/auth/callback`, the webhook URL `$UNBOTTLE_PUBLIC_URL/webhooks/github` and a random webhook secret. Then generate a client secret and a private key.

## 4. Webhooks

Webhooks keep Unbottle in sync with activity on github.com: pushes, reviews, comments, check runs and statuses. The App created by `/setup` already sends them to `$UNBOTTLE_PUBLIC_URL/webhooks/github`, signed with `UNBOTTLE_WEBHOOK_SECRET`. Unbottle rejects deliveries with a bad signature (401), and the endpoint answers 503 when `UNBOTTLE_WEBHOOK_SECRET` is unset.

To check that they arrive, open the App's settings on GitHub, go to **Advanced → Recent Deliveries**, and look for `200` responses. Unbottle logs each delivery as an `http` line with path `/webhooks/github`. GitHub must be able to reach `UNBOTTLE_PUBLIC_URL`; for an Unbottle instance that is reachable only privately, use a webhook relay or keep using **Pull from GitHub** in the UI.

## 5. Backups and restore

Unbottle's state is the SQLite database (`/data/unbottle.db`) and the media objects. Git mirrors under `/data/mirrors` are re-fetched from GitHub when missing, and `/data/work` is scratch space.

### Snapshots with `unbottle-server backup`

`unbottle-server backup <path>` writes a consistent copy of the database with SQLite's `VACUUM INTO` while Unbottle keeps running. It checks the copy's integrity and refuses to overwrite an existing file:

```sh
ubc exec unbottle unbottle-server backup /data/backup-$(date +%F).db
docker cp "$(ubc ps -q unbottle)":/data/backup-$(date +%F).db ./
ubc exec unbottle rm /data/backup-$(date +%F).db
```

Run it from cron for nightly snapshots and keep copies off the host.

### Continuous replication with Litestream

```sh
ubc --profile backup up -d
```

Litestream replicates every change within about a second, by default to `s3://unbottle/litestream/unbottle.db` in the bundled MinIO. That protects against a corrupted or deleted database, but not against losing the host. For disaster recovery, point `LITESTREAM_REPLICA_URL`, `LITESTREAM_ENDPOINT` and the `LITESTREAM_*` credentials at storage elsewhere (another provider, region or machine). The config is inline in `compose.yml`: snapshots every 6 hours, kept for 7 days, allowing point-in-time restores within that window.

### Restoring

Stop Unbottle, move the damaged database aside, and restore into the data volume:

```sh
ubc stop unbottle litestream
ubc run --rm --no-deps --entrypoint sh unbottle -c \
  'mkdir -p /data/old && mv /data/unbottle.db* /data/old/ 2>/dev/null; true'
# From Litestream (add -timestamp 2026-10-05T12:00:00Z for a point in time):
ubc --profile backup run --rm --no-deps litestream \
  restore -config /etc/litestream.yml /data/unbottle.db
# Or from a snapshot file:
#   docker cp backup.db "$(ubc ps -aq unbottle)":/data/unbottle.db
ubc --profile backup up -d
```

After a restore, check `/readyz` and sign in. If you restored to an older point, PRs and comments made since then are re-imported from GitHub by webhooks and **Pull from GitHub**; Unbottle-only data (walkthroughs, chapters) from after that point is lost. Clear Litestream's local state when you replace the database (`rm -rf /data/.unbottle.db-litestream` while it is stopped), so replication starts afresh.

### Media

Back up the media bucket with your storage provider's tools: versioning or replication on S3, or `mc mirror` for MinIO, for example:

```sh
ubc exec minio mc mirror --overwrite local/unbottle /backup/unbottle-media
```

With `UNBOTTLE_STORAGE_DIR`, back up that directory. Media keys are written once and never changed, so incremental copies work well.

## Data retention

Product decision: **media is kept forever by default.** Deleting a media item in Unbottle removes it from the PR, but the stored objects stay in the bucket, and recordings remain available for old PRs. Nothing in Unbottle deletes data on a schedule. The knobs are outside Unbottle:

- **Media:** add a lifecycle rule to the bucket (S3/MinIO `mc ilm rule add --expire-days N local/unbottle`) if you want recordings to expire. Expired media shows as unavailable in the PR.
- **Database backups:** Litestream's `snapshot.retention` in `deploy/compose.yml` (7 days by default). Prune your own `unbottle-server backup` snapshots as you see fit.
- **Git mirrors and scratch:** `/data/mirrors` grows with the repositories you add. It can be deleted while Unbottle is stopped; Unbottle re-fetches mirrors as it needs them. Leftover `/data/work/media-*` directories are removed on start.
- **Sessions and sign-in state** expire on their own (30 days for sessions).

## 6. Upgrading

```sh
git pull
ubc build unbottle
ubc up -d
```

Take a `unbottle-server backup` first. Database migrations run automatically on start and are append-only; downgrading after a migration needs a restore from the backup. Shutdown is graceful: in-flight requests get 5 seconds to finish, and video jobs interrupted by the restart stay queued and are redone on start, so nothing is left half-written. Compose allows 30 seconds (`stop_grace_period`).

## 7. Operations

- **Health:** `GET /healthz` is liveness: it returns 200 whenever the process serves HTTP and touches nothing else. `GET /readyz` returns per-check JSON for the database, git, storage (when configured) and ffmpeg (informational), and returns 503 when a required check fails. Both need no authentication. The image's `HEALTHCHECK` runs `unbottle-server healthcheck`.
- **Logs:** compose sets `UNBOTTLE_LOG_FORMAT=json`. Every request gets a `request_id` (also returned as `X-Request-Id`), which appears on the access line and on any error logged during the request. Only paths are logged, never query strings, headers, cookies or tokens, and anything that looks like a GitHub or Unbottle token is redacted from messages. `UNBOTTLE_LOG_LEVEL=debug` adds detail.
- **CLI in the container:** the image includes `unbottle`, for example `docker run --rm unbottle:latest unbottle pr list` with `UNBOTTLE_URL` and `UNBOTTLE_TOKEN` set.

## 8. Troubleshooting

| Symptom | Cause and fix |
|---|---|
| Every page says "Unbottle is not configured yet" | GitHub sign-in isn't set. Finish [step 3](#3-create-the-github-app), then `ubc up -d`. |
| `/setup` returns 403 | You're not on loopback; add `?token=<UNBOTTLE_SETUP_TOKEN>`, and check the variable is set in `deploy/.env`. |
| `/setup` returns 404 | Sign-in is already configured, so setup is disabled. To start over, clear the `UNBOTTLE_GITHUB_*` values. |
| "This setup link is invalid or has expired" | The callback opened in another browser, more than an hour passed, or Unbottle restarted mid-flow. Start again at `/setup`. |
| GitHub says the redirect URL or callback doesn't match | `UNBOTTLE_PUBLIC_URL` differs from the URL in your browser. Fix it, restart, and run `/setup` again (or edit the App's URLs on GitHub). |
| Sign-in loops back to the sign-in page | The cookie is `Secure` but you're browsing over `http://`, or the proxy changes the host. Use the `https://` URL in `UNBOTTLE_PUBLIC_URL`. |
| `/readyz` shows `storage: fail` | MinIO/S3 is unreachable or the credentials are wrong. Check `ubc logs minio` and the `UNBOTTLE_S3_*` values. Unbottle retries for about 30 seconds on start, then runs with media disabled until it is restarted. |
| `/readyz` shows `database: fail` | The `/data` volume is full or not writable by UID 10001: `ubc exec unbottle df -h /data`. |
| Videos stay "Processing" | Check `ubc logs unbottle` for `media processing failed`. ffmpeg must be present (`/readyz` reports it). Jobs resume after a restart. |
| Webhook deliveries fail with 401 | `UNBOTTLE_WEBHOOK_SECRET` differs from the App's webhook secret. Set the same value in both. |
| Webhook deliveries fail with 503 | `UNBOTTLE_WEBHOOK_SECRET` is unset, so the endpoint is off. |
| Private repositories don't fetch | The App isn't installed on that repository, or the private key isn't readable: check the `GitHub App installation token` warnings in the logs. |
| Live updates don't arrive | The proxy is buffering `/api/events`. Use `flush_interval -1` (Caddy) or `proxy_buffering off` (nginx). |
| Litestream says `permission denied` | Its user (10001) must be able to read `/data`. The bundled compose config already handles this. |
| A file under `deploy/secrets` is unreadable in the container | `chown 10001` the file, as in step 3. |
