#!/usr/bin/env bash
# Воспроизводимая сборка sandbox/qjs.wasm из QuickJS-ng (подмодуль qjswasm/quickjs)
# и sandbox/csrc/sandbox.c.
#
# Инструменты закреплены версиями и контрольными суммами ниже. Архивы релизов
# кэшируются в $TOOLCHAIN_DIR/cache (по умолчанию .toolchain/ в корне
# репозитория); нет архива — скрипт скачивает его с GitHub в новую пустую
# папку. Перед каждой сборкой сумма архива сверяется заново, и инструменты
# распаковываются из него в чистую sandbox/build/toolchain: ничего из
# распакованного ранее не исполняется. Прав администратора не требуется.
set -euo pipefail

WASI_SDK_VERSION=34.0
WASI_SDK_TAG=wasi-sdk-34
BINARYEN_VERSION=133
# Коммит quickjs-ng, на который указывает подмодуль (v0.10.1-72-gd01ca44).
QUICKJS_COMMIT=d01ca4491fb24ccfeccb4c7394e28a3b21fd5986
# Теневой стек C внутри wasm. Предел стека QuickJS (Limits.StackBytes)
# должен быть заметно меньше: см. MaxStackBytes в limits.go.
WASM_STACK_SIZE=2097152
# Сколько тиков счётчика прерываний QuickJS (из 10 000 между опросами)
# списывать за вызов встроенной функции на C. 10000 — опрос после каждого
# такого вызова. Значение закреплено: на нём держится то, что скрипт не
# выполняет ни одного вызова после обрыва моста (sandbox.c проверяет его
# при компиляции). Замер цены — docs/sandbox-results.md.
NATIVE_CALL_TICKS=10000

# Контрольные суммы релизных архивов (поле digest на странице релиза GitHub).
wasi_sdk_sha256() {
  case $1 in
    arm64-macos) echo 9c59398106b417f8f14913380fdf0097a8cc0ff4af9eb3ce0065a859e88d49e9 ;;
    x86_64-macos) echo 87d27fa8adc68dee59bfbf2e22a6d34ef717c34d6bf1d8af2a56fc929d9ce0eb ;;
    arm64-linux) echo f7e243dff54d60bcc576e94d6166b69f410f2500ae4a9ceef34315be10e77971 ;;
    x86_64-linux) echo b761e3a0721dbae9c09a0059e5fdb2bf917d1b4a8a7b430fb3b5aafb0984b2c4 ;;
  esac
}
binaryen_sha256() {
  case $1 in
    arm64-macos) echo ad66da82ac13f163e424b1643f16c6dfcccc98b5966296b43e52d3cab04f84a8 ;;
    x86_64-macos) echo 13a9b90be775c6389ce3d1f879cb8627bea56708ba8c122983941d53a8199b95 ;;
    aarch64-linux) echo 89c07ea56faf38d0fbecf36ca8ec0721756716185f265b568e133d427f299bf8 ;;
    x86_64-linux) echo 2dc9c7813f5375db93d96ead4b78222fcc3e2677bbb832297af4797782a37489 ;;
  esac
}

REPO=$(cd "$(dirname "$0")/../.." && pwd)
SANDBOX="$REPO/sandbox"
TOOLCHAIN_DIR=${TOOLCHAIN_DIR:-"$REPO/.toolchain"}
BUILD="$SANDBOX/build"
OUT="$SANDBOX/qjs.wasm"

host_platform() {
  local os arch
  case "$(uname -s)" in
    Darwin) os=macos ;;
    Linux) os=linux ;;
    *) echo "unsupported OS: $(uname -s)" >&2; exit 1 ;;
  esac
  case "$(uname -m)" in
    arm64|aarch64) arch=arm64 ;;
    x86_64|amd64) arch=x86_64 ;;
    *) echo "unsupported arch: $(uname -m)" >&2; exit 1 ;;
  esac
  echo "$arch-$os"
}

sha256() {
  if command -v sha256sum >/dev/null; then sha256sum "$1" | cut -d' ' -f1
  else shasum -a 256 "$1" | cut -d' ' -f1; fi
}

# fetch <url> <sha256> <dest-dir>: берёт архив из кэша $TOOLCHAIN_DIR/cache
# или скачивает его в новую пустую папку, сверяет сумму и распаковывает
# в пустой dest-dir.
fetch() {
  local url=$1 want=$2 dest=$3 name cached dl got
  name=$(basename "$url")
  cached="$TOOLCHAIN_DIR/cache/$name"
  mkdir -p "$TOOLCHAIN_DIR/cache"
  if [[ ! -f "$cached" ]]; then
    dl=$(mktemp -d "$TOOLCHAIN_DIR/dl.XXXXXX")
    echo "downloading $url" >&2
    curl -sSLf -o "$dl/$name" "$url"
    mv "$dl/$name" "$cached"
    rmdir "$dl"
  fi
  got=$(sha256 "$cached")
  if [[ "$got" != "$want" ]]; then
    echo "checksum mismatch for $name: got $got, want $want; removing the cached archive" >&2
    rm -f "$cached"
    exit 1
  fi
  mkdir -p "$dest"
  tar -xzf "$cached" -C "$dest" --strip-components=1
}

