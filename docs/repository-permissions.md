# Repository permissions, hosted repositories and the GitHub bot

This page covers who can use a repository in Unbottle, how that is managed, and whose
GitHub credentials send review work to GitHub. It adds to [security.md](security.md),
which describes identity, tenants, sessions and revocation.

Status: implemented and covered by synthetic tests (Go: `server/internal/api/repo_permissions_test.go`,
`server/internal/db/migrate12_test.go`; browser: `web/e2e/repo-access.spec.ts`). It has not been
tested against a live WorkOS project or a live GitHub App.

## Three separate decisions

| Decision | Values | Who changes it | Default |
| --- | --- | --- | --- |
| **Authority**: who may access the repository | `github`: each person's own linked GitHub permission. `local`: grants made in Unbottle | A repository administrator, after typing the repository name to confirm | `github` for GitHub repositories, `local` for repositories hosted by Unbottle |
| **Grants** (local authority only) | `read`, `write`, `admin` per workspace member | Repository administrators | The person who switched the repository, or who created it, is its administrator |
| **Transport**: whose credentials copy review work to GitHub | `user`: each person's own linked account. `bot`: the server's GitHub App or bot token | A repository administrator, after typing the repository name to confirm | `user` |

Each decision is independent. The transport never grants access, and the bot's access to
GitHub never makes a repository visible to anyone. A WorkOS workspace role grants no
repository content either.

Existing deployments are unchanged until an administrator acts. Every repository keeps
GitHub permissions and user transport.

## Effective access

Access requires all of the following:

1. an active, recently verified membership of the repository's workspace, as described in [security.md](security.md);
2. one of these, depending on the repository's authority:
   - `github`: the caller's own linked GitHub account has permission, verified with GitHub. This is unchanged;
   - `local`: a `local` grant for the caller. No GitHub account is needed.

Reads need `read`. Changes need `write`. GitHub-style review actions need only `read`:
comments, reviews, viewed state, media and walkthrough proposals. Resolving a thread needs
`write` unless the caller started the thread or authored the PR. This is refused before
anything changes in Unbottle, whatever the transport. Access settings need `admin`.
Development mode still treats its single local user as an administrator of everything.

Local grants are read from the database on every check. They are not cached, so a
revocation applies to the next request, to live events and to queued work.

## Moving a GitHub repository to Unbottle permissions

`PUT /api/repos/{repo}/access/authority` with
`{"authority":"local","confirm":"<repo name>"}`. In the UI, use **Access → Switch to Unbottle permissions…**.

- The caller must be an administrator under the current authority. For a GitHub repository, that means the caller's own GitHub permission is `admin`. Write access, the WorkOS `admin` role and the bot's access do not qualify.
- One transaction switches the authority, removes the repository's GitHub-verified grants and makes the caller a local `admin`. From then on, other people need a grant, including GitHub collaborators.
- Switching back (`"authority":"github"`) needs a local administrator and the same confirmation. It removes every local grant, so a later switch starts again from the administrator who makes it. A repository can return to GitHub permissions only if it has a verified GitHub repository ID and no identity conflict.
- Both directions are audited as `repo.authority_changed`.

GitHub still enforces its own permissions, branch protection and required reviews for
anything Unbottle sends to GitHub. Local authority decides only who uses the repository in Unbottle.

## Managing grants

| Endpoint | Who | Notes |
| --- | --- | --- |
| `GET /api/repos/{repo}/access` | Anyone who can read the repository | Shows the authority, transport and the caller's permission. Administrators also see grants and workspace members |
| `PUT /api/repos/{repo}/access/grants/{userId}` `{"permission":"read\|write\|admin"}` | Repository admin | Only for local authority. The target must be an active member of this workspace |
| `DELETE /api/repos/{repo}/access/grants/{userId}` | Repository admin | Only for local authority |

- **No self-escalation:** only administrators can change grants.
- **Last administrator:** the last administrator who is still an active member can't be demoted or removed (`409`). Another administrator must be appointed first.
- **Membership:** grants can't name users outside the workspace or inactive users (`422`). When WorkOS ends someone's membership, their grants in that workspace are deleted, as before.
- **Effects:** every change is audited (`grant.local_set`, `grant.local_revoked`). Lists refresh across the workspace. The affected person's open pages receive an `access` event, reload their data, and drop a review they can no longer read without any click.

### Workspace administrators

