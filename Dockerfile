# syntax=docker/dockerfile:1

# ---- Builder ---------------------------------------------------------------
FROM golang:1.25-alpine AS builder

ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG TARGETVARIANT=""
ARG TAGS=""
ARG VERSION="dev"

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

# TARGETVARIANT carries the ARM version (v6, v7); Go wants it as GOARM=6/7 and
# only for 32-bit ARM. TAGS holds extra build tags, e.g. TAGS="-tags vthumb".
RUN set -eu; \
    export CGO_ENABLED=0 GOOS="$TARGETOS" GOARCH="$TARGETARCH"; \
    if [ "$TARGETARCH" = "arm" ] && [ -n "$TARGETVARIANT" ]; then \
      export GOARM="${TARGETVARIANT#v}"; \
    fi; \
    go build ${TAGS} -trimpath \
      -ldflags="-s -w -X main.version=${VERSION}" \
      -o /out/stainich ./cmd/stainich

# ---- Runtime ---------------------------------------------------------------
FROM alpine:3.21

ARG VERSION="dev"

LABEL org.opencontainers.image.title="stainich" \
      org.opencontainers.image.description="Self-hosted photo and video library in a single static Go binary, implementing the Immich HTTP API" \
      org.opencontainers.image.source="https://github.com/andreisugu/stainich" \
      org.opencontainers.image.licenses="AGPL-3.0-only" \
      org.opencontainers.image.version="${VERSION}"

RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -g 1000 -S stainich \
    && adduser -u 1000 -S -G stainich -h /data -s /sbin/nologin stainich \
    && mkdir -p /data /photos \
    && chown 1000:1000 /data /photos

COPY --from=builder /out/stainich /usr/local/bin/stainich

ENV STAINICH_LISTEN_ADDR=0.0.0.0:2283 \
    STAINICH_DATA_DIR=/data \
    STAINICH_STORAGE_PATH=/photos

USER 1000:1000

EXPOSE 2283

VOLUME ["/data", "/photos"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/usr/local/bin/stainich", "healthcheck"]

ENTRYPOINT ["/usr/local/bin/stainich"]
CMD ["serve"]
