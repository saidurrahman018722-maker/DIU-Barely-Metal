#!/usr/bin/env bash
set -euo pipefail

MODE="smoke"
SKIP_TESTS=0

usage() {
  cat <<'EOF'
Usage: ./scripts/run_judge_box.sh [--mode smoke|full] [--skip-tests]

Options:
  --mode smoke|full   smoke (default: 10k users) or full (1M contest scale)
  --skip-tests        Skip go test -v -race ./...
  -h, --help          Show this help message
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --mode)
      if [[ $# -lt 2 ]]; then
        echo "Error: --mode requires an argument (smoke or full)" >&2
        exit 1
      fi
      MODE="$2"
      shift 2
      ;;
    --skip-tests)
      SKIP_TESTS=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Error: unknown argument: $1" >&2
      usage >&2
      exit 1
      ;;
  esac
done

if [[ "$MODE" != "smoke" && "$MODE" != "full" ]]; then
  echo "Error: invalid --mode '$MODE' (expected 'smoke' or 'full')" >&2
  exit 1
fi

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"
CONTAINER_NAME="bm-judge-test"
IMAGE_TAG="barely-metal:local"
BENCH_BIN="${REPO_ROOT}/.bench"
BENCH_DATA="${REPO_ROOT}/.benchdata"

if [[ "$MODE" == "full" ]]; then
  MODE_ARGS=(
    -users 1000000
    -health 1000000
    -p5-duration 60s
    -p5-warmup 10s
    -p6-files 12000
    -p6-conc-duration 25s
  )
else
  MODE_ARGS=(
    -users 10000
    -health 100000
    -p5-duration 15s
    -p5-warmup 3s
    -p6-files 1000
    -p6-conc-duration 10s
  )
fi

cleanup() {
  echo ""
  echo "Cleaning up container, .bench, and .benchdata..."
  docker rm -f "$CONTAINER_NAME" >/dev/null 2>&1 || true
  rm -f "$BENCH_BIN"
  rm -rf "$BENCH_DATA"
}
trap cleanup EXIT

echo "=== Barely Metal Judge-Box Runner (Linux) ==="
echo "Mode: ${MODE} | SkipTests: ${SKIP_TESTS} | Repo: ${REPO_ROOT}"

# 1. Verify Docker daemon is running.
if ! docker info >/dev/null 2>&1; then
  echo "Error: Docker daemon is not running or unreachable. Start Docker and retry." >&2
  exit 1
fi

cd "$REPO_ROOT"

# 2. Run unit & race tests unless --skip-tests.
if [[ "$SKIP_TESTS" -eq 0 ]]; then
  echo ""
  echo "[1/5] Running go test -v -race ./..."
  if command -v go >/dev/null 2>&1; then
    go test -v -race ./...
  else
    docker run --rm -v "${REPO_ROOT}:/app" -w /app golang:1.24-bookworm go test -v -race ./...
  fi
else
  echo ""
  echo "[1/5] Skipping unit tests (--skip-tests)."
fi

# 3. Build Docker image and report image size.
echo ""
echo "[2/5] Building Docker image ${IMAGE_TAG}..."
docker build -t "$IMAGE_TAG" .
echo "Built image: $(docker images "$IMAGE_TAG" --format '{{.Repository}}:{{.Tag}} -> {{.Size}}')"

# 4. Build native Linux .bench binary.
echo ""
echo "[3/5] Building native Linux .bench binary..."
if command -v go >/dev/null 2>&1; then
  go build -o "$BENCH_BIN" ./cmd/bench
else
  docker run --rm -v "${REPO_ROOT}:/app" -w /app -e GOOS=linux -e GOARCH=amd64 golang:1.24-bookworm go build -o /app/.bench ./cmd/bench
fi

# 5. Prepare clean .benchdata and launch container under exact §3 judge-box limits.
echo ""
echo "[4/5] Launching ${CONTAINER_NAME} under exact §3 judge-box limits..."
docker rm -f "$CONTAINER_NAME" >/dev/null 2>&1 || true
rm -rf "$BENCH_DATA"
mkdir -p "$BENCH_DATA"

docker run -d \
  --name "$CONTAINER_NAME" \
  --cpuset-cpus=0 \
  --cpus=1.0 \
  --memory=2g \
  --memory-swap=2g \
  --ulimit nofile=200000 \
  --pids-limit=4096 \
  -p 8080:8080 \
  -v "${BENCH_DATA}:/data" \
  "$IMAGE_TAG"

# Wait up to 20s for /health to return OK.
READY=0
for _ in $(seq 1 40); do
  if command -v curl >/dev/null 2>&1; then
    BODY="$(curl -fsS --max-time 2 http://localhost:8080/health 2>/dev/null || true)"
    if [[ "$BODY" == "OK" ]]; then
      READY=1
      break
    fi
  else
    sleep 0.5
    READY=1
    break
  fi
  sleep 0.5
done

if [[ "$READY" -ne 1 ]]; then
  docker logs "$CONTAINER_NAME" || true
  echo "Error: Container ${CONTAINER_NAME} failed to pass GET /health within 20s." >&2
  exit 1
fi

# 6. Run native host benchmark harness against the judge-box container.
echo ""
echo "[5/5] Running ./.bench (${MODE} mode)..."
BENCH_EXIT=0
"$BENCH_BIN" -url http://localhost:8080 -container "$CONTAINER_NAME" "${MODE_ARGS[@]}" || BENCH_EXIT=$?

echo ""
echo "=== Container Resource Snapshot (docker stats --no-stream) ==="
docker stats --no-stream "$CONTAINER_NAME" || true

if [[ "$BENCH_EXIT" -ne 0 ]]; then
  echo "Error: Benchmark harness exited with code ${BENCH_EXIT}." >&2
  exit "$BENCH_EXIT"
fi

echo ""
echo "Judge-box run (${MODE}) completed cleanly."
