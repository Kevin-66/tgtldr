# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /src
COPY app/go.mod app/go.sum* ./app/
WORKDIR /src/app
ENV CGO_ENABLED=0
RUN apk add --no-cache ca-certificates tzdata
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY app/ /src/app/
RUN --mount=type=cache,target=/root/.cache/go-build \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/tgtldr ./cmd/server

# Debian, not Alpine: the Antigravity CLI (agy), the model provider for agy:// base URLs, needs glibc. Google's
# installer checks the download against its manifest's SHA-512. agy can't update itself here (/usr/local/bin isn't
# the app user's); each image build brings the latest agy.
FROM debian:trixie-slim
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl \
 && curl -fsSL https://antigravity.google/cli/install.sh | HOME=/tmp/agy-install bash -s -- --dir /usr/local/bin \
 && /usr/local/bin/agy --version \
 && apt-get purge -y curl && apt-get autoremove -y \
 && rm -rf /var/lib/apt/lists/* /tmp/agy-install \
 && useradd --uid 10001 --no-create-home --home-dir /var/lib/tgtldr/agy --shell /usr/sbin/nologin tgtldr
WORKDIR /app
COPY --from=builder /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=builder /out/tgtldr /app/tgtldr
# agy keeps its sign-in under HOME, in the data volume; sign in once with `agy` in the container (KRAKEN.md).
ENV TGTLDR_HTTP_ADDR=:8080 \
    HOME=/var/lib/tgtldr/agy
USER 10001
EXPOSE 8080
CMD ["/app/tgtldr"]
