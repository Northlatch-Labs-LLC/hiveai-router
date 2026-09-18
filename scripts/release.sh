#!/usr/bin/env bash
# scripts/release.sh — cross-platform release artifacts with checksums.
# Usage: scripts/release.sh v0.1.0
set -euo pipefail
cd "$(dirname "$0")/.."

TAG="${1:?usage: scripts/release.sh v0.1.0}"
VERSION="${TAG#v}"
OUT="release/${TAG}"
mkdir -p "$OUT"
rm -rf "$OUT"/*

for GOOS in darwin linux windows; do
  for GOARCH in amd64 arm64; do
    NAME="hiveai-router_${VERSION}_${GOOS}_${GOARCH}"
    EXT=""
    [ "$GOOS" = "windows" ] && EXT=".exe"
    echo "   $NAME"
    CGO_ENABLED=0 GOOS="$GOOS" GOARCH="$GOARCH" \
      go build -trimpath -o "$OUT/$NAME/hiveai-router$EXT" ./cmd/hiveai-router
    tar -czf "$OUT/$NAME.tar.gz" -C "$OUT/$NAME" "hiveai-router$EXT"
    rm -rf "$OUT/$NAME"
  done
done

( cd "$OUT" && shasum -a 256 ./*.tar.gz > checksums.txt )
echo "$TAG" > "$OUT/latest-version"

echo ""
echo "✓ Release artifacts in $OUT/:"
ls -lh "$OUT"
echo "Publish: copy to \${HIVEAI_RELEASE_BASE:-https://releases.weir.social/hiveai-router}/download/$TAG/"
