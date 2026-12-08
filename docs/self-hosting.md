# Self-hosting Unbottle

This guide configures hosted Unbottle with WorkOS identity, isolated tenant
workspaces, and GitHub connections behind HTTPS. Company testing remains gated
on the security acceptance checks and a real provider pilot. See the
[authorization contract](architecture.md#identity-tenants-and-repository-authorization)
and [security configuration](security.md). It uses the Docker image and
[`deploy/compose.yml`](../deploy/compose.yml), which run:

- **unbottle**: the server, web app and `unbottle` CLI, with git and ffmpeg. It listens on port 7420 and keeps its database, git mirrors and scratch space in the `/data` volume. It runs as UID 10001 under `tini`.
- **minio**: S3-compatible storage for media. Unbottle creates the bucket on first start.
- **litestream** (optional, `--profile backup`): continuously replicates `/data/unbottle.db` to S3.

All settings are environment variables, listed in the [README's configuration table](../README.md#configuration) and in [`deploy/.env.example`](../deploy/.env.example).

## 1. Requirements

- A Linux host with Docker Engine and the Compose plugin (v2.23+, for inline `configs`). 2 CPUs and 2 GB of RAM are enough for a team; video transcoding is what uses CPU.
- A DNS name for Unbottle (for example `unbottle.example.com`) pointing at the host, with ports 80 and 443 open for the reverse proxy.
- A separate WorkOS project/environment for Unbottle, an AuthKit application and
  an organization for each tenant. Begin provider verification in staging.
- For GitHub integration, a GitHub account that can register an OAuth App for basic account-proxy mode.
  A GitHub App and organization installation are optional advanced configuration.
  Hosted repositories work without either connection; see [repository hosting](repository-hosting.md).

## 2. Configure and start

```sh
git clone <unbottle repository> unbottle && cd unbottle
cp deploy/.env.example deploy/.env
chmod 600 deploy/.env
```

Complete `deploy/.env` before starting the hosted service:

- Set `UNBOTTLE_AUTH_MODE=workos` and
  `UNBOTTLE_PUBLIC_URL=https://unbottle.example.com`.
- Set a random `UNBOTTLE_SECRET` of at least 32 characters. Keep it with the
  recovery secrets; stored provider tokens depend on it.
- Set `UNBOTTLE_WORKOS_CLIENT_ID` and either `UNBOTTLE_WORKOS_API_KEY` or its
  `_FILE` alternative. A file under `deploy/secrets` is mounted read-only at
  `/run/secrets/unbottle`; the mounted directory and files must be readable by
  service UID 10001. Keep the parent `deploy/` private to the operator. Set the
  secret directory's owner to UID/GID 10001 and mode 0700, with secret files owned
  by 10001 and mode 0400 or 0600. Host-operator ownership with mode 0600 alone
  makes a file unreadable to the container's different UID.
- Set `UNBOTTLE_WORKOS_TENANTS`, for example `company=org_YOUR_ORGANIZATION_ID`.
  Use the actual organization from this environment. Removing a binding disables
  that tenant; changing a slug's organization is not an automatic migration.
- If using GitHub, configure it in [step 3](#3-connect-github), then set its OAuth credentials.
  They are separate from WorkOS; basic mode needs no bot or installation key.
- Set a strong random `UNBOTTLE_S3_SECRET_KEY`, also used as MinIO's root password.
  Keep object storage and its console private.

In WorkOS, register the AuthKit redirect URI
`https://unbottle.example.com/auth/workos/callback` and sign-out URI
`https://unbottle.example.com/`. Invite users into the approved organization;
authentication alone grants no repository access. WorkOS applications within
one environment share users and organizations, so use a separate environment
or project to isolate this product. See [WorkOS application modeling](https://workos.com/docs/authkit/applications).

Build and start after configuration is complete:

```sh
docker compose -f deploy/compose.yml --env-file deploy/.env up -d --build
curl -s http://127.0.0.1:7420/readyz
```

`/readyz` should report `"status":"ok"`. Missing or partial WorkOS configuration
must stop startup, with no fallback to development or GitHub-only access. Public
health endpoints do not establish that an authenticated user can read a repo.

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

Native repositories serve authenticated Git smart HTTP under `/git/` by default
(`UNBOTTLE_GIT_HTTP=on`). Route that path to the same server and preserve
`Authorization`. Git uses revocable Unbottle API tokens, not browser cookies or
GitHub tokens. Proxy/tunnel body and request-duration limits may be lower than
the server's 512 MiB incoming-pack and 30-minute request limits. SSH Git is not
implemented. See [hosting, branch protection and native merges](repository-hosting.md).

`UNBOTTLE_REPO_VISIBILITY=on` lets repository administrators make hosted
repositories readable by their workspace, limited to the branches they publish
(see [repository permissions](repository-permissions.md#workspace-readable-repositories-and-published-branches)).
It is off by default; turning it off again serves every repository as private.
`UNBOTTLE_PUBLIC_REPOS=on`, with `UNBOTTLE_REPO_VISIBILITY=on`, additionally lets them
make such a repository `public`: anyone, without an account, can then read and clone its
published branches (see [repository permissions](repository-permissions.md#public-repositories)).
It is off by default. Before turning it on, put per-address rate limits in the reverse
proxy for `/api/public/` and `/public/git/` requests, as described in
[security](security.md#public-repositories).

The optional [Continuous Lab POC](continuous-lab.md) is off by default. Enable
`UNBOTTLE_CONTINUOUS_POC=1` explicitly to try it with synthetic data. Its default
object directory is inside `/data`; include it with SQLite in every consistent
backup. A custom `UNBOTTLE_CONTINUOUS_DIR` needs its own persistent mount and backup.

[Changes](changes.md) are off by default. `UNBOTTLE_CHANGES=on` turns them on;
the server checks the installed Git at startup and refuses to start if it lacks
what they need. Their objects live under `/data/mirrors/change-stores/`, inside
the normal data volume, and must be backed up with SQLite like the
repositories.

[Secret files](secret-files.md) are off by default. `UNBOTTLE_SECRET_FILES=on`
turns them on. Their encrypted contents are in SQLite; restoring them needs the
same `UNBOTTLE_SECRET`, and losing or changing it makes them unreadable.

## 3. Connect GitHub

Basic mode uses a GitHub **OAuth App**: developers authorize once, and Unbottle
acts with their own existing GitHub permissions. Register the client/callback,
set `UNBOTTLE_GITHUB_CLIENT_ID` plus the private client-secret file, and leave
App/bot settings unset. The repository browser lists the connected account's
accessible repositories; selection connects a repository to the current
workspace. Private fetches and reconciliation work without a bot. See the
[connection guide](github-connection.md) for exact staging values and approval.

### Optional GitHub App

Create a GitHub App in GitHub's settings with the permissions and events listed
in the [README](../README.md#signing-in). Use callback URI
`$UNBOTTLE_PUBLIC_URL/auth/callback` and webhook URI
`$UNBOTTLE_PUBLIC_URL/webhooks/github`. This callback links a GitHub account to
an already authenticated WorkOS user; it does not sign around WorkOS.

Generate a client secret, a webhook secret and a private key. Set
`UNBOTTLE_GITHUB_CLIENT_ID`, `UNBOTTLE_GITHUB_CLIENT_SECRET`,
`UNBOTTLE_GITHUB_APP_ID`, `UNBOTTLE_WEBHOOK_SECRET` and
`UNBOTTLE_GITHUB_APP_PRIVATE_KEY_FILE`. For a key at
`deploy/secrets/github-app.pem`, use
`/run/secrets/unbottle/github-app.pem` as the container path:

```sh
sudo chown 10001 deploy/secrets/github-app.pem
sudo chmod 400 deploy/secrets/github-app.pem
sudo chown 10001:10001 deploy/secrets
sudo chmod 700 deploy/secrets
```

Install the App only on the repositories needed for the pilot. Installation
access lets the service fetch code. GitHub-authority repositories require each
person to link their own GitHub account; native-authority repositories use explicit
Unbottle grants. Bot transport never grants access. Open Unbottle, sign in with
WorkOS, select the approved workspace and connect GitHub before adding a repo.

The older `/setup` GitHub manifest flow remains a bootstrap option on an
unconfigured setup-only instance, before any WorkOS settings are supplied. It
answers only loopback clients or a request carrying `UNBOTTLE_SETUP_TOKEN`.
It is not an alternative login in WorkOS mode. Do not clear a working hosted
identity configuration to re-enable setup.

**GitHub Enterprise Server:** set `UNBOTTLE_GITHUB_WEB_URL=https://github.example.com` and `UNBOTTLE_GITHUB_API_URL=https://github.example.com/api/v3` before opening `/setup`. The App is then created on your Enterprise instance, and the displayed configuration includes both URLs.

## 4. Webhooks

Webhooks keep Unbottle in sync with activity on github.com: pushes, reviews, comments, check runs and statuses. The App created by `/setup` already sends them to `$UNBOTTLE_PUBLIC_URL/webhooks/github`, signed with `UNBOTTLE_WEBHOOK_SECRET`. Unbottle rejects deliveries with a bad signature (401), and the endpoint answers 503 when `UNBOTTLE_WEBHOOK_SECRET` is unset.

To check that they arrive, open the App's settings on GitHub, go to **Advanced → Recent Deliveries**, and look for `200` responses. Unbottle logs each delivery as an `http` line with path `/webhooks/github`. GitHub must be able to reach `UNBOTTLE_PUBLIC_URL`; for an Unbottle instance that is reachable only privately, use a webhook relay or keep using **Pull from GitHub** in the UI.

For WorkOS revocation updates, configure
`$UNBOTTLE_PUBLIC_URL/webhooks/workos` with its own signing secret and subscribe
to `organization_membership.created`, `organization_membership.updated`,
`organization_membership.deleted`, `user.deleted`, `session.revoked` and
`organization.deleted`. Store the secret in
`UNBOTTLE_WORKOS_WEBHOOK_SECRET` or `_WEBHOOK_SECRET_FILE`. Provider
reconciliation is still required because webhooks can be missed. WorkOS requires
a publicly reachable HTTPS webhook endpoint; a private-only installation needs
polling or a suitable public ingress. [WorkOS webhook documentation](https://workos.com/docs/events/data-syncing/webhooks)

## 5. Backups and restore

Unbottle's state includes SQLite (`/data/unbottle.db`), media objects and source mirrors under `/data/mirrors`. Missing mirrors can be fetched from GitHub only while their pinned commits still exist there; hosted repositories have no upstream backup. `/data/work` is scratch space.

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

Litestream replicates every change within about a second, by default to `s3://unbottle/litestream/unbottle.db` in the bundled MinIO. That protects against a corrupted or deleted database, but not against losing the host. For disaster recovery, point `LITESTREAM_REPLICA_URL`, `LITESTREAM_ENDPOINT` and the `LITESTREAM_*` credentials at storage elsewhere (another provider, region or machine). The config lives in `deploy/litestream.yml`: snapshots every 6 hours, kept for 7 days, allowing point-in-time restores within that window.

### Restoring

Use the [encrypted backup and recovery procedure](recovery-operations.md). Full
backups preserve SQLite, pinned source mirrors, media and optional configuration.
The helper restores only into new labelled volumes; it never overwrites a working
production volume. Database-only snapshots and Litestream restores recover less.

Keep the restored copy isolated and stopped. Run
`unbottle-server prepare-recovery --confirm-restored-copy` against that copy before
starting it. This clears restored provider freshness and GitHub grants, requiring
new verification for sessions, API tokens and queued work. Review native grants
for changes after the backup point before reopening access. Normal restarts do
not need this command and keep their bounded outage leases.

After startup check allowed and revoked users, `/readyz`, known review content,
pinned source and media. The queue checks marked remote copies before repeating
creates, and reconciliation recovers available external records. GitHub cannot
recover unsynced work or local-only data written after the restore point. Use a
fresh Litestream working directory rather than copying its old local state.

### Source history

Back up `/data/mirrors` as well as SQLite and media. Mirrors contain pinned
review revisions, including commits that may no longer be fetchable after a
force push or branch deletion. Re-cloning from GitHub does not guarantee recovery
of that history. For a consistent filesystem backup, stop Unbottle or use a
coordinated volume snapshot covering the database and mirrors. Keep the original
`UNBOTTLE_SECRET` available through your secure operational process to decrypt
stored integration credentials after restoration.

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
- **Git mirrors and scratch:** `/data/mirrors` grows with the repositories and
  pinned review revisions. Preserve it as source history; deleting it can lose
  revisions absent from the upstream host and prevents outage-time code review.
  Leftover `/data/work/media-*` directories are removed on start.
- **Sessions and sign-in state** expire on their own. WorkOS sessions default to
  seven days and API tokens to ninety days, with earlier revocation and provider
  revalidation. Compatibility sessions default to thirty days.

## 6. Upgrading

```sh
git pull
ubc build unbottle
ubc up -d
```

Take a `unbottle-server backup` first. Database migrations run automatically on start and are append-only; downgrading after a migration needs a restore from the backup. Shutdown is graceful: in-flight requests get 5 seconds to finish, and video jobs interrupted by the restart stay queued and are redone on start, so nothing is left half-written. Compose allows 30 seconds (`stop_grace_period`).

### First upgrade to tenant authorization

Migration 10 puts every pre-existing repository into the inaccessible `legacy`
quarantine; migration 11 adds stable repository identity and authorization ordering.
Old sessions and API tokens do not become WorkOS credentials. This
is intentional: neither a new sign-in nor an organization binding claims old
data automatically. Keep the old binary and a consistent pre-upgrade backup
until the migration has been verified.

Configure the intended tenant bindings, allow the migration to run, then stop
the application before operator assignment:

```sh
ubc stop unbottle
ubc run --rm --no-deps unbottle unbottle-server tenants
ubc run --rm --no-deps unbottle unbottle-server adopt-repo \
  --repo example-repo --to company --github-repo-id 123456789 \
  --confirm-owner 'I verified that this repository belongs to the company tenant'
ubc up -d unbottle
```

Replace the example ID with the verified immutable ID of the original repository.
`gh api repos/OWNER/NAME --jq .id` identifies the current object; also compare
its retained PRs and head commits to establish that it is the same repository.
Choose the destination based on verified data ownership. Repeat only for the
repositories that belong to that tenant. Adoption does not grant members
repository permission: each user still needs their own verified access. Inspect
pending work and actor mappings before resuming delivery of old jobs. Read the
[security migration details](security.md) before using these commands.

If an adopted repository is still unbound, keep the server stopped and use:

```sh
ubc run --rm --no-deps unbottle unbottle-server bind-github-repo \
  --repo example-repo --tenant company --github-repo-id 123456789 \
  --confirm-owner 'Operator verified the original repository ID and retained PR history'
```

Existing people sign in with WorkOS, link the GitHub account they previously
used, and confirm **Use my existing account**. That preserves the old local ID,
drafts and queued actors after proof of both identities. An offline alternative
is `unbottle-server claim-account --github-id N --workos-user user_ID
--confirm-owner 'verification statement'`, run with the server stopped. It must
record who verified both accounts belong to the same person. The full procedure
and conflict recovery are in [security.md](security.md#moving-accounts-from-github-sign-in-to-workos).

## 7. Operations

- **Health:** `GET /healthz` is liveness. `GET /readyz` returns 503 when a required
  dependency fails. Both need no authentication and must expose no tenant
  activity, provider credentials or internal storage errors. Use authenticated
  sync views and operator logs for detail. The image's `HEALTHCHECK` runs
  `unbottle-server healthcheck`.
- **Logs:** compose sets `UNBOTTLE_LOG_FORMAT=json`. Every request gets a `request_id` (also returned as `X-Request-Id`), which appears on the access line and on any error logged during the request. Only paths are logged, never query strings, headers, cookies or tokens, and anything that looks like a GitHub or Unbottle token is redacted from messages. `UNBOTTLE_LOG_LEVEL=debug` adds detail.
- **CLI in the container:** the image includes `unbottle`, for example `docker run --rm unbottle:latest unbottle pr list` with `UNBOTTLE_URL` and `UNBOTTLE_TOKEN` set.
- **Audit:** the server's `audit` command reads local security records for an
  operator with filesystem access. Workspace administrators can download their
  tenant's archive through `/api/audit/export`. Operator `audit export`, `verify`
  and `prune` commands support private archives and opt-in retention; pruning
  defaults to a dry run and requires a complete verified operator archive.
  See [audit operations](audit-operations.md). Protect exported archives and do
  not expose the database or operator command as a public endpoint.

### Storage and host boundary

Tenant authorization protects application access. WorkOS does not encrypt Git
mirrors, SQLite review content, media, or backups. Use encrypted disks and
encrypted backup storage, restrict host and volume access, and keep S3 buckets,
MinIO and its console private. Restrict provider keys and `UNBOTTLE_SECRET` to
the service identity. A host or database administrator can read stored data;
the application does not provide isolation against that administrator.

Protect each environment's keys and tenant bindings separately. Verify restore
procedures against synthetic data before importing company repositories, and
reconcile external identity state after a restore before reopening access.

### GitHub outages and synchronization

Run one Unbottle server process per database. Review records and outgoing jobs
are committed together in SQLite; a restart resumes interrupted synchronization.
A GitHub outage is not an Unbottle readiness failure. `/api/sync` and each PR's
sync panel provide authenticated detail. Do not restart a healthy Unbottle instance
repeatedly merely because its GitHub queue is waiting.

`UNBOTTLE_ACCESS_LEASE` controls how old a previously verified GitHub repository
grant can be while GitHub cannot answer (default `24h`; `0` disables fallback).
The UI warns when access uses stored verification. A definitive denial clears
the grant. Unknown repository access and new GitHub account links still require
GitHub. `UNBOTTLE_ACCESS_GRACE` remains a deprecated alias.

WorkOS has an independent identity allowance: `UNBOTTLE_IDENTITY_LEASE` defaults
to `1h`, with normal checks every `UNBOTTLE_IDENTITY_RECHECK=5m`. Active tenant
membership and a valid session/token remain necessary during a GitHub outage.
Signed revocation events apply locally; bounded revalidation covers missed
events. A revocation known only to an unreachable provider cannot be detected
immediately. Neither provider's failures extend its last successful check.

`UNBOTTLE_SYNC_PULL_INTERVAL` controls periodic incoming reconciliation (default
`10m`; `0` disables it). It refreshes known PRs and lists linked repositories to
discover missed new/reopened PRs. Discovery uses the explicit repository account
connection in proxy mode, or a configured GitHub App/bot, and never chooses another
member's credentials. Webhooks remain useful for prompt
updates and are stored as durable tasks. Incoming failures are visible separately from outgoing work.
While an outgoing operation remains pending or blocked, its local intent wins
over the corresponding incoming GitHub field; concurrent edits are not merged.

Transient failures retry with a backoff base capped at fifteen minutes, plus
jitter or a longer rate-limit retry hint from GitHub. Work does not expire
because GitHub remains down. Definitive authentication, permission, validation,
or conflict failures become blocked jobs. Fix the cause and use **Retry now**;
credential failures can resume after the originating user signs in again. No
user action silently falls back to the bot. Jobs revalidate the stable actor's
tenant membership and repository permission before delivery; retry is not an
authorization bypass. Discarding a job stops delivery and
may let a subsequent pull replace that local field with GitHub's copy.

Merges, auto-merge, suggestion commits, and branch updates still require live
GitHub checks. The external copy is not a full Unbottle backup; retain SQLite,
source history, and media independently.

## 8. Troubleshooting

| Symptom | Cause and fix |
|---|---|
| Startup refuses missing identity configuration | Complete the WorkOS keys, client ID, tenant bindings and secret. Do not switch company hosting to development mode to bypass the failure. |
| Existing repositories disappear after upgrade | Check the `legacy` quarantine and perform explicit operator assignment as described above. |
| Sign-in succeeds but a repository is missing | Verify active membership in the selected approved tenant, the repository's tenant assignment, GitHub account linking, and that person's GitHub permission. Installation/bot access alone is insufficient. |
| `/setup` returns 403 | You're not on loopback; add `?token=<UNBOTTLE_SETUP_TOKEN>`, and check the variable is set in `deploy/.env`. |
| `/setup` returns 404 | Identity is configured, so bootstrap setup is disabled. Manage the GitHub App in GitHub; preserve the hosted identity settings. |
| "This setup link is invalid or has expired" | The callback opened in another browser, more than an hour passed, or Unbottle restarted mid-flow. Start again at `/setup`. |
| GitHub says the redirect URL or callback doesn't match | `UNBOTTLE_PUBLIC_URL` differs from the URL in your browser. Fix it, restart, and run `/setup` again (or edit the App's URLs on GitHub). |
| Sign-in loops back to the sign-in page | The cookie is `Secure` but you're browsing over `http://`, or the proxy changes the host. Use the `https://` URL in `UNBOTTLE_PUBLIC_URL`. |
| Readiness fails | Inspect operator logs for the failing database/storage dependency. Check volume space, UID 10001 access, MinIO and the `UNBOTTLE_S3_*` settings. Public health responses intentionally omit sensitive detail. |
| Videos stay "Processing" | Check `ubc logs unbottle` for `media processing failed`. ffmpeg must be present (`/readyz` reports it). Jobs resume after a restart. |
| Webhook deliveries fail with 401 | `UNBOTTLE_WEBHOOK_SECRET` differs from the App's webhook secret. Set the same value in both. |
| Webhook deliveries fail with 503 | `UNBOTTLE_WEBHOOK_SECRET` is unset, so the endpoint is off. |
| Private repositories don't fetch | The App isn't installed on that repository, or the private key isn't readable: check the `GitHub App installation token` warnings in the logs. |
| Live updates don't arrive | The proxy is buffering `/api/events`. Use `flush_interval -1` (Caddy) or `proxy_buffering off` (nginx). |
| Litestream says `permission denied` | Its user (10001) must be able to read `/data`. The bundled compose config already handles this. |
| A file under `deploy/secrets` is unreadable in the container | `chown 10001` the file, as in step 3. |
