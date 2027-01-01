#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
target="${CARGO_TARGET_DIR:-target}"
export CARGO_TARGET_DIR="$target"
mkdir -p "$target/mobile"
case "${1:-}" in
  --host)
    cargo run --locked --example mobile_contract -- "$target/mobile/generated"
    sh mobile/dependencies.sh "$target/mobile/deps"
    ;;
  "")
    sh mobile/android.sh
    for platform in aarch64-apple-ios aarch64-apple-ios-sim
    do
      cargo rustc --locked --release --lib --target "$platform" --crate-type staticlib
      mkdir -p "$target/mobile/$platform/include"
      cp "$target/$platform/release/libchat_core.a" "$target/mobile/$platform/libmemoh_core.a"
      cp include/* "$target/mobile/$platform/include/"
    done
    ;;
  *) echo 'Usage: sh mobile/build.sh [--host]' >&2; exit 1 ;;
esac
cargo rustc --locked --release --lib --crate-type staticlib
swiftc -D DEBUG -warnings-as-errors -swift-version 6 -I include mobile/MemohClient.swift mobile/MemohKeychain.swift "$target/mobile/generated/MemohCommands.swift" mobile/Smoke.swift "$target/release/libchat_core.a" -o "$target/mobile/smoke"
set -- "${ANDROID_NDK_HOME:?Set ANDROID_NDK_HOME to the installed Android NDK}"/toolchains/llvm/prebuilt/darwin-*
[ "$#" -eq 1 ] && [ -d "$1" ] || { echo 'Expected a single macOS NDK toolchain' >&2; exit 1; }
ndk=$1
clang -Wall -Wextra -Werror -dynamiclib -Iinclude -idirafter "$ndk/sysroot/usr/include" \
  mobile/jni.c "$target/release/libchat_core.a" -o "$target/mobile/libmemoh_core.dylib"
deps=$(printf '%s:' "$target"/mobile/deps/*.jar)
"${KOTLINC:-kotlinc}" -Werror -classpath "${deps%:}" mobile/MemohClient.kt mobile/MemohSession.kt "$target/mobile/generated/MemohCommands.kt" mobile/Smoke.kt -jvm-target 17 -include-runtime -d "$target/mobile/smoke.jar"
