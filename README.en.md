[简体中文](README.md) | English

# TTS Kernel

> **Tread The Sky** — a standalone multi-protocol download kernel written in Go
> (sidecar / NDJSON over stdio). Current version: **v0.5.5** (pairs with plugin 0.5.6+).
> Powers the [dsh-chunk-download](https://github.com/CXk253-chenxing/dsh-chunk-download) plugin, and can also be used as a standalone CLI or by other ecosystems.

> **Rename notice (Dec 2026)**: the project was renamed from `dsh-dl-kernel` to **TTS Kernel**
> (repository `tts-kernel`, executable `tts-kernel`, assets `tts-kernel-*`).
> Historical releases also keep the legacy `dsh-dl-*` asset aliases so older plugin versions keep working.

## Features

- **Protocols**: HTTP/HTTPS (auto-picks HTTP/1.1 or HTTP/2 by a small-sample speed test), FTP/FTPS, SFTP,
  Metalink (`.meta4`), HLS (VOD + live, AES-128), DASH (SegmentTemplate/List/Base, `$Time$`, A/V tracks merged with ffmpeg),
  BitTorrent (`.torrent` / magnet, selective files, seeding), ED2K (server.met + KAD).
- **Segmented concurrency**: 16 connections by default (1–64), host limit 32, work stealing.
- **Resume**: per-segment state, optional per-segment SHA-256 verification (`verifyResume`).
- **Mirrors**: latency-sorted mirrors with failover and `autoMirror` prefixes; Metalink fallback.
- **Rate limits**: per-task and global (HTTP family, HLS, DASH, BT), token bucket.
- **Timeout / retries / cleanup**: `timeoutMs`, `retries`, `cleanupOnFailure`.
- **Checksums**: md5 / sha1 / sha256 / sha512 (bare hex, `algo:hex`, or SRI base64).
- **Proxy**: manual `proxy`; `autoProxy` routes overseas hosts through the proxy and keeps domestic hosts direct;
  custom headers / UA / Cookie.
- **Queue, priority, batch add**; `--resume` restores paused tasks on start.
- **CLI**: `fetch | serve | detect | protocols | dir | version`.

## Build and run

```bash
go build -o tts-kernel .            # Go 1.27+, module tts-kernel
./tts-kernel version && ./tts-kernel protocols
./tts-kernel fetch <url> --dir ~/Downloads --conn 16
```

### Android arm64-v8a (for non-DSH ecosystems; no Go needed on the device)

Android devices have no Go toolchain — cross-compile on the host (Linux / macOS / WSL / Git Bash):

```bash
./scripts/build-android.sh                     # -> dist/tts-kernel-android-arm64
./scripts/build-android.sh --abi arm64-v8a --out /tmp/tts-kernel-android-arm64
```

The script sets `GOOS=android GOARCH=arm64 CGO_ENABLED=1` and adds `-checklinkname=0`
(Go ≥1.23: `anet`, used by `anacrolix/torrent`, relies on `//go:linkname`). An Android NDK is required
(`ANDROID_NDK_HOME`, or `/opt/android-ndk`, or `$ANDROID_HOME/ndk/*`); set `GO_ANDROID_API` to choose the API level (default 24).
`--abi armeabi-v7a|x86_64|x86` are also supported (`GOARCH=arm|amd64|386`; `x86_64` outputs `tts-kernel-android-amd64`).

> **Why CGO is required on Android**: Android has no `/etc/resolv.conf`, so Go's pure resolver cannot resolve hostnames.
> CGO uses bionic `getaddrinfo` (via Android netd). The C++ runtime is linked statically with `-static-libstdc++`;
> the binary only depends on system libraries `libc/libm/libdl/liblog` and runs through the Android linker
> (`/system/bin/linker64`) on Android 8+ arm64 devices.

### Default download directory and how to change it

- **Android default**: `/storage/emulated/0/Download/` (other platforms keep `.`).
- Override the default download location (highest priority first):
  1. Per-run flag: `tts-kernel fetch <url> --dir <dir>` or `tts-kernel serve --dir <dir>`
  2. Environment variable: `TTS_DIR=<dir>` (legacy `DSH_DL_DIR` still accepted)
  3. Persistent setting: `tts-kernel dir <dir>` (writes `<stateDir>/config.json`; override the config path with
     `TTS_CONFIG=<file>`, legacy `DSH_DL_CONFIG` still accepted)
     - `tts-kernel dir` — show the current default; `--json` outputs `{"dir":"...","source":"..."}`
     - `tts-kernel dir --set <dir>` — same as `dir <dir>`
     - `tts-kernel dir --reset` — clear the setting and restore the platform default
  4. Platform default: Android → `/storage/emulated/0/Download/`; others → `.`
- **NDJSON `serve` interface**:
  - `{"op":"getdir"}` → `{"ev":"dir","dir":"...","source":"..."}`
  - `{"op":"setdir","dir":"/path"}` sets and persists the default directory for subsequent `add` calls that omit `options.dir`;
    `{"op":"setdir","dir":""}` clears it and restores the platform default.
- **Go library interface**: `engine.Config{DefaultDir: "..."}`, `eng.SetDefaultDir(dir)` / `eng.DefaultDir()`.
- On Android, when `HOME` is unset or `/` (e.g. adb shell), the state/config directory falls back to
  `/sdcard/.dsh/tts-kernel`; override it with `--state <dir>` or `TTS_CONFIG=<file>`.

## Prebuilt binaries (GitHub Releases)

Release pages provide prebuilt binaries (static `CGO_ENABLED=0` builds with `-trimpath -s -w`, except the Android build which uses CGO):

| Platform | Asset |
| --- | --- |
| Linux arm64 / amd64 | `tts-kernel-linux-arm64` / `tts-kernel-linux-amd64` |
| Linux 386 / x86 (32-bit; auto-selected by plugin 0.5.4+) | `tts-kernel-linux-386` |
| macOS arm64 / amd64 | `tts-kernel-darwin-arm64` / `tts-kernel-darwin-amd64` |
| Windows amd64 | `tts-kernel-windows-amd64.exe` |
| Windows 386 / x86 (32-bit; auto-selected by plugin 0.5.4+) | `tts-kernel-windows-386.exe` |
| Android arm64-v8a (`GOOS=android GOARCH=arm64`, CGO/bionic resolver) | `tts-kernel-android-arm64` |
| Android x86_64 (`GOOS=android GOARCH=amd64`, CGO/bionic resolver; emulators / non-DSH ecosystems) | `tts-kernel-android-amd64` |

Download URL pattern: `https://github.com/CXk253-chenxing/tts-kernel/releases/latest/download/tts-kernel-linux-amd64`.
The `dsh-chunk-download` plugin automatically downloads and caches the matching binary under
`~/.dsh/chunk-download/bin/<platform>/tts-kernel`; you can also put it on `PATH` or configure `kernel` /
`TTS_KERNEL` (legacy `DSH_DL_KERNEL` still accepted).

Historical releases also keep the legacy `dsh-dl-*` asset names for compatibility with older plugin versions.

## Protocols and design notes

For the detailed design notes, benchmarks and M0–M6.6 development history (Chinese), see [README.md](README.md).
Quick summary: HTTP/1.1 vs HTTP/2 auto-selection, segmented downloads with work stealing, per-segment resume
verification, mirror probing and failover, HLS/DASH segment scheduling, BitTorrent via `anacrolix/torrent`,
ED2K via server.met/KAD, aria2-compatible JSON-RPC in later 0.6.0 work.

## License

MIT
