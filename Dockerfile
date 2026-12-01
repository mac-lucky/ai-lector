ARG GO_VERSION=1.27.4

FROM golang:${GO_VERSION}-alpine AS builder

ARG VERSION=dev
ARG COMMIT_SHA=unknown
ARG BUILD_DATE=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal
# -trimpath for reproducible builds; -s -w drops the symbol table/DWARF.
# Build metadata is injected into the var block in cmd/ai-lector/main.go.
# Pure Go throughout (the speech detector included), so a static binary.
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT_SHA} -X main.buildDate=${BUILD_DATE}" \
    -o /ai-lector ./cmd/ai-lector

# Alpine rather than distroless: the tool drives ffmpeg (probe, decode,
# atempo, AAC encode, remux), and alpine's ffmpeg has all of it.
FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf

ARG VERSION=dev
ARG COMMIT_SHA=unknown
ARG BUILD_DATE=unknown

LABEL org.opencontainers.image.title="ai-lector" \
      org.opencontainers.image.description="Adds a lektor voice-over track, read from the subtitles, to every video without audio in its language" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT_SHA}" \
      org.opencontainers.image.created="${BUILD_DATE}" \
      org.opencontainers.image.source="https://github.com/mac-lucky/ai-lector" \
      org.opencontainers.image.licenses="MIT"

# apk upgrade first: the digest-pinned base can lag alpine security fixes.
# PKG_REFRESH is new on every CI build, so this RUN never comes from the layer cache.
ARG PKG_REFRESH
# hadolint ignore=DL3018
RUN apk upgrade --no-cache && apk add --no-cache ffmpeg

COPY --from=builder /ai-lector /usr/local/bin/ai-lector

# Runs as 99:100 (Unraid's nobody:users) so the sidecar tracks it writes into
# the media shares get the same owner as everything else there. /state and
# /tmp/ai-lector must be writable by whichever uid runs it.
RUN mkdir -p /state /tmp/ai-lector && chmod 0777 /state /tmp/ai-lector

USER 99:100

ENTRYPOINT ["/usr/local/bin/ai-lector"]
CMD ["run"]
