# Continuous Lab: experimental versioning

Continuous Lab is an opt-in proof of concept for server-owned versioning alongside
Unbottle's Git repositories. It has its own immutable revisions and object store;
it does not implement autosave by creating Git commits. A lab belongs to an
existing Unbottle-hosted repository and reuses its tenant and repository grants.

Ordinary Git branches and PRs remain separate. A new lab starts empty, even when
its repository has Git history. Promotion advances the lab's release channel;
it does not deploy an application or update a Git branch.

## Enable and open

Set `UNBOTTLE_CONTINUOUS_POC=1` on the server and restart it. The flag defaults to
off; `1`, `on`, `true` enable it and `0`, `off`, `false` disable it. Any other
value refuses startup. Disabling the feature hides the APIs without deleting
saved lab data. `GET /api/continuous` reports the enabled state and limits.

In Compose, set the flag in the deployment's environment file and recreate the
app service. The supplied Compose file passes it through. No GitHub connection
is required. Use an Unbottle-hosted repository with local authority, then open
its Continuous Lab page. A repository administrator initializes the lab.

The default object directory is `$UNBOTTLE_DATA_DIR/continuous`, inside `/data`
in the supplied image. `UNBOTTLE_CONTINUOUS_DIR` can override it. If that path is
outside the normal data volume, explicitly mount and back it up too. Enabling
the lab refuses startup if its configured store cannot be created or written.

## What is saved and shared

- A **change** has a stable identity, title, description, owner and private editing
  workspace. In the default workflow it starts from the current development
  integration version.
- A **revision** is an immutable file snapshot. Saving a batch of file edits
  creates one revision, or changes nothing. Acknowledged saves are durable;
  unsent text in the browser is not an acknowledged revision.
- A **share** publishes one exact revision and its title/description at that
  time. Later private edits do not move that checkpoint. Sharing a checkpoint
  does not expose its earlier private revision history.
- An **integration version** is the next accepted shared development snapshot.
  It can contain unvalidated work; it is separate from the release channel.
- A **candidate** freezes an exact integration version against an exact release
  channel version. Its source and policy version do not follow later edits.
- A **release** records an administrator's promotion of a checked candidate,
  the channel transition and an immutable source artifact.

Only the change's owner can edit its workspace. Other readers see explicitly
shared checkpoints. All direct reads, file downloads, candidates, exports and
events require repository access; an object ID or content hash is not a bearer
credential. Repository administrators do not automatically see another person's
private workspace.

The browser's autosave status distinguishes an in-memory draft from a completed
server save. A stale save keeps the unsent text and needs deliberate recovery;
it does not overwrite a newer workspace head. Save requests use an explicit
idempotency key: retrying the same request returns its original result, even if
the workspace subsequently advanced. Reusing a key for a different body fails.

## Concurrent work and conflicts

New labs use the `integration` workflow. Each agent works in its own change and
can save continuously without publishing every keystroke. Integrating one exact
revision adds its delta to the shared development head. The server serializes
acceptance and assigns increasing versions: first accepted wins, rather than
the client's clock or when an agent started typing.

Different paths combine automatically, including work based on an older shared
version. Identical edits coalesce. Different edits to the same file, even to
different functions, are conservatively refused with `integration_conflict`.
The response identifies the base, current and proposed revisions and conflicting
paths. Both revisions remain available; no agent's private head is overwritten.

The losing agent reads those versions and explicitly rebases its change onto the
current integration version. Choose current, proposed, custom contents or delete
for each conflict. A rebase checks both the expected private head and the target
integration version. If either moved, inspect the new state and decide again.
The resolved revision is private until integrated. An accepted integration never
moves a newer private head, and retrying its original idempotent request returns
the original integration result.

Freeze a candidate from an exact integration version, validate it and promote it
as an administrator. Agents can keep integrating while that candidate is being
checked. Promotion publishes only the frozen source, not intervening edits.

### Alternative checkpoint workflow

