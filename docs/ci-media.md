# Media from CI

CI jobs can attach screenshots, recordings and before/after comparisons to a PR. They
authenticate with an Unbottle API token created under **Settings → API tokens**; the token acts
as the user who created it, and uploading needs read access to the repository (the same as
commenting).

## Endpoints

| Request | Purpose |
|---|---|
| `POST /api/prs/{id}/media` | Upload to an Unbottle PR by id |
| `POST /api/repos/{repo}/media?branch=<head ref>` | Upload to the open PR for a branch |
| `POST /api/repos/{repo}/media?pr=<GitHub PR number>` | Upload to a PR by its GitHub number |
| `POST /api/prs/{id}/compare` | Before/after image comparison |
| `GET /api/prs/{id}/media/search?q=` | Search video transcripts |
| `GET /api/media/{mid}/transcript` | Transcript segments as JSON |
| `GET /media/{mid}/captions.vtt` | Transcript as a WebVTT caption track |
| `PUT /api/media/{mid}/placement` | Show a comparison, diagram or video in the PR's Overview |
| `DELETE /api/media/{mid}/placement` | Take it out of the Overview |

`{repo}` is the repository's name in Unbottle (see `unbottle repo add`, usually the GitHub repo
name). A PR opened on github.com that Unbottle hasn't imported yet is imported on the first upload.

Uploads are `multipart/form-data` with one or more files plus optional fields, which apply
to every file in the request. Each can also be given as a query parameter.

- `title`: display title (default: the file name).
- `group`: groups related uploads, such as `playwright run 123`. The media panel shows a
  group as one collapsed entry with a count.
- `commit`: the SHA the media was produced for. It must be a commit of the PR, either on its
  current head or on an earlier push. Media is flagged stale when files change after that
  commit. Without it, media is tied to the PR's head when uploaded. If CI finishes before
  Unbottle has seen the push, Unbottle fetches once before rejecting the commit.

Errors: `404` for an unknown or inaccessible repo or PR, `422` for a commit that isn't part of
the PR, and `415` for unsupported file types.

### Comparisons

Send either JSON with two images already attached to the PR,
`{"before": 12, "after": 13, "title": "Header"}`, or multipart with `before` and `after`
files plus optional `title`, `group` and `commit`. Unbottle shows the result as a slider:
drag it, or use the arrow keys, to wipe between the two images.

### Showing a comparison in the Overview

Someone with write access to the repository can place a comparison in the PR's Overview with
`PUT /api/media/{mid}/placement` and `{"place": "overview"}`, or with **Show in Overview** in
the media panel. Reviewers then use its slider without opening the panel. Placed comparisons
are listed in the order they were placed; placing one again keeps its position, and
`DELETE` takes it out. Only comparisons of two still PNG, JPEG or WebP images can be placed,
only in the Overview (`422` and `400` otherwise); a GIF, an animated PNG or an animated WebP
would play on every visit. Deleting the media removes its placement. In `GET /api/prs/{id}/media`, placed
items carry `placement` (`{"place": "overview", "position": 1}`); other items omit it. When
the server could check every item's `stale` against the PR's code, the list carries the
header `Unbottle-Checked-Head` with the head it checked against; otherwise it leaves the
header out.

The Overview shows the comparison with its slider, and the media's own warning when code it
points at changed after it was attached. It appears once the list was checked against the
head on screen. When the head on screen and the checked head differ it reads the list
again, says it is checking until that read returns, and says it couldn't check if they still
differ or the read fails; **Refresh** tries again. Placed comparisons share one row that scrolls sideways, so
more of them don't push the diff further down. On a screen 560 px wide or narrower the row
starts folded behind one control in the Overview heading, such as "⚠ 3 comparisons", which
opens and closes it; while folded, the Overview takes no more height than with nothing placed
and the comparison images are not fetched. Chapters set on a
comparison are not offered as code links: following one exactly needs the revision each link
was written against, which Unbottle does not record. Video and diagram links in the media
panel work as before.

The placement request answers with the placement itself, `{"place": "overview", "position": 1}`.

### Showing a comparison in a walkthrough section

A comparison can also be placed in one section of an authored walkthrough, with
`PUT /api/media/{mid}/section-placement` and `{"sectionId": 12}` (the section's `id` from
`GET /api/prs/{id}/walkthrough`), or with **Place in section** in the media panel. The diff
then shows it right after that section's explanation and before its code, as a closed
disclosure such as "Before/after: Sign-in button". Reviewers open it by mouse, touch or
keyboard and use the slider there; its images are fetched only once it is opened, and a PR
or section with nothing placed shows nothing new. Only still comparisons and diagrams (see
below) can be placed in a section (`422` otherwise), and only in a section of the same PR
(`409` otherwise). The request answers with the placement, `{"sectionId": 12, "position": 1}`.

