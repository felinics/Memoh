#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
sh mobile/build.sh
target="${CARGO_TARGET_DIR:-target}"
target=$(cd "$target" && pwd)
stage=$(mktemp -d "$target/mobile/package.XXXXXX")
mkdir -p "$stage/ios" "$stage/android" "$stage/examples" "$stage/contract"
cp mobile/MemohClient.swift mobile/MemohKeychain.swift "$target/mobile/generated/MemohCommands.swift" "$stage/ios/"
cp "$target/mobile/generated/MemohCommands.kt" "$stage/android/"
cp "$target"/mobile/generated/*.bin "$target"/mobile/generated/*.json "$stage/contract/"
cp mobile/MemohClient.kt mobile/MemohSession.kt mobile/MemohKeyStore.kt mobile/consumer-rules.pro "$stage/android/"
cp mobile/Smoke.kt mobile/Smoke.swift "$stage/examples/"
cp mobile/README.txt "$stage/"
cp mobile/Package.swift.in "$stage/Package.swift"
# Xcode merges static library headers from all binary targets into one include directory.
mkdir -p "$stage/Headers/MemohCore"
cp include/MemohCore.h include/module.modulemap "$stage/Headers/MemohCore/"
xcodebuild -create-xcframework \
  -library "$target/mobile/aarch64-apple-ios/libmemoh_core.a" -headers "$stage/Headers" \
  -library "$target/mobile/aarch64-apple-ios-sim/libmemoh_core.a" -headers "$stage/Headers" \
  -output "$stage/ios/MemohCore.xcframework"
for platform in iphoneos iphonesimulator; do
  sdk=$(xcrun --sdk "$platform" --show-sdk-path)
  suffix=
  if [ "$platform" = iphonesimulator ]; then suffix=-simulator; fi
  slice="$stage/ios/MemohCore.xcframework/ios-arm64$suffix"
  xcrun --sdk "$platform" swiftc -sdk "$sdk" -warnings-as-errors -swift-version 6 -target "arm64-apple-ios16.0$suffix" \
    -module-name MemohSDK -emit-library -I "$slice/Headers" "$stage/ios/MemohClient.swift" "$stage/ios/MemohKeychain.swift" "$stage/ios/MemohCommands.swift" \
    "$slice/libmemoh_core.a" -o "$target/mobile/link-$platform.dylib"
  xcrun vtool -show-build "$target/mobile/link-$platform.dylib"
done
cp "$target/mobile/memoh-client.aar" "$stage/android/"
(
  cd "$stage"
  find ios android examples contract Package.swift README.txt -type f | LC_ALL=C sort | xargs shasum -a 256 > SHA256SUMS
  shasum -a 256 -c SHA256SUMS
  zip -qr archive.zip ios android examples contract Package.swift README.txt SHA256SUMS
  mv archive.zip "$target/mobile/memoh-mobile-sdk.zip"
)
unzip -tq "$target/mobile/memoh-mobile-sdk.zip"
printf 'Output: %s\n' "$target/mobile/memoh-mobile-sdk.zip"
