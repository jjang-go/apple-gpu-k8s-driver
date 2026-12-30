#!/usr/bin/env bash
# macOS Apple Silicon용 Metal 활성화 llama.cpp rpc-server 빌드 헬퍼.
# 기본값: LLAMA_CPP_REF=v1.2.0, OUT_BIN=./bin/rpc-server
set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
WORKDIR="${TMPDIR:-/tmp}/llama-cpp-build-$$"
LLAMA_CPP_REF="${LLAMA_CPP_REF:-v1.2.0}"
OUT_BIN="${OUT_BIN:-${REPO_ROOT}/bin/rpc-server}"

cleanup() {
  rm -rf "$WORKDIR"
}
trap cleanup EXIT

if ! command -v cmake >/dev/null 2>&1; then
  echo "cmake가 필요합니다: brew install cmake" >&2
  exit 1
fi

mkdir -p "$(dirname "$OUT_BIN")"
git clone --depth 1 --branch "$LLAMA_CPP_REF" https://github.com/ggml-org/llama.cpp.git "$WORKDIR"
cmake -S "$WORKDIR" -B "$WORKDIR/build" \
  -DCMAKE_BUILD_TYPE=Release \
  -DBUILD_SHARED_LIBS=OFF \
  -DGGML_METAL=ON \
  -DGGML_RPC=ON \
  -DLLAMA_BUILD_TESTS=OFF \
  -DLLAMA_BUILD_EXAMPLES=OFF \
  -DLLAMA_BUILD_SERVER=OFF
cmake --build "$WORKDIR/build" --target ggml-rpc-server -j "$(sysctl -n hw.ncpu)"

if [ -f "$WORKDIR/build/bin/rpc-server" ]; then
  cp "$WORKDIR/build/bin/rpc-server" "$OUT_BIN"
elif [ -f "$WORKDIR/build/bin/ggml-rpc-server" ]; then
  cp "$WORKDIR/build/bin/ggml-rpc-server" "$OUT_BIN"
else
  echo "빌드된 rpc-server 바이너리를 찾지 못했습니다." >&2
  exit 1
fi

chmod +x "$OUT_BIN"
echo "빌드 완료: $OUT_BIN (llama.cpp ${LLAMA_CPP_REF})"
