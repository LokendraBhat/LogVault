# ─────────────────────────────────────────────
# Stage 1: Build — golang:alpine (build only)
# ─────────────────────────────────────────────
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder

# TARGETARCH is set by Docker (amd64, arm64); VERSION is shown to MCP clients
ARG TARGETARCH
ARG VERSION=dev

WORKDIR /build

# Copy source and build a fully static binary (CGO disabled)
COPY app/ .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH \
    go build -ldflags="-w -s -X main.appVersion=$VERSION" -o logvault .

# ─────────────────────────────────────────────
# Stage 2: Runtime — scratch (zero OS overhead)
# ─────────────────────────────────────────────
FROM scratch

# Copy CA certificates from builder so HTTPS works if needed
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/

# Copy the compiled binary
COPY --from=builder /build/logvault /logvault

# The logs directory will be mounted here at runtime
VOLUME ["/app/logs"]

EXPOSE 8080

# Run as a non-root user (65532:65532). Mounted logs must be readable by this UID.
USER 65532:65532

ENTRYPOINT ["/logvault"]
