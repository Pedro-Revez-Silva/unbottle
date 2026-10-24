# ffmpeg and ffprobe for the browser tests, from Alpine's packages like the Go CI image and
# the production image. deploy/ci/media-tool.sh runs them; nothing else is installed.
FROM alpine:3.24
RUN apk add --no-cache ffmpeg
