# DIU Barely Metal — High-Performance Single-Core Go Server

Zero-external-dependency **Go 1.24** (`stdlib` only) HTTP/1.1 server engineered for the Barely Metal judge-box constraints: **1 vCPU** (`--cpuset-cpus=0 --cpus=1.0`), **2 GB RAM with zero swap** (`--memory=2g --memory-swap=2g`), `nofile=200000`, `pids-limit=4096`.

---

## Architecture Overview

- **Zero External Dependencies (`go.mod` = Go 1.24 stdlib only):** Static `linux/amd64` binary (`CGO_ENABLED=0`) packaged on `debian:bookworm-slim` with `GOMAXPROCS=1`, `GOMEMLIMIT=1550MiB`, `GOGC=100`.
- **~525 MB Peak RSS at 1,000,000 Users:** Pointer-free columnar arrays, flat byte arenas (`usernameBytes`, `emailBytes`, `fullNameBytes`), interned `StringDict` tables, open-addressed `uint32`/`uint64` unique indexes, and compact `Int128`/`Int192` prefix-sum arrays avoid Go GC pointer scanning overhead and stay safely inside the 2 GB hard cap.
- **Durability & Fast Restart Recovery:** Append-only CRC32C group-commit WAL (`internal/store/wal.go`) with `fdatasync` batches commits without blocking readers; `GET /users/:id` reads canonical records via `ReadAt` into stack buffers, and cold restarts replay the WAL well within the 20s health gate.
- **Exact Math & Scoring:** Custom `Int128` / `Int192` arithmetic (`internal/mathx`) computes O(1) `signed-sqrt` range sums and exact FNV-1a-64 + SplitMix64 user scores with zero floating-point drift.
- **Search & Combinatorial Queries:** Inverted-index full-text search with SymSpell-style delete-neighborhood fuzzy matching (`fuzzy=0..2`) plus a 29-parameter dynamic query engine backed by lazily rebuilt immutable `ReadIndexes` snapshots.
- **Packed Binary File Store:** O(1) 1M-slot file index over a single append-only packfile with inline 64-byte lowercase SHA-256 hex suffix generation and pooled I/O buffers (`4 KiB..256 KiB` payloads).
- **Custom HTTP/1.1 Server:** Zero-allocation request parser, keep-alive connection pooling, strict per-route body limits (`4096 B` user JSON, `262144 B` file PUT), and graceful `SIGINT`/`SIGTERM` shutdown.

---

## Package Layout (Segments 1–8)

| Segment | Paths | Responsibility |
| --- | --- | --- |
| **1. Scaffold & Container** | `go.mod`, `Dockerfile`, `cmd/server/main.go` | Zero-dep Go 1.24 module, multi-stage `linux/amd64` static build, runtime env (`GOMAXPROCS=1`, `GOMEMLIMIT=1550MiB`). |
| **2. Exact Math & Scoring** | `internal/mathx/{int192.go,score.go}` | Canonical `Int128`/`Int192` parsing, prefix sums, `SignedSqrt`, FNV-1a-64 digest, and SplitMix64 score function. |
| **3. Model & Validation** | `internal/model/user.go`, `internal/validate/{rules.go,json_parser.go}` | 20-field `UserRaw`, binary WAL codec, strict single-pass JSON parser, and zero-alloc field validators. |
| **4. Columnar Store & WAL** | `internal/store/{store.go,wal.go,dict.go,indexes.go,fdatasync_*.go}` | Pointer-free columnar store, CRC32C group-commit WAL, `StringDict` interning, and immutable `ReadIndexes`. |
| **5. FTS & Dynamic Query** | `internal/search/{tokenize.go,fts.go,fuzzy.go,query.go,query_parse.go}` | Tokenization, inverted + fuzzy FTS (`/search/text`), and 29-parameter combinatorial query engine (`/search/query`). |
| **6. Packed File Store** | `internal/files/{packstore.go,writeback_*.go}` | Durable `PUT/GET /files/:user_id` packfile with O(1) slot directory, `X-File-Name` metadata, and SHA-256 suffix. |
| **7. HTTP/1.1 API & Main** | `internal/httpapi/{http1.go,handlers.go}`, `cmd/server/main.go` | Custom HTTP/1.1 transport, all 10 Barely Metal routes, readiness gate, and clean shutdown. |
| **8. Harness, Scripts & Docs** | `cmd/bench/main.go`, `scripts/run_judge_box.{ps1,sh}`, `README.md` | Full P2–P6 verifier & load harness, exact §3 judge-box runners (Windows & Linux), and Segment 9 sync checklist. |

---

## Quick Start

### 1. Run Unit & Race Tests

```powershell
# Via Docker (no local Go install required):
docker run --rm -v "${PWD}:/app" -w /app golang:1.24-bookworm go test -v -race ./...

# Or with local Go 1.24:
go test -v -race ./...
```

### 2. Smoke Run (10k Users, 100k Health, 15s P5, 1k Files)

```powershell
# Windows (PowerShell 5.1+):
.\scripts\run_judge_box.ps1 -Mode smoke

# Linux (Ubuntu 24.04):
./scripts/run_judge_box.sh --mode smoke
```

### 3. Full 1M Contest Simulation (Exact §3 Judge Box)

