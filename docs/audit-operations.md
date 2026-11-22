# Audit log export and retention

Unbottle records security-relevant events in its audit log: sign-ins, account linking, membership and access changes, operator commands, refused actions. Entries hold identifiers and outcomes, not repository content, tokens or secrets. Inside Unbottle the log is append-only: database triggers refuse every `UPDATE` and `DELETE`.

This page covers:

- workspace administrators downloading their workspace's trail
- operators exporting archives offline
- the optional retention prune

**By default nothing is ever removed.** Retention is off until an operator configures it and runs the prune command.

## Archive format

Every export, whether downloaded or written by an operator, is a JSON Lines *audit archive*: one header line, one line per entry in ascending ID order, then one trailer line.

```json
{"type":"header","format":"unbottle-audit","version":1,"archiveId":"aud_3f…","databaseId":"9c1e…","source":"operator","allTenants":false,"tenantId":4,"tenant":"acme","afterId":0,"throughId":5120}
{"type":"entry","id":17,"at":"2026-10-23T09:12:44.120Z","tenantId":4,"actorId":12,"actorKind":"user","action":"session.signed_in","target":"","detail":{"method":"workos","cli":false}}
{"type":"trailer","rows":1,"firstId":17,"lastId":17,"complete":true,"sha256":"…"}
```

**Header fields:**

- `databaseId`: identifies the database the archive came from. It is created by migration 13 and never changes. A restored backup keeps it, because it holds the same rows.
- `afterId` / `throughId`: the ID bounds. Entries have `afterId < id <= throughId`.
- `throughId`: fixed when the export starts, at the newest entry in scope. Entries written during or after an export are never in it.
- `since` / `until` (optional): time bounds, inclusive and exclusive respectively. Times are UTC, formatted `2006-01-02T15:04:05.000Z`.
- `archiveId`: derived from the database, source, scope and bounds. The same parameters over the same rows produce a byte-identical archive with the same ID.

**Trailer fields:**

- `rows`, `firstId`, `lastId`: count and ID range of the entries.
- `sha256`: SHA-256 of every byte before the trailer.
- `complete: false`: only on a download stopped by its row limit. `nextAfter` then says where to continue.

A file without a trailer is truncated, and every reader rejects it.

The checksum detects truncation and accidental damage. It is not a signature: someone who can edit the file can recompute it. The prune command therefore never trusts an archive by itself. It compares every entry with the database before removing anything.

## Workspace administrators: download

`GET /api/audit/export` streams the caller's current workspace audit trail as an archive.

- **Who can export:** workspace administrators only (WorkOS role `admin`). Members get 403, signed-out callers 401.
- **Scope:** the caller's current workspace and nothing else. No parameter selects another workspace. `tenant`, `tenantId`, `all` and `scope` are refused with 400, as is any unknown parameter. System-wide entries (tenant 0) are not included; they are for operators. Entries about [secret files](secret-files.md) (`secret_file.read`, `.written`, `.deleted`) are included like every other entry, whether or not the administrator has a grant on the repository: they name the repository, path, version, account and token, never the content.
- **Response headers:**
  - `Content-Type: application/x-ndjson`
  - `Content-Disposition: attachment; filename="unbottle-audit-<workspace>-<after>-<through>.jsonl"`
  - `Cache-Control: no-store`, `X-Content-Type-Options: nosniff`
  - `Content-Security-Policy: default-src 'none'; sandbox`
- **Query parameters** (all optional):

  | Parameter | Meaning |
  | --- | --- |
  | `after` | Only entries with a higher ID. |
  | `through` | Only entries up to this ID (default: the newest when the export starts). |
  | `since` / `until` | RFC 3339 or `YYYY-MM-DD` (UTC); `until` is exclusive. |
  | `limit` | Rows per response; default and maximum 100 000. |

- **Large logs:** a response stops after `limit` rows, with `"complete":false,"nextAfter":N` in the trailer. Request again with `after=N` and the same `through` until `complete` is true. The pages fit together exactly, without gaps or duplicates.
- **Memory:** the server reads 1 000 entries at a time and streams them, so memory use doesn't depend on the size of the log. No long-running transaction is held open.
- **Errors mid-stream:** the body ends without a trailer.
- **Auditing:** each download is recorded in the workspace's trail as `audit.exported`. The entry is attributed to the administrator and records the bounds, row count and ID range, plus `failed` when the export broke off. It records no content.

