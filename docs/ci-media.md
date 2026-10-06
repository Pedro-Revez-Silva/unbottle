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
