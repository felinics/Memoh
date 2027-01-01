#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
target="${CARGO_TARGET_DIR:-target}"
mkdir -p "$target/mobile"
target=$(cd "$target" && pwd)
export CARGO_TARGET_DIR="$target"
stage=$(mktemp -d "$target/mobile/android.XXXXXX")
case "$(uname -s)" in
  Darwin) host=darwin ;;
  Linux) host=linux ;;
  *) echo 'Use the Android NDK on Linux or macOS' >&2; exit 1 ;;
esac
set -- "${ANDROID_NDK_HOME:?Set ANDROID_NDK_HOME to the installed Android NDK}"/toolchains/llvm/prebuilt/"$host"-*
[ "$#" -eq 1 ] && [ -d "$1" ] || { echo "Expected a single $host NDK toolchain" >&2; exit 1; }
ndk=$1
for arch in aarch64 x86_64; do
  cargo rustc --locked --release --lib --target "$arch-linux-android" --crate-type staticlib
  abi=$arch
  if [ "$arch" = aarch64 ]; then abi=arm64-v8a; fi
  mkdir -p "$target/mobile/$abi"
  "$ndk/bin/$arch-linux-android26-clang" -Wall -Wextra -Werror -shared -fPIC -Iinclude mobile/jni.c \
    "$target/$arch-linux-android/release/libchat_core.a" -Wl,--no-undefined,-z,max-page-size=16384 -ldl -lm -llog \
    -o "$target/mobile/$abi/libmemoh_core.so"
  "$ndk/bin/llvm-strip" --strip-unneeded "$target/mobile/$abi/libmemoh_core.so"
  "$ndk/bin/llvm-nm" -D "$target/mobile/$abi/libmemoh_core.so" | grep Java_org_memoh_client_MemohClient_bind
done
cargo run --locked --example mobile_contract -- "$target/mobile/generated"
sh mobile/dependencies.sh "$target/mobile/deps"
aar="$stage/library"
mkdir -p "$aar"
mkdir -p "$aar/jni"
cp -R "$target/mobile/arm64-v8a" "$target/mobile/x86_64" "$aar/jni/"
cp mobile/consumer-rules.pro "$aar/proguard.txt"
sdkroot=${ANDROID_HOME:-${ANDROID_SDK_ROOT:-"$HOME/Library/Android/sdk"}}
android="$sdkroot/platforms/${ANDROID_PLATFORM:-android-36}/android.jar"
test -r "$android" || { echo "Missing Android platform: $android" >&2; exit 1; }
deps=$(printf '%s:' "$target"/mobile/deps/ok*.jar "$target"/mobile/deps/kotlinx*.jar)
# Publish Kotlin metadata readable by the bundled Android 36 dex compiler.
"${KOTLINC:-kotlinc}" -language-version "${KOTLIN_LANGUAGE_VERSION:-2.2}" -module-name memoh_client -Werror -classpath "$deps$android" mobile/MemohClient.kt mobile/MemohSession.kt mobile/MemohKeyStore.kt "$target/mobile/generated/MemohCommands.kt" -jvm-target 17 -d "$aar/classes.jar"
cat > "$aar/AndroidManifest.xml" <<'XML'
<manifest xmlns:android="http://schemas.android.com/apk/res/android" package="org.memoh.client">
  <uses-sdk android:minSdkVersion="26"/>
  <uses-permission android:name="android.permission.INTERNET"/>
</manifest>
XML
(cd "$aar" && zip -qr "$stage/memoh-client.aar" AndroidManifest.xml classes.jar jni proguard.txt)
unzip -tq "$stage/memoh-client.aar"
mv "$stage/memoh-client.aar" "$target/mobile/memoh-client.aar"
printf 'Output: %s\n' "$target/mobile/memoh-client.aar"
