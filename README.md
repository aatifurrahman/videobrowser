# videobrowser

A lightweight, self-contained media review and deduplication server written in Go (**zero external dependencies**) for OpenWrt routers with USB storage and Linux laptops.

Single static binary with two modes:
- **`serve`** — mobile-first PWA swipe feed + searchable grid UI with HTTP `Range` streaming, optional PIN lock, bookmarks, playback resume, flat (or nested) `kept/` & `removable/` moves with instant undo, and ffmpeg-free physical duplicate detection.
- **`index`** — offline laptop companion command that pre-generates `320px` JPEG thumbnails and frame-hash visual duplicates into the portable `.videobrowser/` directory so your router serves them with near-zero CPU.

## Highlights

- **Tiny & Zero-Dependency:** Static Go binary (`CGO_ENABLED=0`, ~6.6 MB `arm64`, ~10–19 MB RSS with thousands of indexed videos). Works on musl (OpenWrt/Alpine) and glibc Linux with no runtime libraries.
- **No `ffmpeg` Needed on Router:** Pure-Go header parser extracts duration, resolution, and codec from **MP4/MOV/M4V/3GP**, **MKV/WebM**, and **AVI** files.
- **4-Tier Deduplication:**
  1. `identical` — exact byte size → 5×64 KB sampled SHA-1 → optional full SHA-256
  2. `same-video` — 5-frame dHash matching (computed offline via `index --visual-dedupe`)
  3. `same-params` — matching duration (±1 s) and resolution (`w×h`)
  4. `similar-name` — normalized filename + duration (±2 s) or size (±5%)
- **Flat Moves by Default (with Undo):** Moves kept items into `<root>/kept/<filename>` and duplicates into `<root>/removable/<filename>` with `_1`/`_2` collision suffixes — while remembering the exact original path so **Undo** restores the original subfolder. Pass `--preserve-dirs` to mirror subdirectories instead.
- **Portable HDD Index:** Stores relative paths in `<data-dir>/index.json` (with atomic writes, `.bak` fallback, and `/proc/mounts` mount-guard so unmounted drives never overwrite progress or wear out router flash). Preserves owner UID/GID when run as `root` so router ↔ laptop HDD swaps never hit `permission denied`.
- **Offline PWA UI:** Inline SVG icons, live search/sort/type filters, playback speed (`1×–2×`), bookmark markers on the seek bar, side-by-side duplicate compare, keyboard shortcuts (`?`), and inline Undo toast.
- **OpenWrt Integration (`openwrt/`):** Optional `procd` init script, USB hotplug auto-start, safe HDD eject & spin-down helper (`hdd-eject.sh`), SHA-256 verified GitHub Release installer (`videobrowser-install.sh`), and a **LuCI → Services → Video Browser** management page with mounted-HDD folder pickers.

## Quick Start (Linux)

```bash
# Start serving a folder on port 4004
./videobrowser-linux-amd64 serve \
  --listen 0.0.0.0:4004 \
  --root /path/to/media \
  --data-dir /path/to/media/.videobrowser \
  --require-mount=false
```

Optional PIN lock:
```bash
./videobrowser-linux-amd64 serve --root /path/to/media --pin 1234 --require-mount=false
```

## Offline Laptop Prep (`index`)

When your USB drive is connected to a computer with `ffmpeg` and `ffprobe`:

```bash
./videobrowser-linux-amd64 index \
  --root /path/to/media \
  --data-dir /path/to/data/.videobrowser \
  --thumbs \
  --visual-dedupe
```

Then plug the drive back into your router — all cached thumbnails, `ffprobe` metadata, and visual duplicate groups are picked up immediately while keeping existing seen/kept/bookmark stats intact.

## OpenWrt Installation

Copy the generic OpenWrt files from `openwrt/files/` to `/` on your router, fix permissions, and restart `rpcd`:

```bash
tar -C openwrt/files -cf - . | ssh root@<router-ip> '
  tar -C / -xf -
  chown root:root /etc/config/videobrowser /etc/init.d/videobrowser \
    /etc/hotplug.d/block/50-videobrowser /usr/bin/hdd-eject.sh \
    /usr/bin/videobrowser-install.sh /usr/libexec/rpcd/videobrowser \
    /usr/share/luci/menu.d/luci-app-videobrowser.json \
    /usr/share/rpcd/acl.d/luci-app-videobrowser.json \
    /www/luci-static/resources/view/videobrowser.js
  chmod +x /etc/init.d/videobrowser /etc/hotplug.d/block/50-videobrowser \
    /usr/bin/hdd-eject.sh /usr/bin/videobrowser-install.sh /usr/libexec/rpcd/videobrowser
  rm -rf /tmp/luci-indexcache* /tmp/luci-modulecache
  /etc/init.d/rpcd restart
  /etc/init.d/videobrowser enable
'
```

Log out and back in to LuCI, open **Services → Video Browser**, pick your mounted **Media Root** and **Data Dir**, and click **Install / Update from GitHub** (downloads `videobrowser-linux-arm64` and verifies SHA-256 against `checksums.txt`).

## CLI Flags (`serve`)

| Flag | Env | Default | Description |
|---|---|---|---|
| `--listen` | `LISTEN` | `0.0.0.0:4004` | Bind `ip:port` |
| `--root` | `ROOT` | `/mnt/media` | Media root directory |
| `--data-dir` | `DATA_DIR` | `<root>/.videobrowser` | Directory for `index.json` & `thumbs/` |
| `--keep-name` | `KEEP_NAME` | `kept` | Folder name for kept items |
| `--removable-name` | `REMOVABLE_NAME` | `removable` | Folder name for removable items |
| `--keep-mode` | `KEEP_MODE` | `move` | `move` (rename) or `copy` for kept items |
| `--preserve-dirs` | `PRESERVE_DIRS` | `false` (`0`) | Preserve subdirs instead of flat moves |
| `--full-hash` | `FULL_HASH` | `true` (`1`) | Verify size+window matches with SHA-256 |
| `--pin` | `PIN` | `""` | Optional PIN to lock web UI |
| `--require-mount` | `REQUIRE_MOUNT` | `true` (`1`) | Refuse writes if path under `/mnt/` isn't mounted |

## Build From Source

```bash
go test -race ./...
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o videobrowser-linux-arm64 .
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o videobrowser-linux-amd64 .
```

## License

MIT