```sh
curl -fsS -H "Authorization: Bearer $UNBOTTLE_TOKEN" \
  "https://unbottle.example.com/api/audit/export?since=2026-01-01" -o acme-audit.jsonl
```

The newest entries are also readable page by page through `GET /api/audit` (newest first, `before`/`limit`), as before.

## Operators: offline export

Operator commands run with the server's data directory (`$UNBOTTLE_DATA_DIR`, `/data` in the container). Export only reads the audit log, plus the one `audit.exported` entry it records, so it is safe while the server runs.

```sh
unbottle-server audit export --out <file> (--tenant <slug> | --all) \
  [--after-id N] [--through-id N] [--since T] [--until T]
```

- `--tenant <slug>` exports that tenant's entries. `--all` exports every tenant's, including system-wide entries. Exactly one of the two is required, so a whole-database export is always explicit.
- The archive is written to a temporary file in the same directory with mode 0600, synced, then published with a hard link.
  - **No overwriting:** publishing fails if anything already exists at `<file>`, whether a file, a directory or a symlink (dangling symlinks included). A failed or interrupted export leaves nothing at `<file>`.
  - **Directory permissions:** a directory that other users can write is refused, unless it has the sticky bit (as `/tmp` does).
  - **Filesystem:** the directory's filesystem must support hard links.
- **Read-back:** the file is read back and verified before the command reports success. It prints the archive ID, row count, ID range and the file's SHA-256. Keep that SHA-256 with the archive.
- `--out -` writes to standard output, for piping into your own archival tooling. It isn't written through the safe-file path, so to use such an archive for a prune, save it privately (`chmod 600`).
- `--after-id` makes incremental exports. Pass the previous archive's `lastId` (or `throughId`) to continue where it stopped.
- **Auditing:** each export is recorded as an operator `audit.exported` entry in the exported tenant's trail, or in the system-wide trail for `--all`. It records the scope, bounds, counts and SHA-256, never the path or content.

Check an archive at any time, without a database:

```sh
unbottle-server audit verify --archive <file>
```

This checks the format, canonical encoding, ascending IDs within the declared bounds and scope, the trailer's counts and checksum, and that the file is private to its owner and not a symlink.

With Docker Compose (`ubc` as in [self-hosting](self-hosting.md)):

```sh
ubc exec unbottle sh -c 'mkdir -p -m 700 /data/audit-archives'
ubc exec unbottle unbottle-server audit export --all --out /data/audit-archives/all-$(date +%F).jsonl
docker cp "$(ubc ps -q unbottle)":/data/audit-archives/all-$(date +%F).jsonl ./
chmod 600 all-$(date +%F).jsonl
```

Store archives somewhere durable and access-controlled, off the host. They hold the audit trail: user and account identifiers, workspace and repository names, and the reasons operators recorded. Unbottle does not upload them anywhere.

## Retention: prune (optional)

Retention is disabled by default. `UNBOTTLE_AUDIT_RETENTION_DAYS` unset, empty or `0` means the audit log is kept forever. To enable pruning, set it to the number of days to keep. The minimum is 30.

Nothing is pruned automatically. The server never deletes audit entries. The prune is an explicit operator command, run with the server stopped:

```sh
unbottle-server audit prune --archive <file> (--tenant <slug> | --all) \
  [--retention-days N] [--apply]
```

- `--retention-days` overrides `UNBOTTLE_AUDIT_RETENTION_DAYS` for one run. Entries newer than that many days are always kept.
- **Dry run by default:** without `--apply` it performs every check below and reports what it would remove, without changing anything.
- **Which entries can be removed:** only entries listed in the given archive, older than the cutoff, and verified. Entries not in the archive are never touched. That includes entries written after the export, entries outside its time filters and entries of other tenants.

### What the prune checks

Everything happens in one write transaction. Any failure rolls the whole prune back: nothing is deleted and the guards are unchanged.

