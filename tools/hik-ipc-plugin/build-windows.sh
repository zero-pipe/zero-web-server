#!/usr/bin/env bash
# Build the Hikvision HCNetSDK sidecar on Windows (Go + CGO + MinGW g++).
#
# Requirements:
#   - Go (amd64), 64-bit MinGW-w64 gcc/g++ (x64 HCNetSDK 必须 64 位)
#   - gendef + dlltool (MinGW binutils)
#
# Usage:
#   ./tools/hik-ipc-plugin/build-windows.sh /path/to/HCNetSDK_Win64_ZH   # 指定官方 SDK 目录
#   ./tools/hik-ipc-plugin/build-windows.sh                              # 用仓库内已有 sdk/
#   HIK_SDK_DIR=... ./tools/hik-ipc-plugin/build-windows.sh
#   MINGW_BIN=/c/msys64/mingw64/bin ./tools/hik-ipc-plugin/build-windows.sh  # 显式指定工具链
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
HERE="$ROOT/tools/hik-ipc-plugin"
SDK_DIR="${1:-${HIK_SDK_DIR:-}}"

# ---- 选择 64 位 MinGW 工具链（Go amd64 + x64 HCNetSDK 必须用 64 位 gcc）----
if [ -n "${MINGW_BIN:-}" ]; then
  export PATH="$MINGW_BIN:$PATH"
elif [ -x /c/msys64/mingw64/bin/g++.exe ]; then
  export PATH="/c/msys64/mingw64/bin:$PATH"
elif [ -x /mingw64/bin/g++.exe ]; then
  export PATH="/mingw64/bin:$PATH"
fi
for t in gcc g++ gendef dlltool; do
  command -v "$t" >/dev/null 2>&1 || {
    echo "缺少构建工具: $t（需要 64 位 MinGW-w64；可用 MINGW_BIN 指定其 bin 目录）" >&2
    exit 1
  }
done
case "$(g++ -dumpmachine 2>/dev/null)" in
  *i686*|*i386*)
    echo "警告: 当前 g++ 是 32 位 ($(g++ -dumpmachine))，与 x64 SDK 不匹配；请用 MINGW_BIN 指向 64 位工具链" >&2
    ;;
esac

# ---- SDK 头文件/库：给了 SDK_DIR 就拷贝，否则回退用仓库内已就位的 sdk/ ----
if [ -n "$SDK_DIR" ]; then
  if [ ! -d "$SDK_DIR/头文件" ] || [ ! -d "$SDK_DIR/库文件" ]; then
    echo "SDK dir must contain 头文件/ and 库文件/: $SDK_DIR" >&2
    exit 1
  fi
  mkdir -p "$HERE/sdk/include" "$HERE/sdk/lib"
  cp -f "$SDK_DIR/头文件/"*.h "$HERE/sdk/include/"
  cp -f "$SDK_DIR/库文件/"*.dll "$HERE/sdk/lib/"
  cp -f "$SDK_DIR/库文件/"*.lib "$HERE/sdk/lib/" 2>/dev/null || true
  rm -rf "$HERE/sdk/lib/HCNetSDKCom"
  cp -rf "$SDK_DIR/库文件/HCNetSDKCom" "$HERE/sdk/lib/"
elif [ -f "$HERE/sdk/include/HCNetSDK.h" ] && [ -f "$HERE/sdk/lib/HCNetSDK.dll" ]; then
  echo "使用仓库内已有 SDK: $HERE/sdk"
else
  echo "未提供 SDK_DIR，且 $HERE/sdk 不完整；请传入 SDK 目录：$0 /path/to/HCNetSDK_Win64_ZH" >&2
  exit 1
fi

# MinGW links MinGW-style import libs; generate them from the official DLLs.
pushd "$HERE/sdk/lib" >/dev/null
gendef -a HCNetSDK.dll > HCNetSDK.def 2>/dev/null || gendef HCNetSDK.dll > HCNetSDK.def
gendef -a HCCore.dll > HCCore.def 2>/dev/null || gendef HCCore.dll > HCCore.def
dlltool -d HCNetSDK.def -l libHCNetSDK.a -D HCNetSDK.dll
dlltool -d HCCore.def -l libHCCore.a -D HCCore.dll
popd >/dev/null

cd "$ROOT"
CGO_ENABLED=1 GOOS=windows GOARCH=amd64 \
  go build -tags hik -trimpath -o bin/hik-ipc-plugin.exe ./tools/hik-ipc-plugin

# Runtime bundle: exe + all DLLs + HCNetSDKCom in one directory.
OUT="$ROOT/bin/hik-win"
rm -rf "$OUT"
mkdir -p "$OUT"
cp -f bin/hik-ipc-plugin.exe "$OUT/"
cp -f "$HERE/sdk/lib/"*.dll "$OUT/"
cp -rf "$HERE/sdk/lib/HCNetSDKCom" "$OUT/"

# zero-agent 插件目录（agent 若在运行会占用 exe，此时只提示、不算构建失败）
AGENT_PLUGIN="$ROOT/bin/agent-plugins/hik-ipc"
rm -rf "$AGENT_PLUGIN" 2>/dev/null || true
mkdir -p "$AGENT_PLUGIN" 2>/dev/null || true
if cp -f bin/hik-ipc-plugin.exe "$HERE/sdk/lib/"*.dll "$AGENT_PLUGIN/" 2>/dev/null \
   && cp -rf "$HERE/sdk/lib/HCNetSDKCom" "$AGENT_PLUGIN/" 2>/dev/null \
   && cp -f "$HERE/plugin.yaml" "$HERE/schema.json" "$AGENT_PLUGIN/" 2>/dev/null; then
  echo "agent plugin: $AGENT_PLUGIN"
else
  echo "警告: 未能更新 $AGENT_PLUGIN（agent 可能仍在运行占用 exe）；停止 agent 后重跑即可。" >&2
fi

echo "built: $OUT/hik-ipc-plugin.exe"
echo
echo "run example:"
echo "  ./bin/zero-agent -config configs/agent.yaml"