Initialize a separate lab with `workflow: "checkpoints"` (CLI:
`unbottle lab init <repo> -workflow checkpoints`) to compose selected shared
revisions instead of maintaining a shared development head. The workflow is fixed
at creation; mixing candidate kinds or using integration/rebase in a checkpoints
lab returns `workflow_mismatch`. Labs created before migration 017 retain the
checkpoints workflow.

An owner may adopt another change's shared revision. This pins that dependency;
the other author saving or sharing again does not substitute newer content.

Composition is conservative and works per path. Independent paths and identical
edits combine. Different edits to one path, or deletion versus modification,
produce a conflict and preserve both saved inputs. There is no automatic text
or semantic conflict resolution. An author can inspect both versions and save
a deliberate resolution as a new revision.

Checkpoint candidates require shared inputs, including the creator's own work. A candidate
must include its inputs' exact dependencies, unless they are already included
in the channel's promoted history. Missing or incompatible dependencies fail
explicitly. A candidate cannot silently upgrade a dependency.

In a checkpoints lab, start the next change from the newer release channel after
promotion. Its adopt operation is not a rebase onto a newer release. Integration
labs use the development rebase above; they do not enforce checkpoint candidate
dependency closure.

## What a green check means

Validation runs on the server. There is no API that lets a writer submit a
successful result. Administrators configure a versioned policy with one or
more declarative rules:

| Kind | Check |
| --- | --- |
| `required_path` | A particular file exists. |
| `json_valid` | A file contains valid JSON. |
| `json_pointer_equal` | Two RFC 6901 JSON Pointer values in two files exist and match. |
| `blob_hash` | A file has the configured SHA-256 digest. |

For example, this policy tests a small API/client compatibility contract:

```json
{
  "expectedVersion": 0,
  "rules": [
    {"id":"api-json","kind":"json_valid","path":"api/schema.json"},
    {"id":"client-json","kind":"json_valid","path":"web/client.json"},
    {"id":"versions-match","kind":"json_pointer_equal",
     "left":{"path":"api/schema.json","pointer":"/version"},
     "right":{"path":"web/client.json","pointer":"/apiVersion"}}
  ]
}
```

A pass means those configured rules passed on the candidate's exact content.
It is not a compiler result, arbitrary test suite, external CI attestation or
proof of program correctness. Repository code is not executed by the validator.
The recorded receipt binds the result to its candidate, manifest and policy;
it is a server record with a checksum, not a separately signed attestation.

Promotion requires repository admin permission, a passing validation for the
exact candidate, the current policy version and the expected channel version.
If another promotion advances the channel, or an administrator changes policy,
the older candidate cannot be promoted under the old assumptions. Create a new
candidate and validate it. This POC has no independent approval requirement.

## Working in ordinary directories

Sign in with `unbottle auth login`, or inject an Unbottle API token through
`UNBOTTLE_TOKEN` with `UNBOTTLE_URL`. Use a separate change and directory per
agent. No GitHub token or Git clone is needed for a lab.

```sh
unbottle lab init demo
unbottle lab change create demo -title "Agent A" -base-integration current
# Use the returned change ID:
unbottle lab checkout demo CHANGE_ID ./agent-a
unbottle lab watch ./agent-a
```

Agents edit plain files with their existing tools. `watch` sends settled local
changes as atomic file batches; it does not automatically integrate them. For
explicit saves and publication:

```sh
unbottle lab sync ./agent-a
unbottle lab local status ./agent-a
unbottle lab integrate demo -revision REVISION_ID -key unique-integration-key
```

Sync includes additions, edits, deletions, executable modes and renames (represented
as delete/add). `.git` and `.unbottle` are never synced. Shared `.unbottleignore`
and local `.unbottle/ignore` exclude untracked files; already tracked files stay
tracked. Inspect those rules before using a directory containing generated or
sensitive files. Symlinks and special files are refused.

The private `.unbottle` metadata records the server, workspace identity,
acknowledged source and pending requests, but no token. A save is journaled before
it is sent; retry after a lost answer reuses its exact body and key. Later local
edits remain for the next save. Keep this directory with its checkout.

Claiming a legacy account can change your canonical account ID. Server work follows
the claim, but managed directories keep their original identity binding. Keep any
unsynced files, create a fresh checkout of the change and deliberately copy those
edits over; the client refuses to use a directory belonging to a different ID.