People with the WorkOS role `admin` get these endpoints:

- `GET /api/admin/repos`: the workspace's repository inventory. It shows names, authority, transport, whether a repository is hosted, and the number of active administrators. It shows no content.
- `POST /api/admin/repos/{repo}/recover-admin` `{"userId":N,"confirm":"<repo>"}`: appoint an administrator for a local-authority repository that has no active administrator left. The appointee must be another active member, never the workspace administrator themselves. This never applies to a GitHub-permission repository. It is audited as `repo.admin_recovered`.

The Settings page shows the inventory and the audit-log download to workspace administrators.

## Repositories hosted by Unbottle

These repositories don't need GitHub. They suit members without a GitHub account and work that doesn't belong on GitHub.

- `POST /api/repos/native` `{"name":"notes"}` (UI: **Repositories → New repository hosted by Unbottle**; CLI: `unbottle repo create notes`) creates an empty bare repository. Any active member can create one and becomes its administrator in the same transaction. Its storage path is generated by the server under `store/`. Clients never name a path, URL or remote, so registration can't read server files or make the server fetch anything. Registering local paths through `POST /api/repos` is still possible only in loopback development mode.
- **Git transport:** clone, fetch and push through `/git/{repoId}.git` with a
  tenant-bound Unbottle API token. Reads need `read`; pushes need `write` and
  must satisfy branch protection. GitHub mirrors are not served by this endpoint.
- **Bundles:** `POST /api/repos/{repo}/bundle` takes a verified bundle (`write`
  needed, at most 512 MiB). The CLI equivalent is `unbottle repo push notes main
  my-branch`; the access page also has an upload. Only `refs/heads/*` are imported.
  Updates use the same policy as Git pushes, and a non-fast-forward needs explicit
  force and policy permission. Open PRs refresh; imports are audited.
- PRs, comments, reviews, walkthroughs, media and viewed state work as usual. Nothing is queued for GitHub.

Administrators manage default branches and protection; writers can merge native
PRs at their exact reviewed head when policy passes. See
[repository hosting](repository-hosting.md) for setup, rules and limits. Alternative
versioning remains phase three in [architecture.md](architecture.md).

## Bot transport

`PUT /api/repos/{repo}/access/transport` with `{"transport":"bot","confirm":"<repo>"}`.
This needs a repository administrator, a GitHub-linked repository and a GitHub App
installation or bot token that can reach it.

### What the bot does

- It copies PRs, comments, replies, edits, deletions, thread resolutions, reviews and reviewer, assignee and label changes. This lets members without GitHub, who have a local grant, take part in a GitHub-backed repository.
- Each copy starts with an attribution line: `<sub>Posted in Unbottle by Jane Doe (jdoe on GitHub) · Unbottle user 42</sub>` (`Reviewed` or `Opened` for reviews and PRs). The name is the display name or GitHub login, stripped of markup, mentions and emails. `Unbottle user N` is the stable local reference. Emails, tokens and secrets are never included. In Unbottle, the real local author, the authorization decision and the audit record remain authoritative. The GitHub author is only the transport author.

### What the bot never does

- **Verdicts:** the bot never casts a GitHub verdict. An Unbottle approval or change request is sent as a `COMMENT` review whose text states the local verdict, reviewed commit and reviewer: `verdict: approved at <sha> (an Unbottle review, not a GitHub approval)`. Bot copies therefore never count toward GitHub's required human reviews or branch protection. GitHub also refuses approval by a PR's author, and the bot is the author of PRs it opens. The fixture enforces that rule too. Unbottle's own review state keeps the real verdict.
- **Viewed files:** GitHub's per-user viewed state is personal and can't be impersonated. With bot transport, viewed state stays in Unbottle and is neither sent to nor read from GitHub.
- **Code-changing operations:** merges, auto-merge, suggestion commits and branch updates are never sent by the bot. They stay live operations with the caller's own linked GitHub account. They also need Unbottle `write` under the repository's authority. For local authority, that is the local grant; it can't be bypassed by having GitHub access alone. GitHub's own permission and branch protection apply on top. A member without GitHub can't run them.

### Saved work keeps its destination

When a change is saved, its queued job records its transport and the destination's
immutable GitHub repository ID.