```powershell
# Windows (PowerShell 5.1+):
.\scripts\run_judge_box.ps1 -Mode full

# Linux (Ubuntu 24.04):
./scripts/run_judge_box.sh --mode full
```

Pass `-SkipTests` (PowerShell) or `--skip-tests` (bash) to skip `go test -v -race ./...` when iterating on benchmarks. Both scripts launch `bm-judge-test` with the exact §3 limits (`--cpuset-cpus=0 --cpus=1.0 --memory=2g --memory-swap=2g --ulimit nofile=200000 --pids-limit=4096`), build and run the native host `.bench` binary so P4.1 `docker restart bm-judge-test` works seamlessly, print `docker stats --no-stream`, and clean up automatically.

---

## Segment 9: Official Starter Repo & Golden-Server Sync Checklist

Once the official Barely Metal starter repository and golden reference server are released, verify every `// GOLDEN-SERVER SYNC` marker below against the official behavior and merge the locked `Dockerfile` contract sections.

### `// GOLDEN-SERVER SYNC` Markers (13 Total)

| File | Line | Symbol / Constant | Current Behavior to Verify Against Golden Server |
| --- | --- | --- | --- |
| `internal/validate/rules.go` | 26 | `cityAllowSpace` | `true` — controls whether ASCII space (`' '`) is permitted inside `city`. |
| `internal/validate/rules.go` | 151 | `ValidateEmail` | 5..64 bytes, printable ASCII, single `@`, local `[A-Za-z0-9._%+-]` (no `..`, starts/ends alnum), domain ≥ 3 bytes with ≥ 1 `.`, TLD ≥ 2 `[A-Za-z]`. |
| `internal/validate/rules.go` | 250 | `ValidateCity` | 1..40 bytes matching `^[A-Za-z][A-Za-z'\- ]*$` (space governed by `cityAllowSpace`). |
| `internal/validate/rules.go` | 300 | `ValidateWebsite` | 0..120 bytes; `""` valid, else `http://` or `https://`, valid host with ≥ 1 `.` and optional `:port` (`1..65535`), RFC 3986 safe tail (no control/whitespace/injection chars). |
| `internal/validate/rules.go` | 419 | `ValidateOccupation` | 1..40 Unicode runes, valid UTF-8, no control chars; letters/digits/space and `.,'-/&+()`, ≥ 1 alnum, rejects SQL/XSS injection chars. |
| `internal/validate/rules.go` | 466 | `ValidateCompany` | 0..40 Unicode runes; `""` allowed, otherwise same charset as `ValidateOccupation`. |
| `internal/validate/rules.go` | 483 | `ValidateTimezone` | 3..32 bytes matching `^[A-Za-z][A-Za-z0-9_+\-]*(/[A-Za-z0-9_+\-]+)*$` (rejects leading/trailing `/`, `//`, `..`, spaces, control chars). |
| `internal/validate/rules.go` | 532 | `SortField` | Enum of 13 supported `/search/query` sort columns (`id`, `username`, `email`, `full_name`, `country_code`, `city`, `age`, `signup_epoch`, `last_active_epoch`, `balance`, `currency_code`, `language_code`, `timezone`). |
| `internal/validate/rules.go` | 552 | `ParseSortField` | Parser mapping query `sort=` values to the 13 `SortField` enum values. |
| `internal/store/store.go` | 20 | `EmailUniqueCaseInsensitive` | `true` — treats `POST /users` email uniqueness as ASCII case-insensitive (409 on case-folded collision). |
| `internal/search/query_parse.go` | 46 | `StrictFilterEnumValidation` | `true` — rejects unknown `filter_device` / `filter_status` enum values with HTTP 400 instead of returning an empty result set. |
| `internal/httpapi/handlers.go` | 20 | `defaultTextLimit` | `20` — default `limit` on `GET /search/text` when the `limit` query param is omitted. |
| `internal/httpapi/handlers.go` | 21 | `requireTextLimit` | `false` — whether `GET /search/text` returns HTTP 400 when `limit` is omitted. |

### `Dockerfile` — `BARELY METAL FIXED CONTRACT` Merge Instructions

`Dockerfile` contains two explicit placeholder blocks for the official starter repository contract:

1. **Builder / Base Contract (`Dockerfile` lines 1–6 — `BARELY METAL FIXED CONTRACT — LOCKED BASE / BUILDER SECTION PLACEHOLDER`):**
   - Merge any required header comments, `ARG`s, or locked builder base image digest from the official starter `Dockerfile` here.
   - Preserve the `linux/amd64` static build: `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o /out/server ./cmd/server`.
2. **Runtime Contract (`Dockerfile` lines 21–25 — `BARELY METAL FIXED CONTRACT — LOCKED RUNTIME SECTION PLACEHOLDER`):**
   - Merge any official runtime base image digest, `LABEL`s, `USER`, `VOLUME`, or `HEALTHCHECK` directives into the final stage.
   - Preserve `/data` creation (`RUN mkdir -p /data`), the copied `/usr/local/bin/server` binary, `EXPOSE 8080`, `CMD ["/usr/local/bin/server"]`, and the single-core memory-capped runtime env (`GOMAXPROCS=1`, `GOMEMLIMIT=1550MiB`, `GOGC=100`).
