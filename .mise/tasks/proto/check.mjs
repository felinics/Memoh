#!/usr/bin/env node
//MISE description="Verify buf format, buf lint, and zero drift in Go/Web generated Protobuf stubs"
import { cpSync } from "node:fs";
import { join } from "node:path";

import { compareDirs } from "../../lib/checks.mjs";
import { run, tempDir } from "../../lib/run.mjs";
import { installWebDeps } from "../../lib/stack.mjs";

await run("buf", ["format", "-d", "--exit-code"]);
await run("buf", ["lint"]);
await installWebDeps();

const generated = ["api/gen/go", "packages/api-sdk/src/gen"];
const before = tempDir();
for (const dir of generated) cpSync(dir, join(before, dir), { recursive: true });
await run("buf", ["generate"]);
await run("pnpm", ["run", "generate"]);
for (const dir of generated) await compareDirs(join(before, dir), dir);
