#!/usr/bin/env bash
# Проверка build-wasm.sh на подложенных инструментах:
#  1) поддельный clang в старом месте распаковки не исполняется;
#  2) пересборка даёт тот же sha, что закоммиченный qjs.wasm;
#  3) подменённый архив в кэше отвергается по контрольной сумме.
# Работает на копии кэша архивов во временной папке. Скрипт пересобирает
# sandbox/qjs.wasm и после проверки восстанавливает его из git, поэтому
# отказывается работать, если в нём есть незакоммиченные изменения.
set -euo pipefail

REPO=$(cd "$(dirname "$0")/../.." && pwd)
CACHE=${TOOLCHAIN_DIR:-"$REPO/.toolchain"}/cache
if ! git -C "$REPO" diff --quiet -- sandbox/qjs.wasm; then
  echo "sandbox/qjs.wasm has uncommitted changes; commit or restore it first" >&2
  exit 1
fi
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"; git -C "$REPO" checkout -q -- sandbox/qjs.wasm' EXIT

mkdir -p "$WORK/tc/cache" "$WORK/tc/wasi-sdk-34.0/bin" "$WORK/tc/binaryen-133/bin"
cp "$CACHE"/*.tar.gz "$WORK/tc/cache/"
for tool in wasi-sdk-34.0/bin/clang binaryen-133/bin/wasm-opt; do
  printf '#!/bin/sh\ntouch "%s/planted-ran"\nexit 1\n' "$WORK" > "$WORK/tc/$tool"
  chmod +x "$WORK/tc/$tool"
done

TOOLCHAIN_DIR="$WORK/tc" "$REPO/sandbox/scripts/build-wasm.sh" >/dev/null
if [[ -e "$WORK/planted-ran" ]]; then
  echo "FAIL: a planted tool from the toolchain dir was executed" >&2
  exit 1
fi
echo "ok: planted tools are ignored"

# Пересборка воспроизводима: sha равен закоммиченному qjs.wasm.
committed=$(git -C "$REPO" show HEAD:sandbox/qjs.wasm | shasum -a 256 | cut -d' ' -f1)
rebuilt=$(shasum -a 256 "$REPO/sandbox/qjs.wasm" | cut -d' ' -f1)
if [[ "$committed" != "$rebuilt" ]]; then
  echo "FAIL: rebuilt qjs.wasm $rebuilt differs from the committed $committed" >&2
  exit 1
fi
echo "ok: rebuild matches the committed qjs.wasm"

archive=$(ls "$WORK/tc/cache"/binaryen-*.tar.gz)
printf 'x' >> "$archive"
if TOOLCHAIN_DIR="$WORK/tc" "$REPO/sandbox/scripts/build-wasm.sh" >/dev/null 2>"$WORK/err"; then
  echo "FAIL: a tampered archive was accepted" >&2
  exit 1
fi
grep -q "checksum mismatch" "$WORK/err" || { cat "$WORK/err" >&2; exit 1; }
echo "ok: tampered archive is rejected"
