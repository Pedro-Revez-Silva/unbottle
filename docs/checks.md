# Checks

A **check** is what an agent or a tool says about one exact commit: a name, a
status, a one-line summary, optional Markdown details and a link, and optional
findings at specific lines (annotations). People see the checks for the commit
they are looking at on a PR's review page and on a change's page.

Checks are for anything that examines code: a test run, a gate, a reviewer
model, an agent clicking through a feature. The model knows nothing about any
particular process; the reporter picks the name and decides what it means.

Checks record results; they do not run anything. A branch's protection rule
can [require](#required-checks) some of them to have passed before the branch
moves; nothing else gates on them. See [what is not built](#not-built-yet).

## The model

A check belongs to a repository and an exact commit (the full 40-character ID).
Its fields:

| field | meaning |
|---|---|
| `name` | a stable key chosen by the reporter, such as `tests`, `gate`, `review/gpt` or `qa/login-flow` |
| `status` | `running`, `passed`, `failed`, `neutral` or `skipped` |
| `summary` | one line |
| `details` | optional Markdown, shown sanitized |
| `url` | optional `http` or `https` link to the full result |
| `startedAt`, `finishedAt` | RFC 3339 times. `running` has no `finishedAt` and defaults `startedAt` to now; any other status defaults `finishedAt` to now |
| `agent` | optional free-text label for the agent or tool, such as a model's name |
| `annotations` | optional findings, below |

The server adds `id`, `commit`, `reporter` (`{"id", "name"}`: the account that
reported it) and `reportedAt`.

An annotation has `path` (repository-relative), `startLine`, an optional
`endLine` (defaults to `startLine`), `side` (`right`, the default, for the new
version of the file; `left` for the old one, so a finding can sit on a deleted
line), `level` (`notice`, `warning` or `failure`), an optional one-line `title`
and a `message`.

### Reporting again replaces, and keeps history

The newest report for a commit and name is the current one. Reporting the same
name on the same commit again replaces it as current; the earlier reports stay
in that check's history, newest first. The normal sequence is a `running`
report when the work starts and a finished report when it ends. Reporting the
same name on another commit is a separate check.

### A check is about a commit, and commits move

A PR gets new revisions when its branch moves; a change gets a new head with
every save. A result is never shown as current for a commit other than the one
it was reported on.

- **Review page.** The checks for the revision shown are current. Results for
  earlier revisions of the PR are listed separately as earlier, with the
  revision they were for and how many revisions ago that was. Their findings are
  not drawn in the diff, since the lines may have moved; the list says how many
  there were.
- **Change page.** The same, for the change's current head and its earlier
  heads: each save and each sync is a head, back to the target commit the
  change was created on. The target branch's own history is not.
- When a name has a result on the current revision or head, the earlier results
  of that name are not repeated on the page; they stay available from the
  per-revision and per-head routes.
- A PR's revisions are counted by when each head was first seen. A head pushed
  again later keeps its first place.
- A check for any other commit is stored and can be read by commit.

A report is accepted for a commit the repository's store has, a commit of one
of its changes, or a head one of its PRs has had. Anything else answers `404`
with reason `commit_not_found`.

### A change under review

A [change under review](changes.md#review-of-a-change) has two kinds of commit:
- the change's own heads, one per save or sync, which the change page shows;
- the revisions its review captured, which the review page shows. A revision has
  the head's tree on the change's base, but it is a different commit.

An agent that tests a change under review reports against the review's
revision, so reviewers see the result on the review page for the revision they
are reading. The revision is the pull request's `headSha`, which is also
`review.revision.id` in the change's answer. When the agent tests a head that no
review has captured yet, it reports against the change's head, which the change
page shows. A result on one is not copied to the other: report on both when both
should show it. Updating the review captures a new revision, and results on the
earlier one show as earlier, as after any push.

For a [required check](#required-checks), either commit counts: the land
verifies that the change's head and the captured revision have the same tree
before it lands. Report against the revision, so reviewers see the result where
they read the change; the change's head counts too, for an agent that has not
asked for a review or does not know the revision.

## Required checks

A [branch protection rule](repository-hosting.md#branches-and-protection) of a
repository hosted by Unbottle can list up to 20 check names
(`requiredChecks`, each within the name limits below). An administrator sets
them where the other rules are set (REST, or the branch protection settings in
the web app); the change is audited as `repo.protection_updated`, as other rule
changes are. A `PUT` of a rule without `requiredChecks` keeps the names it has;
`[]` removes them. GitHub-linked repositories keep GitHub's own protection.

A required check is satisfied when its newest report on the commit that carries
exactly the content in question is `passed`. Nothing else counts: not `neutral`
or `skipped`, not `running`, not a result for an earlier revision or head, and
not a `passed` that a later report of the same name replaced. Where two commits
carry the same content (a reviewed change's head and its captured revision), the
newest report across both decides.

| the branch moves by | the commit that must carry the passed check |
|---|---|
| merging a pull request (merge commit, squash or fast-forward) | the pull request's current head, where approvals are counted |
| landing a change with an open review | the change's head or the review's captured revision |
| landing a change without a review | the change's head |
| a Git push, a bundle import, or creating a branch through the API | the new tip |

A rule that requires checks but neither a pull request nor approvals lets a
change land without a review once its checks have passed; a rule that also
requires a pull request or approvals keeps requiring the review. Creating a
branch that a rule with required checks matches needs them too, on the commit
it is created at. A commit can carry checks before it is on the branch (pushed
to another branch, or a change's head), so a push is satisfiable: report on the
commit, then push it.

As with approvals, checks are for the content that was examined, not for the
merged result: a merge or land onto a target that moved since is that content
merged onto the new tip.

**Decided where the branch moves.** The decision is made inside the transaction
that moves the branch, under the repository's ref lock: the one place every Git
push, bundle import, branch creation and native merge passes, and the land's own
transaction for a change (lands move the branch through the change queue). A
failing report committed a moment before that transaction starts refuses the
move. Merges and lands use the same evaluation as the status reads.

**What people and agents are told.** Each required check has exactly one state,
read on the exact content being merged, landed or pushed and on no other commit:
the status of its newest report there (`passed`, `running`, `failed`, `neutral`
or `skipped`), or `missing` when there is none. All the required names are read
in one statement, so a status is always a state that existed. Every refusal and
blocker is worded by one function from that list: "required checks have not
passed for the content of <commit>: tests (failed), lint (no passing result)",
where the commit is the one the caller asked to move, and each check has only
its name and state (`missing` reads "no passing result"). A sentence never says
which commit a report is on: reports are matched by content, so a pass or a
failure may sit on another commit with the same content. The commit of each
report is only in the structured `commit` field. The [checks list](#a-check-is-about-a-commit-and-commits-move)
keeps showing results on earlier revisions and heads with its own label; required
checks do not repeat or reinterpret them. The list is `requiredChecks`, each entry
`{"name", "state", "commit"}` (`commit` is the commit of the report, absent when
`missing`):
- a land answers `409 checks_required` with `rule`, `commit` and `requiredChecks`;
- a native merge answers `409 merge_blocked` with `blockers` and `requiredChecks`;
- a land of a reviewed change whose review is not ready answers
  `409 review_not_ready` with `requiredChecks` too;
- a bundle import or branch creation answers `409 checks_required` with
  `requiredChecks` (and per branch under `refs`); a Git push reports the
  checks and their states in the refused ref's message;
- before anyone tries: `native.requiredChecks` and a blocker in
  `GET /api/prs/{id}/status` (and the MCP tool `get_status`), `requiredChecks`
  and the blocker `checks_required` in a change's status (`get_change`,
  `unbottle change status`, the changes index), the merge and land dialogs and
  the change page. A merge or land refused for them lists each unmet one in the
  dialog, one line each and without the aggregate sentence, and reads the status
  again. A protection edit publishes a `protection` event, which refreshes open
  PR statuses and change pages. Without a rule that requires checks, every status,
  refusal and move is as it was before required checks existed. The PR status
  counts them on the head branch's tip when the
  branch moved and the pull request has not been refreshed yet, with a blocker
  saying so; for a pull request that reviews a change whose review is outdated,
  on the change's head.

The protection rule is changed only by someone who is still an administrator
when the change is stored: the grant is checked again in the transaction that
writes it.

### Who may report a required check

Unchanged by required checks: anyone with `write` on the repository can report
any check on any of its commits, so an author's own agent can satisfy a required
check. A required check today proves that someone with write access reported it
passed on that commit, and no more. Restricting who may report a required check,
and token scopes, are in the [backlog](backlog.md).

## Access

- Reporting needs `write` on the repository (`403 forbidden` below that). For a
  repository whose access Unbottle grants, the grant is checked again when the
  report is stored, so a report that arrives after a revocation is refused. If
  the repository's authority changed between the request and the write, the
  report answers `409 access_changed`; report again.
- Reading follows what the checks are shown on: a PR's checks need access to
  the PR, a change's checks need access to the change (and changes turned on),
  and the commit routes need `read` on the repository in the full view.
- Checks are invisible to the published and public audiences: someone who can
  only see a repository's published branches gets the same `404` as for a
  repository that does not exist, and anonymous callers never reach the API.

A report sends one `checks` event on the repository's event stream to everyone
who can see the repository; open review and change pages refetch their checks.

## Limits

| limit | value |
|---|---|
| `name` | 1 to 100 characters of letters, digits and `. _ : / -`, starting with a letter or digit |
| `summary`, `agent` | one line, at most 300 and 100 bytes |
| `details` | at most 16 KiB of UTF-8 |
| `url` | at most 2048 bytes |
| annotations per report | 100 |
| annotations per commit | 1,000 across the current report of every name; a report past that answers `409 too_many_annotations` |
| annotation `title` | one line, at most 200 bytes |
| annotation `message` | 1 to 4096 bytes |
| request body | 1 MiB; unknown fields are refused |
| reports kept per commit and name | the newest 20; older ones are deleted |
| names per commit | 200; a report of a new name past that answers `409 too_many_checks` |
| revisions or heads listed for a PR or a change | 100 |

An invalid field answers `400 invalid_input` with the field in `field` (for
example `annotations[1].endLine`). Reads apply the same bounds, including the
name rules for a history read.

## REST

### Report a check

`POST /api/repos/{repo}/checks`

```json
{
  "commit": "8f2c3e1d9a4b5c6d7e8f90123456789abcdef012",
  "name": "tests",
  "status": "failed",
  "summary": "2 of 14 tests failed",
  "details": "Ran `bun test`.",
  "url": "https://ci.example/runs/42",
  "agent": "qa-bot",
  "annotations": [
    {"path": "src/app.ts", "startLine": 1, "level": "failure", "title": "Version", "message": "The bumped version has no test"},
    {"path": "src/app.ts", "startLine": 3, "endLine": 4, "level": "warning", "message": "These limits are never checked"},
    {"path": "src/old.ts", "startLine": 2, "side": "left", "level": "notice", "message": "This deleted guard was the only check"}
  ]
}
```

answers `201` with the report as stored (defaults filled in).

### Read checks

| route | answer |
|---|---|
| `GET /api/repos/{repo}/checks?commit=SHA` | `{"commit", "checks": [current report per name], "truncated"}` |
| `GET /api/repos/{repo}/checks/history?commit=SHA&name=N` | `{"commit", "name", "current", "history": [newest first, current included]}`, or `404 check_not_found` |
| `GET /api/prs/{id}/checks` | `{"headSha", "revisions": [set, …]}` |
| `GET /api/repos/{repo}/changes/{change}/checks` | `{"head", "heads": [set, …], "view": […]}` |

A set is `{"commit", "current", "ago", "checks"}`: the current revision or head
first (`current: true`, `ago: 0`, present even with no checks), then earlier
ones that have checks, newest first, `ago` counting revisions or heads back.
Every report has `annotationCount`; reports in an earlier set carry an empty
`annotations` list and empty `details` (read them by commit). A change's `view` is what its page
shows: one check per name, the newest across the sets, in the shape below.

### On the review page

`GET /api/prs/{id}/status` already carries a PR's checks in the shape the page
consumes from GitHub. Unbottle's checks are added to the same `checks` list, so
there is one code path for both. Each entry has `source` (`github` or
`unbottle`). Unbottle entries also have `commitSha`, `reporter`, `agent` and
`details`; an earlier one has `revisionsAgo` and `annotationCount`, and no
`annotations` or `details` (read them by commit). The status's `checkSummary` counts only current checks, and
only GitHub's failing checks block a merge. For a PR on GitHub the page shows
both sources together and labels each row GitHub or Unbottle.

The PR's agent context (`get_pr_context`, `unbottle pr context`) lists results
for earlier revisions as earlier, with their revision, never as failures of the
current one.

## MCP tools

Each tool runs the REST handler with the caller's identity, so access, limits
and answers are the same.

| tool | arguments | answer |
|---|---|---|
| `report_check` | `repo`, `commit`, `name`, `status`, `summary`?, `details`?, `url`?, `startedAt`?, `finishedAt`?, `agent`?, `annotations`? | the report |
| `list_checks` | `repo`, `commit` | the commit's current checks |
| `get_check` | `repo`, `commit`, `name` | current and history |
| `list_pr_checks` | `pr` | per revision |
| `list_change_checks` | `repo`, `change` | per head |

## CLI

```sh
unbottle check report -repo atlas -commit 8f2c3e1… -name tests -status running -agent qa-bot
unbottle check report -repo atlas -commit 8f2c3e1… -name tests -status failed \
  -summary "2 of 14 tests failed" -details-file report.md -annotations findings.json
unbottle check list -repo atlas -commit 8f2c3e1…
unbottle check list -pr 12
```

`-annotations` names a JSON file holding a list of annotations as above.
`-details` takes the Markdown inline instead of `-details-file`. Add `-json` for
the server's answer.

Inside a [change directory](changes.md#working-from-a-directory) or any folder
below it (or with `-dir D`), the server, repository and commit default to that
directory's change and the head it reflects, so an agent working there reports
with just a name and a status. Without `-dir`, a `-repo` naming another
repository ignores the directory; with `-dir`, it is refused.

```sh
unbottle check report -name tests -status passed -summary "14 tests passed"
unbottle check list
```

`check list` in a change directory lists the change's checks per head, and says
so when the directory reflects an older head than the change's current one
(`-json` adds `directoryHead`). `-json` prints the server's answer unchanged.

## Web

- **Review page.** The checks pill in the review bar counts the current
  revision's checks (`2/3 checks · 1 failing`) and adds `· N earlier` when
  earlier revisions have results. Its list shows current checks first, then
  "Earlier revisions, not this one" with the revision and how long ago. A
  check's findings and details open under it. Current findings are drawn in the
  diff at their lines: the last line of a range, the old side for `left`, the
  old path of a renamed file for `left`. A finding on a path the diff does not
  contain stays in the list and is not drawn.
  In a comparison since an earlier push the findings are listed, not drawn, as
  GitHub's are. The pill and the findings follow the head of the diff on screen:
  while the page still shows an earlier head than the server's, results for the
  newer head are not drawn on it. A line comment sends `expectedHeadSha`, the
  head of the diff it was written on, and a PR that has moved since answers
  `409 head_changed` instead of saving it against lines it was not written on.
- **Change page.** A Checks section with the same list, for heads, and the
  current head's findings in the change's diff.
- Both update live when a check is reported.

## Not built yet

- No restriction on who reports a required check (see
  [who may report](#who-may-report-a-required-check)), and no other gating than
  required checks.
- No runner: Unbottle runs nothing; agents and tools report what they ran.
- No link from a check to scenarios or recorded evidence.
- No deleting a check, other than the history limit and deleting the
  repository.
