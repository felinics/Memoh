#!/bin/sh
# Check the embeddable crate against a chosen schema revision, without the Web or mobile workspaces.
set -eu
cd "$(dirname "$0")/../.."
revision=$(git rev-parse --verify "${1:-origin/main}^{commit}")
module=$(git rev-parse --show-prefix)
root=$(git rev-parse --show-toplevel)
dir=$(mktemp -d "${TMPDIR:-/tmp}/chat-core.XXXXXX")
printf 'Base: %s\nOutput: %s\n' "$revision" "$dir"
cd "$root"
core="${module}packages/chat-core"
set -- "$core/.gitignore" "$core/Cargo.toml" "$core/Cargo.lock" "$core/build.rs" "$core/baseline/schemas.txt" \
  "$core/src" "$core/include" "$core/tests/unit" "$core/tests/fixtures" "$core/tests/chat.rs" "$core/tests/client.rs" "$core/tests/protocol.rs"
git diff --binary "$revision" -- "$@" > "$dir/core.patch"
# Supply the device contract only when absent. Existing schemas belong to the chosen revision.
git diff --binary --diff-filter=A "$revision" -- "${module}api/proto/memoh/agentsession/v1/push.proto" >> "$dir/core.patch"
# A previous layout may lack individual paths, including the schema manifest.
git ls-tree -r --name-only "$revision" -- "$@" > "$dir/core.paths"
set -- "${module}api/proto/memoh"
while IFS= read -r file; do
  set -- "$@" "$file"
done < "$dir/core.paths"
git archive "$revision" -- "$@" > "$dir/schema.tar"
cd "$dir"
tar -xf schema.tar
if [ -s core.patch ]; then
  git apply --no-index --check core.patch
  git apply --no-index core.patch
fi
# Build scripts with the same crate name can reuse a descriptor from a different checkout.
export CARGO_TARGET_DIR="$dir/target"
cargo test --locked --manifest-path "$core/Cargo.toml"