ensure_tools() {
  local plat bplat
  plat=$(host_platform)
  WASI_SDK="$BUILD/toolchain/wasi-sdk"
  fetch "https://github.com/WebAssembly/wasi-sdk/releases/download/$WASI_SDK_TAG/wasi-sdk-$WASI_SDK_VERSION-$plat.tar.gz" \
    "$(wasi_sdk_sha256 "$plat")" "$WASI_SDK"
  bplat=$plat
  [[ "$plat" == arm64-linux ]] && bplat=aarch64-linux
  BINARYEN="$BUILD/toolchain/binaryen"
  fetch "https://github.com/WebAssembly/binaryen/releases/download/version_$BINARYEN_VERSION/binaryen-version_$BINARYEN_VERSION-$bplat.tar.gz" \
    "$(binaryen_sha256 "$bplat")" "$BINARYEN"
}

ensure_quickjs() {
  local dir="$REPO/qjswasm/quickjs" head
  if [[ ! -f "$dir/quickjs.c" ]]; then
    git -C "$REPO" submodule update --init qjswasm/quickjs
  fi
  head=$(git -C "$dir" rev-parse HEAD)
  if [[ "$head" != "$QUICKJS_COMMIT" ]]; then
    echo "qjswasm/quickjs is at $head, want $QUICKJS_COMMIT" >&2
    exit 1
  fi
  # diff HEAD видит и проиндексированные правки, а не только рабочее дерево.
  if ! git -C "$dir" diff --quiet HEAD; then
    echo "qjswasm/quickjs has local changes; the build needs a clean checkout" >&2
    exit 1
  fi
}

build() {
  mkdir -p "$BUILD/src"
  local q="$REPO/qjswasm/quickjs"
  cp "$q"/{quickjs.c,quickjs.h,quickjs-atom.h,quickjs-opcode.h,quickjs-c-atomics.h} "$BUILD/src/"
  cp "$q"/{cutils.c,cutils.h,dtoa.c,dtoa.h,libregexp.c,libregexp.h,libregexp-opcode.h} "$BUILD/src/"
  cp "$q"/{libunicode.c,libunicode.h,libunicode-table.h,list.h,builtin-array-fromasync.h} "$BUILD/src/"
  cp "$SANDBOX/csrc/"{sandbox.c,profile.h} "$BUILD/src/"
  (cd "$BUILD/src" && patch -s -p1 < "$SANDBOX/csrc/quickjs-sandbox.patch")
  # Точки профилировщика — отдельным патчем поверх основного.
  (cd "$BUILD/src" && patch -s -p1 < "$SANDBOX/csrc/quickjs-profile.patch")
  # Ускорение регулярок (docs/regexp-speed.md).
  (cd "$BUILD/src" && patch -s -p1 < "$SANDBOX/csrc/quickjs-regexp.patch")

  local cc="$WASI_SDK/bin/clang"
  local cflags=(
    --target=wasm32-wasip1 --sysroot="$WASI_SDK/share/wasi-sysroot"
    -O2 -DNDEBUG -D_GNU_SOURCE -DSANDBOX_WASI_STACK_LIMIT -DSANDBOX_NATIVE_CALL_TICKS=$NATIVE_CALL_TICKS -DSANDBOX_PROPERTY_POLL -DSANDBOX_SIZE_CHECKS -DSANDBOX_STRING_POLL
    -D_WASI_EMULATED_SIGNAL -D_WASI_EMULATED_PROCESS_CLOCKS
    -fno-ident -ffile-prefix-map="$BUILD/src"=. -ffile-prefix-map="$BUILD/toolchain"=/toolchain -Wno-everything
  )
  local objs=()
  for f in quickjs cutils dtoa libregexp libunicode sandbox; do
    "$cc" "${cflags[@]}" -c "$BUILD/src/$f.c" -o "$BUILD/$f.o"
    objs+=("$BUILD/$f.o")
  done
  "$cc" "${cflags[@]}" -mexec-model=reactor \
    -Wl,--stack-first -Wl,-z,stack-size=$WASM_STACK_SIZE \
    -Wl,--strip-debug -Wl,--no-export-dynamic \
    -lwasi-emulated-signal -lwasi-emulated-process-clocks \
    "${objs[@]}" -o "$BUILD/qjs.raw.wasm"
  "$BINARYEN/bin/wasm-opt" -O3 --strip-debug --strip-producers \
    "$BUILD/qjs.raw.wasm" -o "$OUT"
  echo "built $OUT sha256=$(sha256 "$OUT") size=$(wc -c < "$OUT" | tr -d ' ')"
}

rm -rf "$BUILD"
ensure_quickjs
ensure_tools
build
