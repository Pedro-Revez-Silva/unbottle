# Encrypted backups and recovery

Use `deploy/ops/unbottle_ops.py` for cold backups of the Compose data and media
volumes. It needs Python 3, Docker, `age`/`age-keygen` (1.3.2 tested),
`ssh-keygen`, and the `alpine:3.24` helper image. Set `TMPDIR` to disk-backed
storage when the system temporary directory is memory-backed.

SQLite contains review work and authorization state. The data volume also
contains pinned source history; the MinIO volume contains media. A database-only
restore cannot recover missing media or commits that disappeared upstream.
Keep the original `UNBOTTLE_SECRET`: restored integration credentials need it.

## Prepare storage and keys

Use encrypted host disks for Docker volumes, media and restored files. The helper
checks the host read-only; it does not enable disk encryption. Database review
text and git objects are not individually encrypted by Unbottle. Keep MinIO
private and use encrypted, off-host backup storage.

Create age keys and an SSH signing key through your operational key-management
process. Keep the private decryption identity off the backup host. On that host,
store only the public recipient file and the signing credential, with private
configuration mode 0600 and backup directories mode 0700. Configure an
`allowed_signers` file independently of the backup being verified.

Preflight reports failures, warnings and the storage boundary without printing
secrets. Investigate warnings before opening the service to company data:

```sh
python3 -I deploy/ops/unbottle_ops.py preflight --project unbottle \
  --env-file deploy/.env --secrets-dir deploy/secrets \
  --recipients /secure/backup-recipients.txt --backup-dir /backups --json
```

Secrets mounted through `_FILE` must be readable by service UID 10001. Use a
service-owned directory mode 0700 and files 0400/0600; keep `deploy/` private to
the operator. The backup helper can read service-owned secrets through an
isolated Docker helper, without broadening their host permissions.

## Take and verify a full backup

Stop every consumer of the two volumes first, including Litestream. The helper
refuses a running consumer and never stops services itself. It also checks again
before declaring success, so a service started during backup invalidates it.

```sh
docker compose -p unbottle -f deploy/compose.yml --env-file deploy/.env \
  --profile backup stop
python3 -I deploy/ops/unbottle_ops.py backup --project unbottle \
  --recipients /secure/backup-recipients.txt --out /backups \
  --env-file deploy/.env --secrets-dir deploy/secrets \
  --sign-key /secure/backup-signing-key
```

The result identifies a new backup directory. Tar streams go directly into age;
no plaintext tar archive is written. The signed manifest records hashes, sizes,
schema version and ownership metadata. Keep the directory intact and copy it
off-host. Metadata in the manifest is not encrypted, so restrict that directory.

Verify using the separate trusted signing and decryption configuration:

```sh
python3 -I deploy/ops/unbottle_ops.py verify --backup /backups/BACKUP_ID \
  --identity /secure/backup-age-identity.txt \
  --allowed-signers /secure/allowed_signers --signer backups@example.com
```

Without `--identity`, verification checks ciphertext hashes and signature only.
With it, the helper also authenticates decryption and checks archive entries.
Unsigned backups require the explicit `--allow-unsigned` exception; use verified
signatures for operational backups. The archive must not contain absolute paths,
escaping links, devices or other unsupported entries.

Restart the original deployment after its backup succeeds. A failed backup leaves
services stopped for the operator to assess.

## Restore into a new, isolated project

Never restore over existing production volumes. Choose an unused Compose project
and a configuration destination that does not exist:

```sh
python3 -I deploy/ops/unbottle_ops.py restore --backup /backups/BACKUP_ID \
  --identity /secure/backup-age-identity.txt \
  --allowed-signers /secure/allowed_signers --signer backups@example.com \
  --target-project unbottle-recovery --config-out /secure/unbottle-recovery \
  --report /secure/unbottle-recovery-report.json
```

