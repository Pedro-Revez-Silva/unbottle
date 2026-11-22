# Secret files

A repository hosted by Unbottle can carry its secret files, the `.env` kind,
without putting them in Git. Writers push and pull them with the CLI. Their
contents are encrypted in the database, sent to and accepted from API tokens
only, never by the web app and never through MCP. To anyone without `write` on
the repository they don't exist, except that workspace administrators see
their paths and versions in the workspace audit log (see [Audit](#audit)).

They are kept beside the repository, not in its history. A commit that
contains a file shows it to everyone who can read that commit, and published
commits are served exactly as they are, so a secret in Git would be readable in
a [public repository](repository-permissions.md#public-repositories). A secret
file is never part of any commit, branch, change or published view.

Status: implemented and covered by synthetic tests
(`server/internal/api/secret_files_test.go`,
`server/internal/db/migrate22_test.go`,
`cli/cmd/unbottle/secrets_test.go`,
`cli/cmd/unbottle/secrets_runtime_test.go`). Off by default.

## Turning it on

`UNBOTTLE_SECRET_FILES=on` (also `1`, `true`; `off`, `0`, `false` or unset
keep it off; any other value stops the server). While it is off, every
secret-file request that gets past sign-in answers
`404 {"reason":"secret_files_disabled"}`, and stored secret files are kept for
when it is turned back on.

## The model

- A secret file belongs to one repository hosted by Unbottle and has a path,
  checked as a path in a [change](changes.md) is: not empty, valid UTF-8, no
  backslash or control character, no empty, `.` or `..` segment, no `.git`
  component, at most 4096 bytes and 255 bytes per segment. No segment can be
  `.unbottle-change`, the change client's own folder, in any mix of upper and
  lower case. Two secret files can't be a file and a folder of each
  other (`config` and `config/app.key`). Paths are compared exactly as
  written, so `Config/.env` and `config/.env` are two secret files; on a
  case-insensitive filesystem (the default on macOS and Windows) they land on
  the same file: `pull` refuses the second unless `-force`, which replaces the
  first. Give secret files paths that differ by more than case.
  A secret file is not tied to a branch or commit.
- Its content is opaque bytes, at most 1 MiB (1,048,576 bytes), including
  empty.
- Every write makes a new version, numbered from 1 per path. A removal is a
  version too, so the history says who wrote or removed what and when. The
  newest 20 versions of each path are kept; older ones are deleted. After a
  removal, the latest read answers `secret_file_not_found`, earlier versions
  that are still kept can be read by asking for their number, and the path can
  be written again, continuing the numbering.
- A repository holds at most 200 secret files that aren't removed, and keeps
  the full history of its 200 most recently removed paths; an older removed
  path keeps only its removal, so writing it again continues its numbering.
  Version numbers of a path are never reused.

## Who can use them

Listing, reading, writing and removing all need `write` on the repository in
the full view: a `write` or `admin` grant. A `read` grant is not enough, not
even to list names. The grant and the credential are checked when the request
arrives and again inside the database transaction that reads or writes the
version, so a grant or token revoked while a request is in flight stops it.

Requests are authenticated first, as for every other route: an anonymous
caller, an unknown or revoked token, or a session cookie on a write without its
CSRF token gets the usual sign-in or CSRF refusal. After that, everyone without
`write` gets exactly the answer for a repository that doesn't exist,
`404 {"reason":"repo_not_found"}`, on every secret-file route, whether the
repository has secret files or not: a member without a grant, a reader, a
member on the
[published view](repository-permissions.md#workspace-readable-repositories-and-published-branches)
and someone in another workspace. That answer is decided before any secret
file is looked up. The tests compare each of these callers' answers for a
repository with secret files, one without, and a name that doesn't exist.

No other response mentions them, apart from the workspace audit log that
administrators read (see [Audit](#audit)): repository detail and lists, branches,
browsing, changes, [checks](checks.md), Git, MCP tool lists and results, and
live events are unchanged, and writing a secret file publishes no event. Checks
never read secret files: a check's findings name paths only as text its
reporter wrote (reporting needs `write`), and a finding at a secret file's path
reads exactly like one at a path that was never used. The public namespace
has no secret-file route. The tests check these responses for a writer, a
reader, a member on the published view, an administrator and another
workspace.

**Contents only reach API tokens.** The routes that return or accept content
(read, write, remove) authenticate only by API token. A request carrying a
session cookie and no token is refused with `403 {"reason":"token_required"}`,
before the repository is looked up, so the web app never receives a value,
even by mistake. The routes that list names and versions accept either. The
rule is enforced where the routes are registered, and a test sends a session
cookie to every content route the router has. A request with both a token and
a cookie is authenticated by the token, as everywhere else.

**Limit: a signed-in session can create a token that reads them.** Any
signed-in member of a workspace can create API tokens, in Settings or with
`unbottle auth login` (whose sign-in runs in the browser). A token can do
everything its owner can, so a token created by someone with `write` on a
repository reads that repository's secret files. Whoever holds a person's
browser session can therefore create such a token and read the secret files
that person can, as they can reach everything else that person can. The rule
above keeps values out of the web app; it doesn't stop that. Token scopes,
with a fresh sign-in when a secret-file scope is granted, are not built.
Until then, treat a browser session of a repository's writer as able to read
its secret files: revoke sessions and tokens of people who leave, and keep the
session lifetime (`UNBOTTLE_SESSION_TTL`) short where that matters.

Development mode has no API tokens (every loopback request is the same local
user), so the content routes always answer `token_required` there. Use WorkOS
or GitHub sign-in mode to use secret files.

## Commands

```sh
unbottle secrets push notes -dir . config/.env deploy/app.key
# pushed config/.env: version 1, 58 bytes
# pushed deploy/app.key: version 1, 45 bytes
unbottle secrets list notes
# PATH            SIZE  VERSION  UPDATED               BY
# config/.env     58    1        2026-11-22T15:00:00Z  Carol Writer
# deploy/app.key  45    1        2026-11-22T15:00:00Z  Carol Writer
unbottle secrets pull notes ../notes-secrets
# pulled config/.env: version 1, 58 bytes, readable by you only
unbottle secrets history notes config/.env
unbottle secrets remove notes deploy/app.key
```

- `push` reads each path relative to `-dir` (default the current directory),
  refuses anything that isn't a regular file (a link, a directory) or is over
  1 MiB before sending anything, and writes one new version per file.
- `pull` writes every secret file, or the paths named, into the directory,
  creating it and missing folders as needed (0700). Files are created readable
  and writable by you only (0600). A file that is already there with the same
  content is left as it is, except that its permissions are set to 0600; a
  different file is not overwritten unless `-force` is given; a link or
  directory at the path, or a link or file where a folder above it should be,
  is refused even then, and so is a destination folder that is itself a link.
  Nothing is written into a change directory (see below).
- No command prints a value. `list` and `history` show paths, sizes, versions,
  who and when.
- The CLI sends its token as every command does: to the server it is pointed
  at (`UNBOTTLE_URL`, or the one `unbottle auth login` saved), with the token
  from `UNBOTTLE_TOKEN` or saved for that server. Secret-file requests never
  follow a redirect: a redirect is reported as an error and nothing is sent to
  where it points.

### Alongside a change

A [change directory](changes.md#working-from-a-directory) sends what it
contains to the server, so secret files are never placed inside one. To use
them with a change, pull them into a folder outside any change directory and
point the program at that folder:

```sh
unbottle change checkout notes ch_3k… work
unbottle secrets pull notes notes-secrets
ENV_FILE=$PWD/notes-secrets/config/.env make -C work test
```

`unbottle secrets pull` resolves its destination once, following any links
above it, and refuses a destination that is a change directory, is inside one,
or holds one where a secret file's path would lead; it checks every folder it
would enter or create before it writes anything. At the moment of each write it
confirms that the destination is still the folder it opened and that neither
it nor any folder the path enters is, or is inside, a change directory, and
stops the pull if one is. It never follows a link it finds and never
overwrites a differing file unless told to (`-force`).

**What this guarantees, and what it doesn't.** It does not claim to be safe
against another process, running as you, that moves, replaces or populates
directories while the command is running, beyond what those write-time checks
catch: such a process can already change those files itself.

`pull` recognises a change directory by the real path of its destination: the
path with every link resolved, checked upward and at each folder it enters, at
the moment of each write. A directory that the operating system shows at
another path, such as a bind mount, an overlay or a network mount of a folder
inside a change directory, is not recognised as being inside that change
directory. Pull into a directory you created for the purpose.

To change a secret, edit it and run `unbottle secrets push <repo> -dir <dir>
<path>`.

## For agent authors

No MCP tool returns or accepts the content of a secret file, by design: a value
passed through a tool call ends up in a model's context and in the logs of
everything that relays it. An agent that needs secrets on disk runs the CLI:
`unbottle secrets pull <repo> <dir>`, into a folder outside any change
directory, with an API token in `UNBOTTLE_TOKEN`. The files are then on disk for the
program the agent runs, and the agent should not read them into its own
context. MCP doesn't list secret files either in this version.

## REST

All under a signed-in caller; the content routes need an API token.

| Route | Credential | Answer |
| --- | --- | --- |
| `GET /api/repos/{repo}/secret-files` | token or session | `200 {"files":[…],"limits":{…}}` |
| `GET /api/repos/{repo}/secret-files/versions?path=P` | token or session | `200 {"path":P,"versions":[…]}`, newest first |
| `GET /api/repos/{repo}/secret-file?path=P[&version=N]` | token | `200` the bytes, `application/octet-stream`, `X-Unbottle-Secret-Version: N` |
| `PUT /api/repos/{repo}/secret-file?path=P` | token | body: the bytes; `201` for a new path or one written again after a removal, `200` otherwise |
| `DELETE /api/repos/{repo}/secret-file?path=P` | token | `200` the removal's version |

The path travels in the query string, not in the URL path, because Unbottle's
request log records the URL path and not the query string
(`server/internal/logx`): secret file names stay out of the request log. A
change to the logger that records query strings would put them there. Metadata
items:

```json
{"path":"config/.env","version":2,"size":58,"deleted":false,"updatedAt":"2026-11-22T15:00:00Z",
 "updatedBy":{"id":7,"login":"","name":"Carol Writer"}}
```

`limits` is `{"maxFileBytes":1048576,"maxFiles":200,"versionsKept":20}`.

Errors, for writers: `400 invalid_path`, `400 invalid_version`,
`404 secret_file_not_found` (no such path, a removed one, or a version no
longer kept), `409 not_hosted` (the repository isn't hosted by Unbottle),
`409 path_conflict` (with `conflictsWith`), `409 too_many_secret_files`,
`413 too_large` (checked while the body is read), `500
secret_file_undecryptable` (see below), `503 audit_unavailable`. Everyone
without `write` gets `404 {"reason":"repo_not_found"}`; a session cookie on a
content route gets `403 token_required`; with the setting off,
`404 secret_files_disabled`.

## Audit

Every read of content, write and removal is audited, with the account, the API
token's ID, the path and the version, never the content:

```json
{"action":"secret_file.read","actorKind":"user","actorId":7,"target":"repo:3",
 "detail":{"path":"config/.env","token":12,"version":2}}
```

`secret_file.written` and `secret_file.deleted` look the same. The entry is
written in the same transaction as the version, or in the transaction that
reads the version before anything is sent; if it can't be written the
operation fails with `503 audit_unavailable` and nothing is stored or sent.
Listing names and versions is not audited.

These are ordinary entries of the repository's workspace audit log. They are
read by workspace administrators (the WorkOS `admin` role, through
`GET /api/audit` and `GET /api/audit/export`) whether or not
they have a grant on the repository, and by operators
(`unbottle-server audit export`); see [audit operations](audit-operations.md).
Each shows the account, the token's ID, the repository, the path and the
version, never the content. This is the one exception to secret files being
invisible to people without `write`: an administrator can learn from the
audit log that a repository has a secret file at a path, as they can learn
the names of its private branches.

## What is encrypted

Contents are encrypted the way the server already encrypts stored GitHub and
WorkOS tokens: AES-256-GCM with a random 96-bit nonce stored before the
ciphertext, under a key that is the SHA-256 of a purpose label followed by
`UNBOTTLE_SECRET`. Secret files use their own label, `unbottle-secret-files:`
(tokens use `unbottle-token-encryption:`), so the key is never the same as any
other. Each version is also bound to its workspace, repository, path and
version number as authenticated data, so a stored copy moved to another path or
version doesn't decrypt.

Not encrypted, stored in the clear in the `secret_files` table: the path, size,
version, whether it is a removal, who wrote it with which token, and when. The
audit log holds paths and versions too.

## Backups and the server secret

A database backup made with `unbottle-server backup` contains the encrypted
contents and the metadata above. A copy of the database file alone can miss
recent versions that are still in its write-ahead log (`unbottle.db-wal`);
use the backup command, or copy both while the server is stopped. Restoring
needs the same `UNBOTTLE_SECRET`.

If `UNBOTTLE_SECRET` is lost or changed, every secret file becomes unreadable:
reads answer `500 {"reason":"secret_file_undecryptable"}` with no content, and
there is no recovery from the server. Writers have to push the files again from
their own copies, which makes new versions under the new secret. There is no
rotation helper. Development mode uses a fixed, public key, so nothing stored
there is protected.

## Limits

| What | Limit |
| --- | --- |
| Size of one file | 1 MiB, enforced while the body is read |
| Secret files per repository (not removed) | 200 |
| Versions kept per path | 20 |
| Path | 4096 bytes, 255 per segment, as for changes |

A repository also keeps the full history of at most 200 removed paths (the
most recently removed), each with up to its last 20 versions; older removed
paths keep only their removal record.

## Not built

- Refusing ordinary content at a path that is registered as a secret file: a
  push, save or merge can still put a file with the same name into the
  repository. That needs a change to the push and save paths.
- Secret files per branch or per environment.
- Access lists per file; access is the repository's `write`.
- Token scopes, with a fresh sign-in when a secret-file scope is granted, so
  that a signed-in browser session can't create a token that reads them (see
  the limit above).
- Rotation helpers, and re-encryption under a new `UNBOTTLE_SECRET`.
- Any web screen. The web app gets no route that returns a value.
- Secret files for repositories mirrored from GitHub.
- Listing secret files through MCP.
- Secret files inside a change directory. A change directory sends what it
  contains to the server, so placing secrets there needs its own design: every
  way a file leaves that directory (save, watch, conflict resolution, the replay
  journal, nested checkouts) would have to keep a secret's bytes out. Until
  then, pull them next to the change directory.
