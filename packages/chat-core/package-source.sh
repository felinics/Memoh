#!/bin/sh
set -eu
cd "$(dirname "$0")"
target="${CARGO_TARGET_DIR:-target}"
mkdir -p "$target"
target=$(cd "$target" && pwd)
stage=$(mktemp -d "$target/source.XXXXXX")
cd ../..

# Keep the build script's relative import intact. Never include a local target tree or tool cache.
set -- packages/chat-core/baseline/schemas.txt packages/chat-core/baseline/shared.protoset packages/chat-core/baseline.lock \
  packages/chat-core/Cargo.toml packages/chat-core/Cargo.lock packages/chat-core/build.rs \
  packages/chat-core/src/*.rs packages/chat-core/src/client/*.rs packages/chat-core/src/conversation/*.rs \
  packages/chat-core/examples/*.rs packages/chat-core/examples/commands/*.rs packages/chat-core/tests/*.rs packages/chat-core/tests/unit/*.rs packages/chat-core/tests/fixtures/*.json \
  packages/chat-core/include/* packages/chat-core/mobile/*.sh packages/chat-core/mobile/check-storage.py \
  packages/chat-core/mobile/Package.swift.in packages/chat-core/mobile/*.swift packages/chat-core/mobile/*.kt packages/chat-core/mobile/jni.c \
  packages/chat-core/mobile/consumer-rules.pro packages/chat-core/mobile/README.txt
while read -r schema; do
  set -- "$@" "api/proto/memoh/$schema"
done < packages/chat-core/baseline/schemas.txt
for path do
  test -f "$path" && test ! -L "$path" || exit 1
done
# Include the historical schema files at their original paths for SDK consumers.
mkdir -p "$stage/packages/chat-core"
(cd packages/chat-core && cargo run --locked --example mobile_contract -- "$stage/packages/chat-core/baseline" --sources)
shasum -a 256 "$@" > "$stage/SHA256SUMS"
zip -q "$stage/source.zip" "$@"
cd "$stage"
set -- packages/chat-core/baseline/memoh/*/*/*.proto
shasum -a 256 "$@" >> SHA256SUMS
zip -q source.zip "$@"
cat > README.txt <<'EOF'
Memoh shared data layer

The crate, tests, platform adapters and the protocol schemas are included.
Keep the relative directory layout. Build from this directory with Rust
and Cargo. The first build needs access to the locked dependencies.

shasum -a 256 -c SHA256SUMS
cargo test --locked --manifest-path packages/chat-core/Cargo.toml

To use the core from another Rust crate, add a path dependency on
packages/chat-core. Start with chat_core::Client::new(). See the command
examples in packages/chat-core/mobile/README.txt and the protocol tests
in packages/chat-core/tests/client.rs. The core does not open connections.

For the Android AAR alone, run sh packages/chat-core/mobile/android.sh on
macOS or Linux. Install Rust targets aarch64-linux-android and
x86_64-linux-android. Set ANDROID_NDK_HOME and ANDROID_HOME, select JDK 17+
and install Kotlin and Android SDK platform 36. Kotlin language version 2.2
is the tested default. Set KOTLIN_LANGUAGE_VERSION for a compatible compiler.
The complete Apple and Android package requires macOS with Xcode.
EOF
zip -q source.zip README.txt SHA256SUMS
unzip -tq source.zip
mv source.zip "$target/memoh-rust-core.zip"
printf 'Output: %s\n' "$target/memoh-rust-core.zip"