A section placement is separate from the Overview placement: an item can be in the Overview
and in one section at once, and the `/placement` requests above are unchanged. The media list
reports it as its own field, `"sectionPlacement": {"sectionId": 12, "position": 1}`, next to
`placement`. Placing an item in a second section answers `409` until it is removed from the
first. It is removed with `DELETE /api/media/{mid}/section-placement?sectionId=12`, naming the
section the writer saw; if the item has been placed elsewhere since, the request answers
`409` and changes nothing. A server from before section placements answers these routes with
`404`, so a page left open across a rollback cannot remove anything else.

The placement follows the section, not its title or position: Unbottle never gives a
removed section's id to another section. Editing a section's title, explanation or hunks,
or moving it, keeps the comparison in it. Deleting the section, accepting a walkthrough
proposal (which replaces every section) or returning to the automatic walkthrough leaves
`"sectionPlacement": {"position": 1}` with no `sectionId`: the diff shows nothing, and the
media panel says the section was removed and offers to place it again or to clear it with
`sectionId=0`. A new section never takes over that evidence, even with the same title.

### Showing a diagram in the Overview

A diagram is placed the same way, and shares the row with placed comparisons in the order
they were placed. Reviewers step through it inline with the diagram's own controls (arrow
buttons, play, and one button per step), by mouse, touch or keyboard. The Overview loads the
diagram code only when a placed diagram scrolls into view, so with no diagram placed, or with
the row folded on a phone, it loads nothing more. A diagram with no steps is not shown. When
a diagram loses steps while a reader is on a later one, the player moves to its last step.

In the Overview, stepping never moves the diff by itself, and a step's link is offered only
where its target can be established:

- A link to a whole file opens that file, if it is in the changes shown.
- A link to a walkthrough section is not offered as a jump. A step written before Unbottle
  stopped reusing removed sections' ids can name a newer section, and the section may have
  been rewritten since, so the Overview can't confirm the section is the one the step was
  written for; the step says so.
- A link to a line is not offered as a jump. Unbottle doesn't record which version of the
  code, or which side of a diff, a step's line was written against, so the step says so and
  offers to open the file instead when it is in the changes shown. In the media panel,
  **Follow along in code** works as before.

Where a step's file isn't in the changes shown, for example in a range with no changes or
while the walkthrough can't be read, a whole-file step says so, and neither it nor a line step
offers a button.

The media panel is unchanged: as with a placed comparison, it still opens on its first item,
so a placed diagram that is the first item is also shown there, with its own player.

The media list is unchanged; the placement request accepts diagrams as well as comparisons,
and videos as described below.

### Showing a diagram in a walkthrough section

A diagram is placed in a section the same way as a comparison, with the same request, rights,
`409` answers and behaviour when its section is edited, moved or removed. It shares the
section's disclosure with any comparison placed there, in placement order, and the disclosure
reads "Diagram: Request flow", or for several items "1 comparison, 1 diagram". While the
disclosure is closed the diagram is neither drawn nor is its code fetched. Opened, reviewers
step through it with the same controls as in the Overview, and stepping never moves the diff.
A diagram with no steps is not shown.

Its step links follow the Overview's rules, scoped to the section it is placed in:

- A link to a whole file opens that file's part in this section, so a file that several
  sections show opens where the diagram is. If only other sections show the file, the step
  says it isn't in this section's changes and offers no button.
- A link to a line or to a walkthrough section is never a jump, for the reasons above; a
  line step offers to open its file in this section when this section shows it.

### Showing a video in the Overview

