import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";

const core = "packages/chat-core";
const webTest = "apps/web/src/data/chat/chatShared.test.ts";

/** Include the old name of every removed or moved input, even on multi-commit pushes. */
export function changedPaths(base, head = "HEAD", event = "pull_request") {
  if (event === "push" && /^0{40}$/.test(base)) return [];
  if (!/^[0-9a-f]{7,64}$/i.test(base)) throw new Error("Missing or invalid CI base revision");
  const range = event === "push" ? `${base}..${head}` : `${base}...${head}`;
  return execFileSync("git", ["diff", "--no-renames", "-z", "--name-only", range, "--"], {
    encoding: "utf8",
    maxBuffer: 16 * 1024 * 1024,
  }).split("\0").filter(Boolean);
}

/** The shared behavior test also follows edits to the TypeScript implementation. */
export function chatImpact(files) {
  const native = files.some((file) =>
    file.startsWith(`${core}/`) ||
    file.startsWith("api/proto/") ||
    file === "mise.toml" ||
    file.startsWith(".mise/") ||
    file === ".github/workflows/ci.yml" ||
    file === ".github/scripts/chat-scope.mjs"
  );
  const shared = native || files.some((file) =>
    file.startsWith("apps/web/src/data/") ||
    file.startsWith("apps/web/vite") ||
    file.startsWith("patches/") ||
    file === "scripts/check-patched-deps.mjs" ||
    file === "packages/ui" ||
    file.startsWith("packages/core/src/chat-engine/") ||
    file.startsWith("packages/api-sdk/src/") ||
    file === "pnpm-lock.yaml" ||
    file === "pnpm-workspace.yaml" ||
    file === "package.json" ||
    file === "apps/web/package.json"
  );
  return { native, shared };
}

/** The checkout plus deleted paths covers both trees. Validate before deciding to skip tests. */
export function hasChatCore(files, root = ".") {
  const file = (name) => fs.lstatSync(path.join(root, name), { throwIfNoEntry: false })?.isFile();
  if (
    !fs.existsSync(path.join(root, core)) &&
    !file(webTest) &&
    !files.some((name) => name.startsWith(`${core}/`) || name === webTest)
  ) return false;

  const schemas = `${core}/baseline/schemas.txt`;
  for (const name of [
    `${core}/Cargo.toml`,
    `${core}/Cargo.lock`,
    `${core}/build.rs`,
    `${core}/baseline.lock`,
    schemas,
    `${core}/tests/compatibility.rs`,
    `${core}/tests/protocol.rs`,
    webTest,
  ]) {
    if (!file(name)) throw new Error(`Missing chat test input: ${name}`);
  }
  const names = fs.readFileSync(path.join(root, schemas), "utf8").trim().split(/\r?\n/);
  if (!names.includes("agentsession/v1/push.proto")) throw new Error(`Missing push.proto in ${schemas}`);
  for (const name of names) {
    if (!file(`api/proto/memoh/${name}`)) throw new Error(`Missing chat schema: ${name}`);
  }
  const fixtures = `${core}/tests/fixtures`;
  const samples = fs.readdirSync(path.join(root, fixtures));
  if (!samples.some((name) => name.endsWith(".json") && file(`${fixtures}/${name}`))) {
    throw new Error(`Missing shared JSON samples in ${fixtures}`);
  }
  return true;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const event = process.env.GITHUB_EVENT_NAME;
  const files = changedPaths(process.env.BASE_SHA, "HEAD", event);
  const run = hasChatCore(files) && (event === "push" || !files.length || chatImpact(files).shared);
  fs.appendFileSync(process.env.GITHUB_OUTPUT, `chat=${run}\n`);
}
