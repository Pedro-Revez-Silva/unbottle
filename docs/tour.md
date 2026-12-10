# A tour of Unbottle

Unbottle is a place where many agents and people change one repository at the
same time. Work happens in **changes** rather than pull requests: each agent
edits files in its own directory, every save is answered at once with whether
it still merges and who else is touching the same files, and a change lands as
one ordinary Git commit once the checks its branch requires have passed.
Reviews are built for understanding a change quickly, repositories stay private
until a writer publishes an exact commit, and secret files never reach a
browser.

This tour takes about five minutes against a local demo with synthetic data.
You need two terminals: one runs the demo, the other follows the steps. Every
command below can be pasted into a shell as it is.

## Start the demo

You need Go, [Bun](https://bun.sh), Git and `curl`, in a POSIX shell with
`grep`, `head`, `cat` and `dirname`. Before it does anything else, `demo.sh`
checks that each of these is on your `PATH`; it doesn't check their versions.
In the first terminal, from the root of this repository:

```sh
deploy/demo/demo.sh up
```

This builds the server, the `unbottle` CLI and the web app, starts the server
with a fake GitHub and a fake identity provider on `127.0.0.1` (on free ports,
so it runs beside other servers), turns on changes, workspace-readable and
public repositories, secret files and the experimental Lab, and seeds the story
below through the CLI, the REST API and Git over HTTP. It refuses to listen on
anything but a loopback address.

Everything it writes, including the logs, goes into one directory,
`${XDG_CACHE_HOME:-$HOME/.cache}/unbottle-demo` unless you set
`UNBOTTLE_DEMO_DIR`, which it creates and refuses to reuse; the folder it goes
in must already exist. Outside that
directory a first run creates `web/node_modules` (installed with Bun, with
Vite's temporary files in `web/node_modules/.vite-temp`), and Go and Bun keep
their usual caches.

It ends by printing the address to open, the people you can be, and the
command that loads the CLI in a second terminal, then stays in the foreground.
Sign-in is a fake identity provider made for the demo: choose **Sign in to
Unbottle**, then click a person. Signing in as someone else replaces the
session in that browser; use a private window to be two people at once.

| person | who they are |
|---|---|
| `alice@acme.example` | Alice Martin, administrator of the repository `atlas` |
| `bob@acme.example` | Bob Rivera, writer; the CLI below acts as Bob |
| `carol@acme.example` | Carol Nguyen, writer |
| `dave@acme.example` | Dave Okafor, in the workspace with no grant on `atlas` |

In the second terminal, run the command the demo printed after "load the CLI as
Bob with", then move into the demo's scratch folder. For the default directory
that is:

```sh
. "${XDG_CACHE_HOME:-$HOME/.cache}/unbottle-demo/env.sh"
cd "$DEMO_WORK"
```

This puts the demo's `unbottle` on your `PATH` and signs the CLI in as Bob.

## 1. Many agents at once, with an answer about conflicts at once

In the browser, sign in as `bob@acme.example`, open **Repositories**, then
**atlas**, then **Changes**.

Twelve changes are open on `main`, from Bob and Carol: each is the work of an
agent in its own directory with `unbottle change`. `main` is protected by a rule
that requires a check named `tests` to have passed before anything lands on it,
so most of them say **Waiting for required checks**; one says **Ready to land**
(step 2 shows why). Two, "Give tide ranges in metres" and "Add spring tides to
the tide model", both edit `src/tides.ts`, and each says **overlaps 1 change**.
The **Overlapping** filter shows just those two, and **By file** groups the open
work by path. Open either one to see the other named under **Overlaps**.

Now be the thirteenth agent:

```sh
id=$(unbottle change create atlas -title "Show tide ranges for Penzance" -description "A range is never negative, whichever reading is higher." | grep -o 'ch_[a-z0-9]*' | head -n 1)
unbottle change checkout atlas "$id" penzance src/tides.ts
cat > penzance/src/tides.ts <<'EOF'
export type Tide = { port: string; high: number; low: number };

export function range(t: Tide) {
  return Math.abs(t.high - t.low);
}
EOF
unbottle change save penzance -m "Never negative"
```

The answer to the save says it merges cleanly onto `main`, that it can't land
yet because the required check `tests` has no passing result, and that it
overlaps both tide changes on `src/tides.ts`. Reload the Changes page: three
changes now overlap.

Why it matters: an agent learns that it is working on the same file as two
others at the moment it saves, not when a pull request fails to merge hours
later. No clone was made: apart from the CLI's own `.unbottle-change` folder,
the directory holds only the one repository file the agent asked for.

## 2. Understanding a change quickly

Go to **Inbox**, where each pull request is a card and the pills above the list
switch between your inbox and the open, merged, closed or all pull requests.
Open **Measure every river in kilometres**, Carol's change under review.

The review reads like a document. A single bar stays at the top, with the way
back to `atlas` on the left; on the right are **Media**, **Details** and
**Conversation**, which open the inspector, and a sun or moon that switches
between the dark and light themes. The page itself starts with a header that
scrolls away: which change this reviews and into which branch, the commit under
review, and the title in full. Below it is the dock, the strip that carries the
checks, **Review** and **Land…**. The dock sticks under the bar as you scroll
and names the chapter and file you are reading.

The first thing after the dock is the change's description, under
**Overview**, before any code; the walkthrough on the left orders the diff, and
each file is a card. The checks button in the dock reads **1/2 checks · 1
failing**: open it to see that `tests` passed and `survey-lint` failed, both on
the exact commit under review. The failure's finding, "Unchecked length", is
drawn in the diff under line 4 of `src/rivers.ts`, the line it is about. Because
`tests` passed on that commit, this is the change the Changes page called
**Ready to land**: `survey-lint` isn't a required check. If someone saved the
description while you were editing it, your Save doesn't overwrite theirs: the
editor keeps your text and shows both versions.

This change has no recording or diagram. When one has a video with chapters, or
a diagram whose steps name code, **Follow along in split view** puts the player
on a stage beside the diff: each chapter or step brings the lines it is about
into view, and Escape returns you to where you were reading.

The same checks from the CLI:

```sh
unbottle check list -repo atlas -pr 1
```

Why it matters: a reviewer reads why before what, and sees what an agent found
at the line it found it, for the commit they are looking at and no other.

## 3. Landing through the queue, once the required check passed

Try to land the change you made in step 1:

```sh
unbottle change land penzance
```

It is refused: `main is protected (main): required checks are not met: tests
(no passing result)`. A real agent would now run its tests; the next command
only reports a result, `passed`, on the exact commit its directory holds. Then
it lands again:

```sh
unbottle check report -dir penzance -name tests -status passed -summary "Tide tests passed" -agent test-runner
unbottle change land penzance
```

The second land goes through. Lands go through one queue per branch, so they
never race. Reload the Changes page: "Show tide ranges for Penzance" is under
**Recently landed**, and "Give tide ranges in metres", which changed the same
line, now says **Conflicts with main**; "Add spring tides to the tide model"
still merges.

A landed change is an ordinary Git commit. Clone the repository as Bob and look
at the newest commit:

```sh
unbottle repo clone atlas atlas-full
git -C atlas-full log -1
```

It has the change's title and description and an `Unbottle-Change:` trailer
naming the change.

Why it matters: a required check is satisfied when its newest report on the
commit that carries exactly the content in question is `passed`, so a land is
decided on the content the agent saved and checked; as with approvals, that
content is then merged onto the branch's tip as it is when the change lands.
Changes end as plain Git history, so every Git tool still works, and each
commit can be traced back to its change (and to its review, when one was asked
for).

## 4. Private until deliberately published

Alice made `atlas` public, which published `main` at the commit it was on then.
As Bob, open **Branches**: `main` says **published at** that commit, and
`field-notes`, a branch of unchecked notes, says **not published**. The header
has a **Public page** link.

Open the public page in a private browser window, with no session:

```sh
echo "$DEMO_PUBLIC_PAGE"
```

It shows `main` only, at the published commit and with the history before it:
your Penzance change from step 3 isn't there, because nobody has published
`main` again. Asking the public API for the private branch answers exactly as
for a branch that doesn't exist, and anyone can clone the published copy
without an account:

```sh
curl -s -o /dev/null -w '%{http_code}\n' "$UNBOTTLE_URL/api/public/repos/$DEMO_REPO_ID/tree?revision=field-notes"
git -c credential.helper= clone -q "$DEMO_PUBLIC_GIT" atlas-public
git -C atlas-public branch -r
```

The first command prints `404`; the clone has `main` and nothing else. In that
private window, sign in as `dave@acme.example`, a workspace member with no
grant: `atlas` is listed as a **published view** with the same branches, and
none of its changes.

Why it matters: nothing becomes readable by accident. A writer publishes an
exact commit, which makes that commit and its history readable; other branches
and later commits stay private.

## 5. Secrets that never reach a browser

```sh
unbottle secrets list atlas
unbottle secrets pull atlas secrets-copy
cat secrets-copy/config/.env
```

The list shows `config/.env`, its size, version and who pushed it (Alice, with
`unbottle secrets push`). Bob is a writer, so his token can pull it. Now ask
for it from the browser window where you are signed in as Bob (not Dave's), by
opening these two addresses:

```sh
echo "$UNBOTTLE_URL/api/repos/atlas/secret-files"
echo "$UNBOTTLE_URL/api/repos/atlas/secret-file?path=config/.env"
```

The first lists the name; the second answers `403` with `token_required`. The
web app has no screen for secret files: names can be listed with a session,
contents only with an API token.

Why it matters: credentials live beside the repository instead of in its
history, so publishing a commit can never publish a secret, and a browser
session never holds one.

## Stop the demo

Press Ctrl-C in the first terminal. On Ctrl-C, or when one of its steps fails
or one of its servers stops, the demo stops the servers it started and removes
its directory, with the tour's scratch folder in it. `web/node_modules` and the
Go and Bun caches stay.

If something of the demo is ever left behind, for example because the demo
itself was killed with `kill -9`, its servers keep running and its directory
stays. List them with
`pgrep -af unbottle-demo/bin/` (or the `bin` folder of your
`UNBOTTLE_DEMO_DIR`), stop them with `kill`, then remove the directory.

## Not built yet

This is a proof of concept. [The backlog](backlog.md) lists what is missing;
the largest gaps are:

- **A required check proves only that a writer reported it.** Anyone with write
  access can report any check on any commit, an agent included; there is no
  runner of its own and no restriction on who may report a required check.
- **Changes are edited only from a directory.** There is no editing, creating
  or syncing in the browser, a review shows a newer state only when the owner
  asks again, and every change is visible to everyone with full read access to
  the repository.
- **Secret files have no web screen and no token scopes.** Anyone holding a
  writer's browser session can create a token that reads them.
- **Public repositories can't be discovered.** There is no listing or search;
  a reader needs the ID, and public pages don't update while they are open.
- **No live deployment yet.** The GitHub pilot, the deployment and recovery
  rehearsal and broader browser coverage are still open, and the changes store
  has no clean-up of old objects.