A video is placed the same way once it has finished processing; while it is still processing,
or if processing failed, placement answers `422` ("a video can be placed in the Overview once
it has finished processing"). Images and HTML reports still get `422`. A placed video shares
the row with placed comparisons and diagrams in placement order, and the phone fold names it
("1 comparison, 1 video").

Reviewers play it inline with the browser's own video controls, also on a phone, where it
doesn't switch to full screen; it never plays by itself. Its player is drawn only once it
scrolls near the screen (or, on a phone, once the fold is opened), when it fetches its poster
image. It fetches no video data until it is played, and its caption track is added only once
playback is first requested, including captions that become ready later. The browser then
shows them as its caption preferences allow, and the player's own menu can turn them on or
off. Its transcript stays in the media panel. Playing it pauses any other video on the page,
such as the same video in the media panel, which is drawn there too when the panel is open and
it is the panel's selected or first item, as a placed comparison or diagram is; while the panel
is hidden its player is not mounted, and when open it also defers video data and captions until
playback is requested.

Each chapter is a button that moves the video to its start and plays it; a chapter never moves
the diff by itself. Under the player, the chapter being played offers a link only where its
target can be established, by the same rules as a placed diagram's steps: a whole file opens if
it is in the changes shown, while a section or a line is never a jump and the chapter says why,
offering a line chapter's file instead when it is shown. A push that changes a file a chapter
names (or, for a video none of whose chapters names a file, any file in the PR) shows the
media's warning inline.
In the media panel, chapters and **Follow along in code** work as before.

## GitHub Actions

Add `UNBOTTLE_URL` as a repository variable and `UNBOTTLE_TOKEN` as a secret.

### With curl

```yaml
- name: Playwright
  run: npx playwright test
  continue-on-error: true
  id: e2e

- name: Upload Playwright media to Unbottle
  if: always() && github.event_name == 'pull_request'
  env:
    UNBOTTLE_URL: ${{ vars.UNBOTTLE_URL }}
    UNBOTTLE_TOKEN: ${{ secrets.UNBOTTLE_TOKEN }}
  run: |
    args=()
    while IFS= read -r -d '' f; do args+=(-F "file=@$f"); done \
      < <(find test-results \( -name '*.webm' -o -name '*.png' \) -print0)
    [ ${#args[@]} -gt 0 ] || exit 0
    curl --fail-with-body -sS \
      -H "Authorization: Bearer $UNBOTTLE_TOKEN" \
      -F "group=playwright run ${{ github.run_number }}" \
      -F "commit=${{ github.event.pull_request.head.sha }}" \
      "${args[@]}" \
      "$UNBOTTLE_URL/api/repos/${{ github.event.repository.name }}/media?pr=${{ github.event.pull_request.number }}"
```

Use `github.event.pull_request.head.sha` rather than `github.sha`, which is a temporary
merge commit on `pull_request` events and isn't part of the PR.

### With the CLI

```yaml
- name: Upload Playwright media to Unbottle
  if: always() && github.event_name == 'pull_request'
  env:
    UNBOTTLE_URL: ${{ vars.UNBOTTLE_URL }}
    UNBOTTLE_TOKEN: ${{ secrets.UNBOTTLE_TOKEN }}
  run: |
    # Or download a prebuilt unbottle binary.
    go install github.com/Pedro-Revez-Silva/unbottle/cli/cmd/unbottle@latest
    find test-results \( -name '*.webm' -o -name '*.png' \) -print0 | xargs -0 -r \
      unbottle media add -repo ${{ github.event.repository.name }} \
        -github-pr ${{ github.event.pull_request.number }} \
        -commit ${{ github.event.pull_request.head.sha }} \
        -group "playwright run ${{ github.run_number }}"
```

`-branch ${{ github.head_ref }}` works in place of `-github-pr` for workflows triggered by
`push`.

Enable recordings in `playwright.config.ts` with
`use: { video: "retain-on-failure", screenshot: "only-on-failure" }`, or use `"on"` to
record every test.

## Transcripts

Set `UNBOTTLE_TRANSCRIBE_CMD` to a shell command template and Unbottle transcribes every uploaded
video after transcoding. The audio is first extracted as 16 kHz mono WAV.

| Placeholder | Value |
|---|---|
| `{in}` | the WAV file |
| `{out}` | output path without extension, inside an empty directory |
| `{dir}` | that directory |

The command must write a `.vtt`, `.srt` or whisper `.json` file into that directory, or print
VTT/SRT to standard output. For example, with
[whisper.cpp](https://github.com/ggml-org/whisper.cpp):

```sh
UNBOTTLE_TRANSCRIBE_CMD='whisper-cli -m /models/ggml-base.en.bin -ovtt -of {out} {in}'
```

With openai-whisper, use `whisper {in} --model base --output_format vtt --output_dir {dir}`.

Unbottle does not ship a speech-to-text model. The video becomes playable before transcription
finishes. If transcription fails, the error is shown under the video and the video itself is
unaffected. Videos without an audio track are skipped.

Transcripts appear as captions and as a transcript panel under the player; clicking a line
seeks there. The media panel can search transcripts using SQLite FTS5: each word is matched
as a prefix, and all words must match. Agent context (`unbottle pr context`) includes
transcripts as timestamped lines, capped at about 6 KB in total. The rest is available from
`/api/media/{mid}/transcript`.
