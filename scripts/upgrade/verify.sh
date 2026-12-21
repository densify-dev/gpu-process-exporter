#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Run the full local verification suite matching CI.
set -euo pipefail

usage() {
    cat <<'EOF'
Usage: verify.sh [-h|--help]

Runs the full local verification suite matching CI:
  1. ./build.sh (amd64 + arm64)
  2. gofmt -l cmd pkg
  3. make lint
  4. go test ./...
  5. go test -race ./...
  6. govulncheck ./...
  7. actionlint
  8. docker build smoke test (requires a running Docker daemon)
EOF
}

if [[ $# -gt 0 ]]; then
    case "$1" in
        -h|--help) usage; exit 0 ;;
        *) echo "Unknown option: $1" >&2; usage >&2; exit 2 ;;
    esac
fi

if ! command -v docker >/dev/null 2>&1 || ! docker info >/dev/null 2>&1; then
    echo "ERROR: Docker CLI and a running Docker daemon are required for verification." >&2
    exit 1
fi

REPO_ROOT="$(git rev-parse --show-toplevel)"
cd "${REPO_ROOT}"

echo "==> [1/8] Multi-arch build (./build.sh)"
./build.sh

echo "==> [2/8] Formatting check (gofmt -l cmd pkg)"
UNFORMATTED="$(gofmt -l cmd pkg)"
if [[ -n "${UNFORMATTED}" ]]; then
    echo "ERROR: Unformatted Go files:" >&2
    echo "${UNFORMATTED}" >&2
    exit 1
fi
echo "  gofmt: OK"

echo "==> [3/8] Linting (make lint)"
make lint

echo "==> [4/8] Unit tests (go test ./...)"
CGO_CFLAGS=-Wno-deprecated-declarations go test ./...

echo "==> [5/8] Race tests (go test -race ./...)"
CGO_CFLAGS=-Wno-deprecated-declarations go test -race ./...

echo "==> [6/8] Vulnerability scan (govulncheck ./...)"
govulncheck ./...

echo "==> [7/8] Workflow lint (actionlint)"
actionlint
echo "  actionlint: OK"

echo "==> [8/8] Docker build smoke test"
REVISION="$(git rev-parse HEAD)"
docker build \
    --build-arg TARGETARCH=amd64 \
    --build-arg VERSION=dev \
    --build-arg "REVISION=${REVISION}" \
    -t gpu-process-exporter:ci .
echo "  docker build: OK"

echo ""
echo "All verification checks passed."
