# ==============================================================================
# BARELY METAL FIXED CONTRACT — LOCKED BASE / BUILDER SECTION PLACEHOLDER
# Once the official starter repository is released, merge the locked contract
# header/directives from the starter Dockerfile here without breaking the
# linux/amd64 multi-stage build or runtime environment below.
# ==============================================================================

FROM --platform=linux/amd64 golang:1.24-bookworm AS builder

WORKDIR /src

# Copy module metadata first for Docker layer caching (go.sum is optional in Segment 1).
COPY go.mod go.sum* ./
RUN go mod download

# Copy full source tree and build static linux/amd64 server binary.
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o /out/server ./cmd/server

# ==============================================================================
# BARELY METAL FIXED CONTRACT — LOCKED RUNTIME SECTION PLACEHOLDER
# Merge any official starter repo runtime contract requirements (e.g. base image
# digest, user/labels, healthcheck, volume declarations) into this stage.
# ==============================================================================

FROM --platform=linux/amd64 debian:bookworm-slim

RUN mkdir -p /data

COPY --from=builder /out/server /usr/local/bin/server

ENV GOMAXPROCS=1 \
    GOMEMLIMIT=1550MiB \
    GOGC=100

EXPOSE 8080

CMD ["/usr/local/bin/server"]
