#!/usr/bin/env bash
# HiveAI Router installer — one command for any macOS/Linux machine:
#
#   curl -fsSL https://releases.weir.social/hiveai-router/install.sh | bash
#
# Downloads the release binary for this OS/arch, verifies its SHA256
# against the signed checksums file, installs to ~/.hive/bin (no sudo,
# no system directories), and prints how to start it.
set -euo pipefail

# Where releases live. Override with HIVEAI_RELEASE_BASE for testing or
# self-hosted mirrors.
RELEASE_BASE="${HIVEAI_RELEASE_BASE:-https://releases.weir.social/hiveai-router}"

# Which version to install: "latest" or an exact tag like v0.1.0.
VERSION="${HIVEAI_VERSION:-latest}"

fail() { echo "hive install: $*" >&2; exit 1; }

# ---- platform detection ---------------------------------------------------
OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"
case "$OS" in
  darwin) OS="darwin" ;;
  linux) OS="linux" ;;
  *) fail "unsupported operating system: $(uname -s). Releases cover macOS and Linux (Windows: use install.ps1)." ;;
esac
case "$ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *) fail "unsupported architecture: $ARCH" ;;
esac

# ---- resolve version ------------------------------------------------------
if [ "$VERSION" = "latest" ]; then
  VERSION="$(curl -fsSL "$RELEASE_BASE/latest-version" || true)"
  [ -n "$VERSION" ] || fail "could not resolve the latest version from $RELEASE_BASE"
fi

BASE_URL="$RELEASE_BASE/download/$VERSION"
BIN_URL="$BASE_URL/hiveai-router_${VERSION#v}_${OS}_${ARCH}.tar.gz"
SUMS_URL="$BASE_URL/checksums.txt"

# ---- download with checksum verification ----------------------------------
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

echo "→ downloading Hive $VERSION for ${OS}/${ARCH}…"
curl -fsSL "$BIN_URL" -o "$TMP/hive.tar.gz" || fail "download failed — is $VERSION published for ${OS}/${ARCH}?"

echo "→ verifying checksum…"
curl -fsSL "$SUMS_URL" -o "$TMP/checksums.txt" || fail "could not download checksums.txt — refusing to install unverified binaries"
WANT="$(grep "hiveai-router_${VERSION#v}_${OS}_${ARCH}.tar.gz" "$TMP/checksums.txt" | awk '{print $1}')"
[ -n "$WANT" ] || fail "no checksum entry for ${OS}/${ARCH} — refusing to install"
GOT="$(shasum -a 256 "$TMP/hive.tar.gz" 2>/dev/null || sha256sum "$TMP/hive.tar.gz")"
GOT="${GOT%% *}"
[ "$GOT" = "$WANT" ] || fail "checksum mismatch (want $WANT, got $GOT) — the download was tampered with or corrupted"

# ---- install to ~/.hive/bin (no sudo) -------------------------------------
DEST="$HOME/.hiveai/bin"
mkdir -p "$DEST"
tar -xzf "$TMP/hiveai-router.tar.gz" -C "$TMP"
BIN_SRC="$TMP/hiveai-router"
[ -f "$BIN_SRC" ] || BIN_SRC="$(find "$TMP" -type f -name hiveai-router -perm +111 | head -1)"
[ -n "${BIN_SRC:-}" ] && [ -f "$BIN_SRC" ] || fail "archive did not contain a hiveai-router binary"

# macOS: re-sign the ad-hoc binary so Gatekeeper does not SIGKILL it.
if [ "$(uname -s)" = "Darwin" ] && command -v codesign >/dev/null 2>&1; then
  cp "$BIN_SRC" "$DEST/hiveai-router.new"
  codesign --force --sign - "$DEST/hiveai-router.new" >/dev/null 2>&1 || true
  mv "$DEST/hiveai-router.new" "$DEST/hiveai-router"
else
  cp "$BIN_SRC" "$DEST/hiveai-router"
fi
chmod 755 "$DEST/hiveai-router"

# ---- PATH guidance --------------------------------------------------------
case ":$PATH:" in
  *":$DEST:"*) ;;
  *)
    SHELL_RC="$HOME/.zshrc"
    [ -n "${ZDOTDIR:-}" ] && SHELL_RC="$ZDOTDIR/.zshrc"
    if [ "$(basename "$SHELL")" = "bash" ]; then SHELL_RC="$HOME/.bashrc"; fi
    echo "export PATH=\"\$PATH:$DEST\"" >> "$SHELL_RC"
    echo "→ added $DEST to PATH via $SHELL_RC (restart your terminal or run: export PATH=\"\$PATH:$DEST\")"
    ;;
esac

echo ""
echo "✓ HiveAI Router $VERSION installed: $DEST/hiveai-router"
echo ""
echo "  Start it:   hiveai-router"
echo "  OpenAI-compatible API on http://127.0.0.1:20129/v1 — point Hive (or any client) at it with a client key."
