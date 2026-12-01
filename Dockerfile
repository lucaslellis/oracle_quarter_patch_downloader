# Multi-stage build: compile the static Go binary, ship it on scratch.
# Builder pins go1.25 (the go.mod floor) so the shipped binary never
# depends on a newer toolchain than CI enforces.
FROM golang:1.25-bookworm AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -ldflags "-X main.version=${VERSION}" \
    -o /out/oracle_quarter_patch_downloader ./cmd/oracle_quarter_patch_downloader

FROM scratch

LABEL org.opencontainers.image.description="Oracle Quarter Patch Downloader (Go single binary) - https://github.com/lucaslellis/oracle_quarter_patch_downloader"

# Root CAs for TLS to updates.oracle.com (static binary, no system store).
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/

WORKDIR /app
COPY --from=builder /out/oracle_quarter_patch_downloader /app/oracle_quarter_patch_downloader

# Config lives at /app/config.json (override with -c); patches land in
# /patches (set target_dir accordingly). Example:
#   docker run --rm -v $PWD/config.json:/app/config.json \
#     -v $PWD/patches:/patches <image> --dry-run
ENTRYPOINT [ "/app/oracle_quarter_patch_downloader" ]
