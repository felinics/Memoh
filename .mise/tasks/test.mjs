#!/usr/bin/env node
//MISE description="Build binaries and run full -race test suite (including server/domains/_template and integration tests)"
import { run } from "../lib/run.mjs";
import { goTestRace } from "../lib/test-infra.mjs";
import { templatePatterns } from "../lib/test-shards.mjs";

await run("go", ["build", "./server/cmd/...", "./cli/...", "./daemon/..."]);
await goTestRace(["./...", ...templatePatterns]);
