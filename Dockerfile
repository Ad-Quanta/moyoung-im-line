# syntax=docker/dockerfile:1.22

ARG DOCKER_HUB="docker.io"

FROM ${DOCKER_HUB}/golang:1.26-alpine3.23 AS builder

WORKDIR /build
ENV GOPATH=/go \
    GOMODCACHE=/go/pkg/mod \
    GOCACHE=/root/.cache/go-build

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY cmd ./cmd
COPY pkg ./pkg
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -o line-inbox ./cmd/line-inbox

FROM ${DOCKER_HUB}/alpine:3.23

RUN apk add --no-cache ffmpeg ca-certificates wget

COPY --from=builder /build/line-inbox /usr/bin/line-inbox
WORKDIR /data

ENTRYPOINT ["/usr/bin/line-inbox"]
CMD ["-config", "/data/line-inbox.yaml"]