After a server-side rebase, run `unbottle lab pull ./agent-a` to update local files.
It keeps unrelated local edits and refuses dirty overlaps. Pull journals and
resumes file-by-file application; other tools can observe a mixture of old and
new files while it runs. Stop concurrent writers while pulling. It is not an
atomic working-tree switch. Integrating alone does not change the private head
and needs no pull.

`unbottle lab restore -C ./agent-a REVISION_ID path/to/file` restores historical
content as a new local edit; sync it to save a new revision. `-all` selects the
whole snapshot. It does not erase history. `unbottle lab` lists exact request
shapes, including explicit rebase resolutions, policy and export commands. On
Windows, executable modes have limited meaning and a stale process lock may
require manual removal after verifying that its process is gone.

## First exercise with two agents

1. Create a default integration lab and configure the policy above.
2. In one private change, save `api/schema.json` as `{"version":1}`. In a second
   change, save `web/client.json` as `{"apiVersion":2}`. Integrate both revisions.
3. Freeze the current integration version as a candidate and run validation. Both JSON
   documents are individually valid, but the compatibility rule fails.
4. Save `{"apiVersion":1}` as a new revision in the client change, integrate it,
   freeze a new candidate and validate that candidate.
5. Continue editing the client workspace privately while inspecting the
   candidate. Its source and results must stay pinned to its integration version.
6. Promote the passing candidate as the repository administrator. Reload the
   page and inspect the saved release and source artifact.
7. From the same development version, modify the same function in two changes.
   Integrate the first, then attempt the second. Inspect its immediate conflict,
   rebase with an explicit resolution and integrate again. Both original revisions
   must remain readable. Also retry a stale save and an idempotent request.

Use separate accounts to exercise private checkpoint visibility, reader denial
and grant revocation. Two agent processes sharing one account have the same
identity and permissions; per-agent principals and delegated scopes are future
work. Unbottle API tokens from Settings work for the CLI and HTTP API.

## Artifacts and Git export

A release's source artifact is a deterministic tar archive of its file snapshot,
with a recorded digest. The Git bundle export contains that same snapshot as one
root commit on `lab-release-<number>`. It has a generated no-reply identity and
release/candidate provenance in its commit message. It does not preserve a Git
history chain, change the source repository's Git refs or push to GitHub.

Treat the source archive as untrusted repository content when inspecting it.
The lab stores ordinary and executable files, including binary bytes; it rejects
symlinks, submodules, empty-directory entries and invalid paths explicitly.

## Durability, recovery and limits

Objects are written under a tenant/repository namespace and verified by digest.
The object write and its directory entries must be persisted before a database
transaction may reference them. Lab metadata transactions use SQLite
`synchronous=FULL`. Events are recorded in the same transaction as each action.
An object written before a failed transaction can remain unused; it is never
returned as an acknowledged revision. Reads verify stored content integrity.

This is a single-process, local-filesystem POC. Its durability relies on the
filesystem and storage honoring persistence barriers; process-restart tests do
not certify physical power-loss behavior. The native Git recovery mechanisms
continue to govern ordinary Git repositories separately.

Back up the complete lab object directory together with SQLite, Git storage and
media using the stopped-writer procedure in
[recovery operations](recovery-operations.md). A SQLite-only or Litestream-only
restore cannot reconstruct lab file contents. Preserve new acknowledged work
before restoring an older snapshot. Server-held private data remains subject
to the deployment's encryption and off-host-backup requirements.

Per revision, the POC limits are 1,000 files, 1 MiB per file and 16 MiB total.
It accepts at most 1,000 operations per save, 20 candidate inputs and 50 policy
rules. It stores whole-file blobs and bounded manifests; it has no automatic
garbage collection, deletion/retention workflow, global storage quotas or claim
of distributed throughput. Monitor disk use and use synthetic data first.

Git import, a virtualized checkout, arbitrary build/test runners, independent
approvals, MCP lab tools, per-agent credentials, SSE and
automatic deployment are outside this first pass. Durable lab events can be
polled by cursor. Existing Git and PR features retain their own behavior.