1. **The file itself:** a regular file, not a symlink, not readable or writable by other users (mode 0600 or stricter).
2. **Archive integrity:** format, canonical encoding of every line, ascending IDs within the declared bounds, scope and time range, and the trailer's counts and SHA-256. Truncated, reordered or edited archives are refused.
3. **Origin:** it is an operator export (`"source":"operator"`), not a workspace download, and it is complete. Its `databaseId` is this database's. Its scope is exactly the one requested: an archive for tenant A can't prune tenant B, an all-tenant archive can't be used for one tenant, and the reverse is refused too.
4. **Every entry against the database:** each archived entry must be byte-for-byte the row in the database. The only exception is an entry an earlier, recorded prune already removed. An entry that differs means the archive was edited (even with a recomputed checksum) or comes from another database. An entry missing without a recorded prune means the database was altered. Either refuses the prune.

### What an applied prune does

1. **Records first:** it appends an operator `audit.pruned` entry before deleting anything, recording the archive ID, archive SHA-256, scope, cutoff, row count and ID range. For `--all` it adds one such entry to each affected tenant's trail, so workspace administrators see what left theirs. It also adds a row to the `audit_prunes` ledger. These records become the newest entries, so the newest ID is never deleted and IDs are never reused.
2. **Deletes the verified rows:** it lifts the `audit_log` DELETE trigger inside the transaction, deletes exactly the verified IDs, then re-creates the identical trigger and checks its definition before committing.
   - Other connections never observe the guard missing.
   - The UPDATE trigger is never touched.
   - Ordinary application `DELETE`/`UPDATE` statements fail before and after, as always.
3. **Refusals are recorded too:** a refused prune is recorded as `audit.prune_refused`, with the reason and without the archive's path or contents.

**Idempotency:** running the same prune again removes nothing more, unless more archived entries have since aged past the cutoff. It succeeds with `nothing to remove`, and nothing new is recorded.

The ledger (`audit_prunes`) and the database identity (`audit_database`) are themselves append-only and never pruned.

### Procedure

```sh
# 1. Export and keep the archive (server may be running).
ubc exec unbottle sh -c 'mkdir -p -m 700 /data/audit-archives'
ubc exec unbottle unbottle-server audit export --all --out /data/audit-archives/all-2026-10-23.jsonl
docker cp "$(ubc ps -q unbottle)":/data/audit-archives/all-2026-10-23.jsonl ./ && chmod 600 all-2026-10-23.jsonl
# 2. Stop the server (the prune holds the database's write lock).
ubc stop unbottle
# 3. Dry run, then apply.
ubc run --rm --no-deps unbottle unbottle-server audit prune --archive /data/audit-archives/all-2026-10-23.jsonl --all --retention-days 365
ubc run --rm --no-deps unbottle unbottle-server audit prune --archive /data/audit-archives/all-2026-10-23.jsonl --all --retention-days 365 --apply
ubc start unbottle
```

After `--apply`, the archive is the only copy of the removed entries. Removed entries remain in database backups and Litestream snapshots taken before the prune, until those age out under their own retention. If those must be gone too, align backup retention.

## Command and interface summary

| Interface | Who | Effect |
| --- | --- | --- |
| `GET /api/audit/export` | workspace admin | stream the current workspace's archive (bounded pages via `limit`/`nextAfter`) |
| `GET /api/audit` | workspace admin | newest entries, paged (existing) |
| `unbottle-server audit [--tenant T] [--limit N]` | operator | print newest entries (existing) |
| `unbottle-server audit export --out F (--tenant T \| --all) [--after-id N] [--through-id N] [--since T] [--until T]` | operator | write a private, verified archive; never overwrites |
| `unbottle-server audit verify --archive F` | operator | check an archive file on its own |
| `unbottle-server audit prune --archive F (--tenant T \| --all) [--retention-days N] [--apply]` | operator, server stopped | remove archived entries older than the retention period (dry run unless `--apply`) |
| `UNBOTTLE_AUDIT_RETENTION_DAYS` | operator | days to keep; unset/0 = forever (default); minimum 30 |

Audit actions added: `audit.exported` (API and operator), `audit.pruned`, `audit.prune_refused`.
