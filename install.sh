#!/bin/sh
set -eu

REPO="ThatMingo/basalt-companion"
INSTALL_DIR="${HOME}/.local/bin"
BIN="${INSTALL_DIR}/basalt-companion"

OS="$(uname -s | tr '[:upper:]' '[:lower:]')"
ARCH="$(uname -m)"
case "$ARCH" in
  x86_64|amd64) ARCH="amd64" ;;
  aarch64|arm64) ARCH="arm64" ;;
  *) echo "Unsupported architecture: $ARCH" >&2; exit 1 ;;
esac
if [ "$OS" != "linux" ]; then
  echo "basalt-companion targets Linux hosts running Basalt-Ada (detected: $OS)." >&2
  exit 1
fi

ASSET="basalt-companion-linux-${ARCH}"
BASE_URL="https://github.com/${REPO}/releases/latest/download"

TMPDIR="$(mktemp -d)"
trap 'rm -rf "$TMPDIR"' EXIT

echo "Downloading ${ASSET} from GitHub Releases..."
curl -fsSL "${BASE_URL}/${ASSET}" -o "${TMPDIR}/${ASSET}"
curl -fsSL "${BASE_URL}/SHA256SUMS" -o "${TMPDIR}/SHA256SUMS"

(cd "$TMPDIR" && grep " ${ASSET}\$" SHA256SUMS | sha256sum -c -)

mkdir -p "$INSTALL_DIR"
chmod 0755 "${TMPDIR}/${ASSET}"
mv -f "${TMPDIR}/${ASSET}" "$BIN"

echo "Installed ${BIN}"
exec "$BIN" install "$@"
