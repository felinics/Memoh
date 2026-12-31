#!/usr/bin/env node
//MISE description="Compare two or more benchstat benchmark output files via golang.org/x/perf/cmd/benchstat"
import { run } from "../../lib/run.mjs";

const files = process.argv.slice(2);
if (files.length < 2) {
  console.error("Usage: mise run bench:compare -- <baseline.txt> <candidate.txt>");
  process.exit(1);
}
await run("go", ["run", "golang.org/x/perf/cmd/benchstat@v0.0.0-20261117185222-4febdb082b2c", ...files]);
