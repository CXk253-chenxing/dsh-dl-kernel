#!/usr/bin/env bash
# SPDX-License-Identifier: MIT
# 在宿主机交叉编译 Android 内核（Android 设备上不需要 Go 环境）。
# 用法: scripts/build-android.sh [--abi arm64-v8a|armeabi-v7a|x86_64|x86] [--out 文件]
# 依赖：Go >= 1.23、Android NDK（ANDROID_NDK_HOME / ANDROID_NDK_ROOT，或 /opt/android-ndk、$ANDROID_HOME/ndk/*）。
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
默认输出 dist/tts-kernel-android-arm64；自动设置 GOOS=android、CGO（Android DNS 解析器）与 -checklinkname=0。
需要 Android NDK：设置 ANDROID_NDK_HOME，或使用 /opt/android-ndk / $ANDROID_HOME/ndk/*。
EOF
      exit 0 ;;
    *) echo "未知参数: $1" >&2; exit 2 ;;
  esac
done

case "$ABI" in
  arm64|arm64-v8a) GOARCH=arm64; ASSET=tts-kernel-android-arm64; CLANG_PREFIX=aarch64-linux-android ;;
  arm|armeabi-v7a) GOARCH=arm; GOARM=7; ASSET=tts-kernel-android-arm; CLANG_PREFIX=armv7a-linux-androideabi ;;
  amd64|x86_64) GOARCH=amd64; ASSET=tts-kernel-android-amd64; CLANG_PREFIX=x86_64-linux-android ;;
  386|x86) GOARCH=386; ASSET=tts-kernel-android-386; CLANG_PREFIX=i686-linux-android ;;
  *) echo "不支持的 ABI: $ABI（可用 arm64-v8a / armeabi-v7a / x86_64 / x86）" >&2; exit 2 ;;
esac
[ -n "$OUT" ] || OUT="dist/$ASSET"

GO_BIN="${GO:-go}"
if ! command -v "$GO_BIN" >/dev/null 2>&1; then
  echo "找不到 Go 工具链（$GO_BIN）。请在宿主机安装 Go 1.23+；Android 设备上不需要也不能直接运行本脚本。" >&2
  exit 1
fi

# Android 没有 /etc/resolv.conf：必须用 CGO + bionic getaddrinfo 解析域名，所以需要 NDK。
NDK="${ANDROID_NDK_HOME:-${ANDROID_NDK_ROOT:-}}"
if [ -z "$NDK" ]; then
  for d in /opt/android-ndk "${ANDROID_HOME:-/usr/lib/android-sdk}"/ndk/*; do
    if [ -d "$d/toolchains/llvm/prebuilt" ]; then NDK="$d"; break; fi
  done
fi
if [ -z "$NDK" ] || [ ! -d "$NDK/toolchains/llvm/prebuilt" ]; then
  echo "找不到 Android NDK。请设置 ANDROID_NDK_HOME（或把 NDK 放到 \$ANDROID_HOME/ndk/）。" >&2
  echo "Android 上必须用 CGO 的 bionic 解析器才能解析域名（纯 Go 解析器依赖 /etc/resolv.conf）。" >&2
  exit 1
fi
TOOLCHAIN=""
for d in "$NDK"/toolchains/llvm/prebuilt/*/bin; do
  if [ -x "$d/${CLANG_PREFIX}24-clang" ] || [ -d "$d" ]; then TOOLCHAIN="$d"; break; fi
done
if [ -z "$TOOLCHAIN" ]; then
  echo "找不到 NDK clang 工具链：$NDK/toolchains/llvm/prebuilt/*/bin" >&2
  exit 1
fi
API="${GO_ANDROID_API:-24}"
CC="$TOOLCHAIN/${CLANG_PREFIX}${API}-clang"
CXX="$TOOLCHAIN/${CLANG_PREFIX}${API}-clang++"
if [ ! -x "$CC" ] || [ ! -x "$CXX" ]; then
  echo "找不到 NDK 编译器：$CC" >&2
  exit 1
fi

export GOOS=android GOARCH CGO_ENABLED=1 CC CXX
[ -n "${GOARM:-}" ] && export GOARM
# -lunwind / -static-libstdc++：让 cgo 的 C++ 代码（utp）静态链接 C++ 运行时，产物只依赖系统 libc/libm/libdl/liblog。
export CGO_LDFLAGS="${CGO_LDFLAGS:-} -lunwind -static-libstdc++"

mkdir -p "$(dirname "$OUT")"
# -checklinkname=0：anacrolix/torrent 依赖的 anet 使用 //go:linkname，Go >= 1.23 需要显式关闭检查。
"$GO_BIN" build -trimpath -ldflags "-s -w -checklinkname=0" -o "$OUT" .
chmod +x "$OUT" 2>/dev/null || true
echo "built $OUT"
echo "ABI=$ABI -> GOOS=android GOARCH=$GOARCH CGO_ENABLED=1 (NDK API $API)"
if command -v sha256sum >/dev/null 2>&1; then sha256sum "$OUT"; elif command -v shasum >/dev/null 2>&1; then shasum -a 256 "$OUT"; fi
