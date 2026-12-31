#!/usr/bin/env node
//MISE description="Lint SQL migration Up sections with Squawk for PostgreSQL 18 lock safety"
import { globSync, readFileSync } from "node:fs";

import { attempt, fail } from "../../lib/run.mjs";

const [dir = "server/db/migrations", config = ".squawk.toml"] = process.argv.slice(2);
const files = globSync(`${dir}/**/*.sql`).sort();
if (files.length === 0) fail(`migration:squawk: no .sql files found in ${dir}`);

const annotation = (line) => /^\s*--\s*\+goose\s+(up|down|no\s+transaction)(\s|$)/i.exec(line)?.[1].toLowerCase();

let failed = false;
for (const file of files) {
  // Keep only the "-- +goose Up" section, with blank lines in place of the rest to preserve line numbers.
  let inUp = false;
  let seenDown = false;
  let transaction = true;
  const lines = readFileSync(file, "utf8").split("\n").map((line) => {
    const kind = annotation(line);
    if (kind === "up") {
      inUp = true;
      return "";
    }
    if (kind === "down") {
      inUp = false;
      seenDown = true;
    } else if (kind && !seenDown) {
      transaction = false;
    }
    return inUp ? line : "";
  });
  const mode = transaction ? "--assume-in-transaction" : "--no-assume-in-transaction";
  const args = ["-c", config, "--pg-version=18", "--reporter=gcc", mode, `--stdin-filepath=${file}`];
  const { code } = await attempt("squawk", args, { input: lines.join("\n") });
  if (code === 127) process.exit(code);
  if (code !== 0) failed = true;
}
if (failed) process.exit(1);
