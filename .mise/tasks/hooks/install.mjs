#!/usr/bin/env node
//MISE description="Configure Git core.hooksPath to .githooks when present"
import { existsSync } from "node:fs";
import { join } from "node:path";

import { attempt, run } from "../../lib/run.mjs";

const { code, output } = await attempt("git", ["rev-parse", "--show-toplevel"], { capture: true });
const top = output.trim();
if (code !== 0) {
  console.log("hooks:install: not inside a Git worktree; skipping");
} else if (existsSync(join(top, ".githooks"))) {
  await run("git", ["config", "core.hooksPath", ".githooks"]);
  console.log("Configured git core.hooksPath=.githooks");
} else {
  console.log(`hooks:install: no .githooks directory found at ${top}; skipping`);
}