- Changing the transport or relinking a GitHub account doesn't redirect work already saved.
- A change to an existing GitHub copy uses the credentials that own that copy (`github_via`), whatever the repository's transport is now:
  - a PR's title, description, state, reviewers and labels follow the PR's copy;
  - a comment's edit, deletion and resolution follow the comment's copy.

  A PR the bot opened is still edited and closed by the bot after switching back to user transport, so its author needs no GitHub account. PR changes held while a publication was withdrawn take the owner of the copy that the next publication creates.
- If an operator rebinds the repository to another GitHub repository, earlier jobs are blocked (`denied`) instead of being sent there. Jobs from before this version record the binding in effect at upgrade.

### Checks immediately before the bot sends

Each attempt, including retries and recovery after a restart, checks all of these again:

- the repository is still in the job's workspace;
- the actor is still an active member;
- the actor still has the permission the change needs under the repository's authority. For local authority this is the local grant, and their GitHub permission isn't required;
- the bot confirms that `owner/name` still resolves to the recorded repository ID.

A revocation blocks the job (`denied`). A missing bot installation leaves the job waiting with
a visible reason.

GitHub sees only the bot, so Unbottle applies GitHub's own limits locally. Resolving another
person's thread, editing another person's PR, or changing reviewers or labels needs `write`.
Publishing a PR always needs `write`.

### Inbound reconciliation

Pulls from GitHub recognise bot copies by their hidden marker. They remove the attribution
line, keep the local author, and never replace a review's local verdict with the bot's
`COMMENT` state. A copy adopted after an unknown outcome inherits its creating job's transport,
so later edits use the correct credentials.

## Ownership in the UI

PR detail responses include the current viewer's repository `permission`. Editing
PR text/metadata/walkthroughs, applying proposals and code-changing controls follow
write/admin permission; linking GitHub alone enables none of them. Native writers
can edit local review content without GitHub. Suggestion commits additionally need
a linked account and an open, published, writable PR branch. Resolve controls match
the server's thread-author, PR-author or writer rule. Server gates remain enforced
independently on every mutation.

PRs, comments, reviews and walkthrough proposals carry `authorId`, the author's stable account. Sync jobs carry `actorId`. Content no account owns has neither, such as an import from a GitHub account nobody linked.

The UI uses only these IDs and `/api/me`'s `userId` to decide what is yours:
- edit and delete controls on comments;
- the pending-comment count;
- the PR author's "Comment" button and disabled verdicts;
- retry on your own blocked sync work;
- the "sign in again" hint;
- "Withdraw" on your own walkthrough proposal.

It never matches by display name or login, and never matches a missing ID. Two members who share a name don't see each other's controls. The server still checks ownership and permission on every change.

## Per-user review state

Viewed hunks and "last reviewed" are keyed by stable local user ID.

- Previously, members without GitHub shared one empty key, and the state followed GitHub logins. Disconnecting or relinking GitHub, a login rename, or someone else taking an old login now moves nothing.
- An account claim merges the interim account into the claimed one: viewed hunks are combined, the newest last-reviewed head wins, the higher local grant wins, and queued per-user work is re-keyed.

### Migration 12

Migration 12 moves existing rows only where the current data supports one plausible owner. Exactly one account must record the login, and it must be an active account with a verified GitHub link. The account must also belong to the repository's workspace, or be a pre-WorkOS account. For "last reviewed", the review can't be older than that account's current GitHub link. In development tenants, rows move to the development account. Everything else is dropped, including the shared empty key, ambiguous or unknown logins and other workspaces. Kept and dropped counts are audited as `review_state.migrated`.

The schema holds no history of logins. A login renamed and reused by another account before
the upgrade can't be detected for viewed rows, which have no timestamp. The same limitation
applies to the authorship binding in migration 10. This state is for display only and grants
no access.

## Limitations

- Hosted repositories support authenticated Git smart HTTP, branch administration,
  protection and local PR merges; see [repository hosting](repository-hosting.md).
  Git is the only versioning backend, and native CI/required checks and SSH are
  not implemented.
- GitHub-backed merges, suggestion commits and branch updates still need the
  person's own GitHub account and permission, and are never sent by the bot.
- Ending a WorkOS membership deletes that person's local grants, as before. If they were a repository's last administrator, a workspace administrator must appoint someone else.
- With bot transport, GitHub shows every copy as written by the bot. People reading GitHub rely on the attribution line, and notifications and mentions on GitHub reach the bot, not the author.
- Nothing has been run against a live GitHub App. Installation-token scoping per repository is exercised only with the fixture's single bot token.
