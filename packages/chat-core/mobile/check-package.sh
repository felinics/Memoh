#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
target=${CARGO_TARGET_DIR:-target}
target=$(cd "$target" && pwd)
stage=$(mktemp -d "$target/mobile/verify.XXXXXX")
unzip -q "${1:-$target/mobile/memoh-mobile-sdk.zip}" -d "$stage"
(cd "$stage" && shasum -a 256 -c SHA256SUMS)
mkdir -p "$stage/run/deps" "$stage/dex"
swift package --package-path "$stage" --scratch-path "$stage/run/swift" --cache-path "$stage/run/cache" describe --type json > "$stage/run/manifest.json"
swift build --package-path "$stage" --scratch-path "$stage/run/swift" --cache-path "$stage/run/cache" --triple arm64-apple-ios16.0 --sdk "$(xcrun --sdk iphoneos --show-sdk-path)" --target MemohSDK
echo 'SwiftPM iOS target compiled'
python3 - "$stage" <<'PYTHON'
from pathlib import Path
import json, sys

root = Path(sys.argv[1])
manifest = json.loads((root / "run/manifest.json").read_bytes())
assert {p["name"] for p in manifest["products"]} == {"MemohSDK"}
assert {t["name"] for t in manifest["targets"]} == {"MemohCore", "MemohSDK"}
for version in ("baseline", "stream"):
    path = root / "contract" / version
    assert path.with_suffix(".bin").stat().st_size > 0
    routes = json.loads(path.with_suffix(".json").read_bytes())
    assert routes["sendCode"]["method"] == "SendEmailOTP"
    assert routes["sessions"]["tenant"] and routes["sessions"]["method"] == "ListConversations"
    assert ("deleteSession" in routes) == (version == "stream")
    assert ("probeAcpProvider" in routes) == (version == "stream")
    for op, method in (("setLoginMfa", "SetLoginMFA"),
                       ("completeLoginMfaWithRecoveryCode", "CompleteLoginMFAWithRecoveryCode")):
        assert (op in routes) == (version == "stream")
        if op in routes:
            assert routes[op]["service"] == "memoh.iam.v1.AccountService"
            assert routes[op]["method"] == method and not routes[op]["tenant"]
    assert all(r["request"] and r["response"] and r["service"] for r in routes.values())
    swift = (root / "ios/MemohCommands.swift").read_text()
    kotlin = (root / "android/MemohCommands.kt").read_text()
    for op in routes:
        assert f"func {op}(scope:" in swift, op
        assert f"fun {op}(scope:" in kotlin, op
    print(version, len(routes), "SDK routes verified")
assert not (root / "android/jniLibs").exists()
assert not (root / "ios/libmemoh_core.a").exists()
PYTHON
for platform in iphoneos iphonesimulator; do
  sdk=$(xcrun --sdk "$platform" --show-sdk-path)
  suffix=
  if [ "$platform" = iphonesimulator ]; then suffix=-simulator; fi
  slice="$stage/ios/MemohCore.xcframework/ios-arm64$suffix"
  xcrun --sdk "$platform" swiftc -sdk "$sdk" -warnings-as-errors -swift-version 6 -target "arm64-apple-ios16.0$suffix" \
    -I "$slice/Headers" "$stage/ios/MemohClient.swift" "$stage/ios/MemohKeychain.swift" "$stage/ios/MemohCommands.swift" "$stage/examples/Smoke.swift" "$slice/libmemoh_core.a" \
    -o "$stage/smoke-$platform"
  xcrun vtool -show-build "$stage/smoke-$platform"
done
unzip -q "$stage/android/memoh-client.aar" -d "$stage/aar"
expected_module=META-INF/memoh_client.kotlin_module
if ! modules=$(unzip -Z1 "$stage/aar/classes.jar" 'META-INF/*.kotlin_module') || [ "$modules" != "$expected_module" ]; then
  printf 'Expected only %s in AAR classes.jar, found %s\n' "$expected_module" "${modules:-none}" >&2
  exit 1
fi
echo "Kotlin module verified: $modules"
for abi in arm64-v8a x86_64; do
  cmp "$target/mobile/$abi/libmemoh_core.so" "$stage/aar/jni/$abi/libmemoh_core.so"
done
sdkroot=${ANDROID_HOME:-${ANDROID_SDK_ROOT:-"$HOME/Library/Android/sdk"}}
compiler=$(command -v "${KOTLINC:-kotlinc}")
stdlib=${KOTLIN_STDLIB:-"$(dirname "$compiler")/../lib/kotlin-stdlib.jar"}
set -- --lib "$sdkroot/platforms/${ANDROID_PLATFORM:-android-36}/android.jar" --classpath "$stdlib"
for dep in "$target"/mobile/deps/ok*.jar "$target"/mobile/deps/kotlinx*.jar; do
  set -- "$@" --classpath "$dep"
done
"$sdkroot/build-tools/${ANDROID_BUILD_TOOLS:-36.0.0}/d8" --min-api 26 --output "$stage/dex" "$@" "$stage/aar/classes.jar" > "$stage/d8.log" 2>&1 || {
  cat "$stage/d8.log" >&2
  exit 1
}
cat "$stage/d8.log"
if grep -Eq 'malformed kotlin.Metadata|Warning:|Error:' "$stage/d8.log"; then exit 1; fi
test -s "$stage/dex/classes.dex"

# The runners exercise the extracted adapters on macOS, using the matching host builds of Rust and JNI.
cp "$stage/aar/classes.jar" "$target"/mobile/deps/*.jar "$stage/run/deps/"
deps=$(printf '%s:' "$stage"/run/deps/*.jar)
"$compiler" -Werror -classpath "${deps%:}" "$stage/examples/Smoke.kt" -jvm-target 17 -include-runtime -d "$stage/run/smoke.jar"
cp "$target/mobile/libmemoh_core.dylib" "$stage/run/"
swiftc -D DEBUG -warnings-as-errors -swift-version 6 -I "$stage/ios/MemohCore.xcframework/ios-arm64/Headers" "$stage/ios/MemohClient.swift" "$stage/ios/MemohKeychain.swift" "$stage/ios/MemohCommands.swift" \
  "$stage/examples/Smoke.swift" "$target/release/libchat_core.a" -o "$stage/run/smoke"
"$stage/run/smoke" http://127.0.0.1:1 --retired "$stage/run/swift-marker"
java -Djava.library.path="$stage/run" -cp "$stage/run/smoke.jar:${deps%:}" org.memoh.client.SmokeKt \
  http://127.0.0.1:1 --retired "$stage/run/kotlin-marker"
python3 mobile/check-storage.py "$stage/run/smoke"
python3 mobile/check-storage.py java -Djava.library.path="$stage/run" -cp "$stage/run/smoke.jar:${deps%:}" org.memoh.client.SmokeKt
printf '%s\n' "$stage/run" > "$target/mobile/verified.path"
echo 'Both Apple links, AAR consumers, DEX and host builds verified.'
