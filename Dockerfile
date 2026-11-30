# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183

# Multi-stage build for Go messaging service
# Supports multi-platform builds (linux/amd64, linux/arm64)

# Stage 1: Build Go binary
FROM --platform=$BUILDPLATFORM golang:1.26 AS builder

WORKDIR /app

# Allow Go to download required toolchain version
ENV GOTOOLCHAIN=auto

# Copy go mod files
COPY go.mod go.sum ./

# Download dependencies with cache
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

# Copy source code
COPY . .

# Build arguments for version information and target platform
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
ARG TARGETOS
ARG TARGETARCH

# Build static binary with cache
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build \
    -ldflags="-w -s \
      -X 'github.com/astropods/messaging/internal/version.Version=${VERSION}' \
      -X 'github.com/astropods/messaging/internal/version.Commit=${COMMIT}' \
      -X 'github.com/astropods/messaging/internal/version.BuildDate=${BUILD_DATE}'" \
    -o messaging \
    ./cmd/server

# Stage 2: Runtime
FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e

# Install CA certificates for HTTPS
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates && rm -rf /var/lib/apt/lists/*

# Create non-root user
RUN groupadd -g 1000 astro && \
    useradd -u 1000 -g astro -s /bin/sh astro

WORKDIR /app

# Copy binary from builder
COPY --from=builder /app/messaging .

# Copy config (optional - can be overridden by env vars)

# Pre-create the shared data dir owned by the runtime user. In Kubernetes the
# volume mount + fsGroup govern ownership, but under docker compose a fresh named
# volume is seeded from the first mounting container's image — so owning /data
# here lets the non-root sidecar create the files API directory on the shared
# volume it shares with the agent.
RUN mkdir -p /data && chown -R astro:astro /app /data
USER astro

# Expose ports: 8080 (HTTP/SSE), 9090 (gRPC), 9091 (Prometheus metrics)
EXPOSE 8080 9090 9091

# Run the binary
CMD ["./messaging"]
