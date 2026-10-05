# syntax=docker/dockerfile:1

FROM oven/bun:1.4.2 AS web
WORKDIR /src/web
COPY web/package.json web/bun.lock ./
RUN bun install --frozen-lockfile
COPY web/ ./
RUN bunx tsc -b && bunx vite build

FROM golang:1.26.6-trixie AS go
WORKDIR /src
ENV CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download
COPY server/ server/
COPY cli/ cli/
RUN go build -trimpath -ldflags="-s -w" -o /out/lens-server ./server/cmd/lens \
 && go build -trimpath -ldflags="-s -w" -o /out/lens ./cli/cmd/lens

# Alpine keeps the image small: Debian's ffmpeg drags in X11, Mesa and Vulkan (~900 MB).
FROM alpine:3.24
RUN apk add --no-cache ca-certificates git ffmpeg tini \
 && addgroup -S -g 10001 lens \
 && adduser -S -D -H -u 10001 -G lens -h /data lens \
 && mkdir -p /data && chown lens:lens /data
COPY --from=go /out/lens-server /out/lens /usr/local/bin/
COPY --from=web /src/web/dist /srv/lens/web
ENV LENS_ADDR=0.0.0.0:7420 \
    LENS_DATA_DIR=/data \
    LENS_WEB_DIR=/srv/lens/web \
    HOME=/data
USER lens
WORKDIR /data
VOLUME /data
EXPOSE 7420
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s \
  CMD ["lens-server", "healthcheck"]
ENTRYPOINT ["/sbin/tini", "--"]
CMD ["lens-server"]
