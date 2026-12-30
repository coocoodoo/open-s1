#!/bin/bash
# Build or test the engine inside WSL (or any Linux).
#
#   tools/build_wsl.sh arm     build the printer program (32-bit ARM, uClibc)
#   tools/build_wsl.sh x64     build a program for this PC (for experiments)
#   tools/build_wsl.sh test    go vet + go test on this PC
#
# The source is copied to a work folder on the Linux side first, so the
# checkout on the Windows side is never changed by a build.  Results of
# "arm" and "x64" are copied back into dist/<target>/.
#
# The ARM compiler is Anycubic's rv1106 toolchain.  It is looked for in
# $ARMTC, then in ~/rv1106-toolchain, then in the submodule folder.
set -euo pipefail

MODE="${1:-arm}"
shift || true
SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
WORK="${WORK:-/tmp/open-s1-engine-build}"
export PATH="$PATH:/usr/local/go/bin:$HOME/go/bin"
TRIPLE=arm-rockchip830-linux-uclibcgnueabihf
CHELPER_OPT="-w -g -O2 -shared -fPIC -flto -fwhole-program -fno-use-linker-plugin"

find_armcc() {
  local d
  for d in "${ARMTC:-}" "$HOME/rv1106-toolchain/$TRIPLE" \
           "$SRC/rv1106-cross-compilation-toolchain/$TRIPLE"; do
    if [ -n "$d" ] && [ -x "$d/bin/$TRIPLE-gcc" ]; then
      echo "$d/bin/$TRIPLE-gcc"
      return 0
    fi
  done
  echo "ARM compiler not found (set ARMTC to the $TRIPLE folder)" >&2
  return 1
}

mkdir -p "$WORK"
rsync -a --delete \
  --exclude=.git --exclude=dist --exclude=graphify-out \
  --exclude=rv1106-cross-compilation-toolchain \
  --exclude='libc_helper.so' \
  "$SRC/" "$WORK/"
cd "$WORK"
VERSION="$(cd "$SRC" && git describe --always --dirty 2>/dev/null || echo unknown)"

case "$MODE" in
  arm)
    CC="$(find_armcc)"
    # shellcheck disable=SC2086
    # -s: no debug sections, which would carry the paths of the machine it was built on
    "$CC" $CHELPER_OPT -s -o project/chelper/libc_helper.so chelper/*.c
    GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=1 CC="$CC" \
      go build -trimpath -ldflags "-s -w" -o gklib ./main
    mkdir -p "$SRC/dist/arm"
    cp gklib project/chelper/libc_helper.so "$SRC/dist/arm/"
    echo "built dist/arm/gklib ($(stat -c %s gklib) bytes) from $VERSION"
    ;;
  x64)
    # shellcheck disable=SC2086
    gcc $CHELPER_OPT -o project/chelper/libc_helper.so chelper/*.c
    GOOS=linux GOARCH=amd64 CGO_ENABLED=1 CC=gcc \
      go build -trimpath -o gklib ./main
    mkdir -p "$SRC/dist/x64"
    cp gklib project/chelper/libc_helper.so "$SRC/dist/x64/"
    echo "built dist/x64/gklib ($(stat -c %s gklib) bytes) from $VERSION"
    ;;
  test)
    # shellcheck disable=SC2086
    gcc $CHELPER_OPT -o project/chelper/libc_helper.so chelper/*.c
    export LD_LIBRARY_PATH="$WORK/project/chelper" CGO_ENABLED=1
    go test -count=1 -timeout 180s "$@" ./...
    ;;
  *)
    echo "usage: $0 arm|x64|test" >&2
    exit 2
    ;;
esac
