#!/usr/bin/env node
//MISE description="Verify exported config JSON schemas have zero drift"
import { join } from "node:path";

import { compareDirs } from "../../lib/checks.mjs";
import { run, tempDir } from "../../lib/run.mjs";

const out = tempDir();
await run("go", ["run", "./server/tools/configschema", "-out", out]);
await compareDirs("deploy/configs/schemas", join(out, "schemas"));
