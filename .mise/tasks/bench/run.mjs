#!/usr/bin/env node
//MISE description="Run OSS open-loop benchmark harness passing through CLI flags"
import { run } from "../../lib/run.mjs";

await run("go", ["run", "./server/tools/bench", ...process.argv.slice(2)]);
