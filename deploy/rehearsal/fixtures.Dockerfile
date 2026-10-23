# syntax=docker/dockerfile:1
# Test fixtures for deploy/rehearsal: the WorkOS and GitHub protocol fakes, built separately
# from the production image (they never ship in it). Build with the repository root as context:
#   docker build -f deploy/rehearsal/fixtures.Dockerfile -t unbottle-rehearsal-fixtures .
FROM golang:1.26.6-trixie AS build
WORKDIR /src
ENV CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download
COPY server/ server/
RUN go build -trimpath -o /out/unbottle-fakeworkos ./server/cmd/unbottle-fakeworkos \
 && go build -trimpath -o /out/unbottle-fakegh ./server/cmd/unbottle-fakegh

FROM alpine:3.24
COPY --from=build /out/ /usr/local/bin/
USER 65534:65534
