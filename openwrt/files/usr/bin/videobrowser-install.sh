#!/bin/sh
# Downloads videobrowser binary from GitHub Releases and verifies SHA-256 against checksums.txt.
# Usage: videobrowser-install.sh [target_binary_path] [repo_slug] [version_or_latest]

set -eu

DEST="${1:-$(uci -q get videobrowser.main.binary || echo /mnt/media/.videobrowser/videobrowser)}"
REPO="${2:-$(uci -q get videobrowser.main.release_repo || echo aatifurrahman/videobrowser)}"
VER="${3:-latest}"

ARCH="$(uname -m)"
case "$ARCH" in
	aarch64|arm64) ASSET="videobrowser-linux-arm64" ;;
	x86_64|amd64)  ASSET="videobrowser-linux-amd64" ;;
	*) printf '{"ok":false,"error":"unsupported architecture: %s"}\n' "$ARCH"; exit 1 ;;
esac

DEST_DIR="$(dirname "$DEST")"

# Verify parent path is mounted when under /mnt/
if [ "${DEST_DIR#/mnt/}" != "$DEST_DIR" ]; then
	if ! awk -v t="$DEST_DIR" '
		{ mp=$2; gsub(/\\040/, " ", mp); if (t==mp || index(t, mp "/")==1) { if (length(mp)>bl) { bl=length(mp); bmp=mp; bfs=$3 } } }
		END { if (bl==0 || bmp=="/" || bfs=="overlay" || bfs=="rootfs" || bfs=="tmpfs" || bfs=="squashfs") exit 1; exit 0 }
	' /proc/mounts 2>/dev/null; then
		printf '{"ok":false,"error":"destination %s is not on a mounted drive"}\n' "$DEST_DIR"
		exit 1
	fi
fi

# Resolve tag
if [ "$VER" = "latest" ]; then
	TAG="$(curl -fsSL --max-time 10 "https://api.github.com/repos/${REPO}/releases/latest" 2>/dev/null | jsonfilter -e '@.tag_name' 2>/dev/null || true)"
	if [ -z "$TAG" ]; then
		printf '{"ok":false,"error":"failed to query latest release from github.com/%s"}\n' "$REPO"
		exit 1
	fi
else
	TAG="$VER"
fi

BASE_URL="https://github.com/${REPO}/releases/download/${TAG}"
TMP_DIR="$(mktemp -d /tmp/vb-inst.XXXXXX)"
cleanup() { rm -rf "$TMP_DIR"; }
trap cleanup EXIT

if ! curl -fsSL --max-time 20 "${BASE_URL}/checksums.txt" -o "${TMP_DIR}/checksums.txt" 2>/dev/null; then
	printf '{"ok":false,"error":"failed to download checksums.txt for %s"}\n' "$TAG"
	exit 1
fi
if ! curl -fsSL --max-time 120 "${BASE_URL}/${ASSET}" -o "${TMP_DIR}/${ASSET}" 2>/dev/null; then
	printf '{"ok":false,"error":"failed to download %s for %s"}\n' "$ASSET" "$TAG"
	exit 1
fi

EXPECTED="$(awk -v a="$ASSET" '$2 == a || $2 == "*" a { print $1; exit }' "${TMP_DIR}/checksums.txt")"
if [ -z "$EXPECTED" ]; then
	printf '{"ok":false,"error":"%s not found in checksums.txt"}\n' "$ASSET"
	exit 1
fi
ACTUAL="$(sha256sum "${TMP_DIR}/${ASSET}" | awk '{print $1}')"
if [ "$EXPECTED" != "$ACTUAL" ]; then
	printf '{"ok":false,"error":"SHA-256 mismatch (expected %s, got %s)"}\n' "$EXPECTED" "$ACTUAL"
	exit 1
fi

mkdir -p "$DEST_DIR"
chmod +x "${TMP_DIR}/${ASSET}"

WAS_RUNNING=0
if /etc/init.d/videobrowser status >/dev/null 2>&1; then
	WAS_RUNNING=1
	/etc/init.d/videobrowser stop >/dev/null 2>&1 || true
	sleep 1
fi

cp "${TMP_DIR}/${ASSET}" "${DEST}.tmp"
chmod 755 "${DEST}.tmp"
# Preserve ownership of DEST_DIR when non-root (so laptop user can also update/manage HDD dir)
if command -v stat >/dev/null 2>&1; then
	UG="$(stat -c '%u:%g' "$DEST_DIR" 2>/dev/null || true)"
	[ -n "$UG" ] && [ "$UG" != "0:0" ] && chown "$UG" "${DEST}.tmp" 2>/dev/null || true
fi
mv "${DEST}.tmp" "$DEST"

[ "$WAS_RUNNING" -eq 1 ] && /etc/init.d/videobrowser start >/dev/null 2>&1 || true

logger -t videobrowser "Installed ${ASSET} ${TAG} to ${DEST} (sha256=${ACTUAL})"
printf '{"ok":true,"version":"%s","asset":"%s","sha256":"%s","path":"%s"}\n' "$TAG" "$ASSET" "$ACTUAL" "$DEST"
