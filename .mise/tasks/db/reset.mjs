#!/usr/bin/env node
//MISE description="Non-interactively wipe local volumes, restart stack, and re-seed fixtures"
import { seedOss } from "../../lib/seed.mjs";
import { compose, composeFiles } from "../../lib/stack.mjs";

await compose(composeFiles, ["--profile", "obs", "--profile", "app", "down", "-v"]);
await compose(composeFiles, ["up", "-d", "--wait"]);
await seedOss();
