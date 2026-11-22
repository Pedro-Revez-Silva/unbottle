FROM golang:1.26.6-alpine3.24
RUN apk add --no-cache git ffmpeg build-base \
 && addgroup -S -g 10001 unbottle \
 && adduser -S -D -H -u 10001 -G unbottle -h /work unbottle \
 && mkdir -p /src /work /cache /scratch \
 && chown 10001:10001 /src /work /cache /scratch
ENV HOME=/work GOCACHE=/cache/go-build GOPATH=/cache/go TMPDIR=/scratch CGO_ENABLED=1
WORKDIR /src
COPY --chown=10001:10001 go.mod go.sum ./
COPY --chown=10001:10001 server/ server/
COPY --chown=10001:10001 cli/ cli/
COPY --chown=10001:10001 deploy/ci/go-test.sh deploy/ci/
COPY --chown=10001:10001 deploy/compose.yml deploy/.env.example deploy/
USER 10001:10001
ARG GO_TESTS=all
RUN sh deploy/ci/go-test.sh $GO_TESTS
