#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# 在宿主机交叉编译 Android 内核（Android 设备上不需要 Go 环境）。
# 用法: scripts/build-android.sh [--abi arm64-v8a|armeabi-v7a|x86_64|x86] [--out 文件]
set -euo pipefail
cd "$(dirname "$0")/.."

ABI="arm64-v8a"
OUT=""
while [ $# -gt 0 ]; do
  case "$1" in
    --abi) ABI="${2:?--abi 需要值}"; shift 2 ;;
    --out) OUT="${2:?--out 需要路径}"; shift 2 ;;
    -h|--help)
      cat <<'EOF'
用法: scripts/build-android.sh [--abi arm64-v8a|armeabi-v7a|x86_64|x86] [--out 文件]
在宿主机交叉编译 Android 内核（Android 设备上不需要 Go 环境）。
默认输出 dist/dsh-dl-android-arm64；自动设置 GOOS=android 与 -checklinkname=0。
EOF
      exit 0 ;;
    *) echo "未知参数: $1" >&2; exit 2 ;;
  esac
done

case "$ABI" in
  arm64|arm64-v8a) GOARCH=arm64; ASSET=dsh-dl-android-arm64 ;;
  arm|armeabi-v7a) GOARCH=arm; ASSET=dsh-dl-android-arm ;;
  amd64|x86_64) GOARCH=amd64; ASSET=dsh-dl-android-amd64 ;;
  386|x86) GOARCH=386; ASSET=dsh-dl-android-386 ;;
  *) echo "不支持的 ABI: $ABI（可用 arm64-v8a / armeabi-v7a / x86_64 / x86）" >&2; exit 2 ;;
esac
[ -n "$OUT" ] || OUT="dist/$ASSET"

GO_BIN="${GO:-go}"
if ! command -v "$GO_BIN" >/dev/null 2>&1; then
  echo "找不到 Go 工具链（$GO_BIN）。请在宿主机安装 Go 1.23+；Android 设备上不需要也不能直接运行本脚本。" >&2
  exit 1
fi

export GOOS=android GOARCH CGO_ENABLED=0
mkdir -p "$(dirname "$OUT")"
# -checklinkname=0：anacrolix/torrent 依赖的 anet 使用 //go:linkname，Go >= 1.23 需要显式关闭检查。
"$GO_BIN" build -trimpath -ldflags "-s -w -checklinkname=0" -o "$OUT" .
chmod +x "$OUT" 2>/dev/null || true
echo "built $OUT"
echo "ABI=$ABI -> GOOS=android GOARCH=$GOARCH CGO_ENABLED=0"
if command -v sha256sum >/dev/null 2>&1; then sha256sum "$OUT"; elif command -v shasum >/dev/null 2>&1; then shasum -a 256 "$OUT"; fi
