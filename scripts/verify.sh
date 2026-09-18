#!/usr/bin/env bash
# scripts/verify.sh — the one command that proves the build is green.
set -euo pipefail
cd "$(dirname "$0")/.."

echo "==> go vet"
go vet ./...

echo "==> go test (race detector)"
go test -race ./...

echo "==> go build"
go build ./...

echo "==> binary boot smoke"
BIN="$(mktemp -d)/hiveai-router"
go build -o "$BIN" ./cmd/hiveai-router
HIVEAI_HOME="$(mktemp -d)" "$BIN" --port 20299 &
PID=$!
sleep 1
trap 'kill $PID 2>/dev/null || true' EXIT
curl -fsS http://127.0.0.1:20299/healthz | grep -q '"ok":true' || { echo "FAIL: healthz"; exit 1; }
kill $PID 2>/dev/null || true

echo ""
echo "✓ All checks passed."