The helper creates labelled `unbottle-recovery_unbottle-data` and
`unbottle-recovery_minio-data` volumes. Existing volumes or configuration paths
are refused. On failure it removes its own newly created volumes and partial
configuration, leaving unrelated destinations intact. Restored configuration
files are owner-only; the report lists original ownership and modes. Restore
service-readable ownership before mounting the secret directory.

Use the recovered environment with an appropriate image, loopback-only bind and
isolated staging URL. Keep the original deployment and its data intact. Define
this shell helper after reviewing the recovered configuration:

```sh
ubrc() {
  UNBOTTLE_SECRETS_DIR=/secure/unbottle-recovery/deploy/secrets \
  docker compose -p unbottle-recovery -f deploy/compose.yml \
    --env-file /secure/unbottle-recovery/deploy/.env "$@"
}
ubrc run --rm --no-deps unbottle unbottle-server \
  prepare-recovery --confirm-restored-copy
```

Run **prepare-recovery before starting the restored server**, while it is
stopped. It clears cached WorkOS validation times and GitHub-derived grants in
one audited transaction. Restored cookies, tokens and queued actors then require
fresh provider confirmation; provider outages fail closed. Normal restarts keep
their outage leases; this command applies specifically to restored copies.
Users may need to sign in again: a provider refresh token saved in a backup may
already have been rotated by the original instance. Never bypass that refusal.

Native grants remain recorded. Review them and the saved audit trail for changes
made after the backup point before opening access: no external provider can
reconstruct native grant revocations lost with the database.

Start the isolated copy, check `/readyz`, then test allowed and revoked users,
repository isolation, a known PR, comments, viewed state, walkthroughs, pinned
diffs and media. Check pending jobs and incoming reconciliation, including
ambiguous creates that may already exist on GitHub. Do not expose the copy to
company users until these checks and the live-provider pilot pass.

## Database-only recovery and loss windows

`unbottle-server backup` creates a consistent SQLite snapshot online. Litestream
provides continuous database replication; its actual recovery point depends on
the last successful replication, not a guaranteed one-second window. The bundled
same-host MinIO replica does not protect against host loss. Point disaster
recovery replicas off-host, with encryption at rest and restricted credentials.

Restore a snapshot or Litestream database into a **new** data volume, preserve
the encryption secret, set service ownership, and run `prepare-recovery` before
startup just as above. Do not copy old Litestream working state into that volume.
Restore mirrors and media separately if available. Otherwise comments can
survive while old source revisions and recordings are unavailable. Unsynced
work and other local-only data written after the recovery point are lost.

## Repeatable synthetic rehearsal

`deploy/rehearsal/rehearse.py` exercises the production image behind a throwaway
HTTPS proxy, with synthetic WorkOS/GitHub, MinIO and Litestream. Supply a previous
image and the new image with `--baseline-image` and `--final-image`, an age binary
with `--age`, and disk-backed `--scratch` plus `--evidence` directories. Its
labelled projects and volumes are disposable and isolated. Evidence includes
schema upgrade, full and database-only restore results and cleanup status.
The rehearsal uses the default five-minute identity recheck. A separate disposable
control starts without recovery preparation while WorkOS is unavailable and must
accept a still-fresh cached session. The prepared restore must refuse the same
session with 503, then refuse the revoked member after WorkOS returns. The actual
restored deployment is always prepared before its first start.
GitHub permission is also revoked after backup and must be refused after every
restore. Litestream recovery selects the pre-revocation backup point explicitly,
rather than the newest replica, so it exercises lost post-backup changes.

Add `--native-grant-proof` when the baseline already supports native repositories.
It creates a hosted repository, imports both branches and grants a reader access
before backup, then revokes that grant on the original. Each restored database
must demonstrate that the old grant returns and that an admin replaying the
revocation removes access. The full restore also checks the native branches and
diff. A current-image rehearsal can cover this separately from an older-image
migration rehearsal; the report records whether distinct images were used.
This is not evidence of live WorkOS/GitHub configuration or a production cutover.

The Docker/age safety tests run in CI. Audit downloads and archive-verified
retention have their own [operator procedure](audit-operations.md).
