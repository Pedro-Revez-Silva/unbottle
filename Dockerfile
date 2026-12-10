# syntax=docker/dockerfile:1

FROM oven/bun:1.4.5 AS web
WORKDIR /src/web
COPY web/package.json web/bun.lock ./
RUN bun install --frozen-lockfile
COPY web/ ./
RUN bunx tsc -b && bunx vite build && chmod -R a+rX /src/web/dist

FROM golang:1.26.6-trixie AS go
WORKDIR /src
ENV CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download
COPY server/ server/
COPY cli/ cli/
RUN go build -trimpath -ldflags="-s -w" -o /out/unbottle-server ./server/cmd/unbottle \
 && go build -trimpath -ldflags="-s -w" -o /out/unbottle ./cli/cmd/unbottle

# Alpine keeps the image small: Debian's ffmpeg drags in X11, Mesa and Vulkan (~900 MB).
FROM alpine:3.24
RUN apk add --no-cache ca-certificates git ffmpeg tini \
 && addgroup -S -g 10001 unbottle \
 && adduser -S -D -H -u 10001 -G unbottle -h /data unbottle \
 && mkdir -p /data && chown unbottle:unbottle /data
COPY --from=go /out/unbottle-server /out/unbottle /usr/local/bin/
RUN ln -s unbottle /usr/local/bin/ub
COPY --from=web /src/web/dist /srv/unbottle/web
ENV UNBOTTLE_ADDR=0.0.0.0:7420 \
    UNBOTTLE_DATA_DIR=/data \
    UNBOTTLE_WEB_DIR=/srv/unbottle/web \
    HOME=/data
USER unbottle
WORKDIR /data
VOLUME /data
EXPOSE 7420
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s \
  CMD ["unbottle-server", "healthcheck"]
ENTRYPOINT ["/sbin/tini", "--"]
CMD ["unbottle-server"]
