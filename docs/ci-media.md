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
| `PUT /api/media/{mid}/placement` | Show a comparison or diagram in the PR's Overview |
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

### Showing a diagram in the Overview

A diagram is placed the same way, and shares the row with placed comparisons in the order
they were placed. Reviewers step through it inline with the diagram's own controls (arrow
buttons, play, and one button per step), by mouse, touch or keyboard. The diagram's code is
loaded only when a placed diagram scrolls into view, so a review with no diagram placed, or
with the row folded on a phone, loads nothing more. A diagram with no steps is not shown.

In the Overview a step's code link moves the diff only when it lands exactly where it was
written:

- A link to a section goes to that section, if the walkthrough on screen has it.
- A link to a whole file opens that file, if it is in the changes shown.
- A link to a line is offered as **Go to path:line** only when the line is in the changes
  shown and Unbottle can confirm which code it points at. Unbottle doesn't record which push a
  step was written against, so it confirms the line only when the file is the same at the
  head on screen as at every push it recorded for the PR where the file existed. Otherwise
  the step says why the line isn't offered (the file differs between pushes, the latest push
  hasn't been checked yet, the check couldn't run, or the line isn't in the changes shown)
  and still offers to open the file when it is shown. Following a step never moves the diff
  by itself in the Overview; the media panel's **Follow along in code** works as before.

In `GET /api/prs/{id}/media`, a placed diagram carries `pinnedSteps`, the indexes of steps
whose line link Unbottle confirmed for the head named by `Unbottle-Checked-Head`, for example
`"pinnedSteps": [0, 2]`. It is left out when the check couldn't run (a recorded push missing
from the mirror, or more than 4096 file lookups); other media never carry it.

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
