import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";

import { changedPaths, chatImpact, hasChatCore } from "./chat-scope.mjs";

function fixture(t) {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), "chat-scope-"));
  t.after(() => fs.rmSync(root, { recursive: true, force: true }));
  return root;
}

test("selects Rust and TypeScript for shared changes and skips unrelated web edits", () => {
  for (const name of [
    "packages/chat-core/src/lib.rs",
    "packages/chat-core/tests/fixtures/turn.json",
    "api/proto/memoh/agentsession/v1/chat.proto",
    "apps/web/src/data/account/workspace-session.ts",
    "apps/web/src/data/sync/query-client.ts",
    "apps/web/src/data/transport/client.ts",
    "apps/web/vite.shared.mjs",
    "apps/web/vite.config.ts",
    "scripts/check-patched-deps.mjs",
    "patches/library.patch",
    "packages/ui",
    "apps/web/src/data/chat/chatTurn.ts",
    "apps/web/src/data/chat/chatShared.test.ts",
    "mise.toml",
    ".github/workflows/ci.yml",
  ]) assert.equal(chatImpact([name]).shared, true, name);
  assert.equal(chatImpact(["apps/web/src/App.tsx", "docs/self-hosting.md"]).shared, false);
});

test("rejects partial or deleted crates, schemas and shared test inputs", (t) => {
  const root = fixture(t);
  const core = "packages/chat-core";
  const inputs = {
    [`${core}/Cargo.toml`]: "",
    [`${core}/Cargo.lock`]: "",
    [`${core}/build.rs`]: "",
    [`${core}/baseline.lock`]: "",
    [`${core}/baseline/schemas.txt`]: "agentsession/v1/push.proto\niam/v1/types.proto\n",
    [`${core}/tests/compatibility.rs`]: "",
    [`${core}/tests/protocol.rs`]: "",
    [`${core}/tests/fixtures/turn.json`]: "{}",
    "apps/web/src/data/chat/chatShared.test.ts": "",
    "api/proto/memoh/agentsession/v1/push.proto": "",
    "api/proto/memoh/iam/v1/types.proto": "",
  };
  assert.equal(hasChatCore([], root), false);
  assert.throws(() => hasChatCore(Object.keys(inputs), root), /Cargo.toml/);
  for (const [name, content] of Object.entries(inputs)) {
    const file = path.join(root, name);
    fs.mkdirSync(path.dirname(file), { recursive: true });
    fs.writeFileSync(file, content);
  }
  assert.equal(hasChatCore([], root), true);
  for (const [name, content] of Object.entries(inputs)) {
    const file = path.join(root, name);
    fs.unlinkSync(file);
    assert.throws(() => hasChatCore([name], root), /Missing/, name);
    fs.writeFileSync(file, content);
  }
  fs.writeFileSync(path.join(root, core, "baseline/schemas.txt"), "iam/v1/types.proto\n");
  assert.throws(() => hasChatCore([], root), /push\.proto/);
});

test("retains both paths of a moved component on push and rejects unknown bases", (t) => {
  const root = fixture(t);
  const git = (...args) => execFileSync("git", args, { cwd: root, encoding: "utf8" }).trim();
  git("init", "-q");
  const old = "packages/chat-core/Cargo.toml";
  fs.mkdirSync(path.dirname(path.join(root, old)), { recursive: true });
  fs.writeFileSync(path.join(root, old), "manifest");
  git("add", old);
  const before = git("write-tree");
  git("mv", old, "Cargo.toml");
  const after = git("write-tree");
  const cwd = process.cwd();
  try {
    process.chdir(root);
    const files = changedPaths(before, after, "push");
    assert.deepEqual(files.sort(), ["Cargo.toml", old]);
    assert.throws(() => hasChatCore(files, root), /Cargo.toml/);
    assert.throws(() => changedPaths(""), /base revision/);
    assert.deepEqual(changedPaths("0".repeat(40), after, "push"), []);
  } finally {
    process.chdir(cwd);
  }
});

test("the required job uses pinned Rust and prepares the web runtime before Vitest", () => {
  const read = (file) => fs.readFileSync(path.join(import.meta.dirname, "../..", file), "utf8");
  const ci = read(".github/workflows/ci.yml").split("\n  proto-breaking:")[0];
  assert.match(ci, /fetch-depth: 0/);
  assert.match(ci, /github\.event\.pull_request\.base\.sha \|\| github\.event\.before/);
  assert.match(ci, /run: node \.github\/scripts\/chat-scope\.mjs/);
  assert.equal(ci.match(/uses: jdx\/mise-action@/g)?.length, 1);
  assert.match(ci, /if: steps\.scope\.outputs\.chat == 'true'\n +env:\n +CARGO_TARGET_DIR: \$\{\{ runner\.temp \}\}\/chat-core-target\n +run: \|\n +mise install rust\n +mise run chat:check/);
  const manifest = read("mise.toml");
  assert.match(manifest, /^rust = "\d+\.\d+\.\d+"$/m);
  assert.match(manifest, /dir = "packages\/chat-core"\nrun = "cargo test --locked --all-targets"/);
  const full = manifest.split('[tasks."check:static"]')[1].split("[tasks.")[0];
  assert.ok(full.includes("mise run chat:check"), "the isolated full check must run shared behavior tests");
  const task = manifest.split('[tasks."chat:check"]')[1].split("[tasks.")[0];
  let offset = 0;
  for (const step of [
    '{ task = "chat-core:test" }',
    "bash .mise/lib/init-ui.sh",
    "pnpm install --frozen-lockfile",
    "pnpm --dir apps/web run i18n:compile",
    "pnpm --dir apps/web exec vitest run src/data/chat/chatShared.test.ts",
  ]) {
    const at = task.indexOf(step, offset);
    assert.ok(at >= offset, step);
    offset = at + step.length;
  }
});
