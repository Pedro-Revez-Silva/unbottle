#!/bin/sh
# Runs ffmpeg or ffprobe, chosen by the name this script is called as, in the
# unbottle:ci-media image (deploy/ci/media.Dockerfile). The browser job links both names to
# this script on PATH, so the test server and the specs call it like the real tools.
#
# The container has no network and runs as the caller. It sees only this checkout and
# $TMPDIR, at the same paths, so absolute file arguments work unchanged. The checkout is
# found from this script's own path: the test fixture drops UNBOTTLE_* and GITHUB_*
# variables from the server's environment.
set -eu
tool=$(basename "$0")
case "$tool" in
  ffmpeg | ffprobe) ;;
  *) echo "media-tool.sh: link it as ffmpeg or ffprobe" >&2; exit 64 ;;
esac
root=$(cd "$(dirname "$(readlink -f "$0")")/../.." && pwd -P)
# Docker options are prepended in front of the image; the tool's own arguments stay last.
set -- --entrypoint "$tool" unbottle:ci-media "$@"
set -- --mount "type=bind,src=$root,dst=$root" "$@"
if [ -n "${TMPDIR:-}" ]; then
  tmp=$(cd "$TMPDIR" && pwd -P)
  case "$tmp/" in
    "$root"/*) ;;
    *) set -- --mount "type=bind,src=$tmp,dst=$tmp" --env "TMPDIR=$tmp" "$@" ;;
  esac
fi
exec docker run --rm --network none --user "$(id -u):$(id -g)" --workdir "$(pwd -P)" "$@"
