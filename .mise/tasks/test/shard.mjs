#!/usr/bin/env node
//MISE description="Run a deterministic mutually-exclusive OSS -race test shard (e2e, policy-jobs, or rest)"
import { capture, fail } from "../../lib/run.mjs";
import { goTestRace } from "../../lib/test-infra.mjs";
import { shards, templatePatterns } from "../../lib/test-shards.mjs";

const shard = process.argv[2];
const expected = "expected 'e2e', 'policy-jobs', or 'rest'";
if (!shard) fail(`test:shard: missing shard argument (${expected})`);
if (!Object.hasOwn(shards, shard)) fail(`test:shard: unknown OSS test shard '${shard}' (${expected})`);

process.env.GOWORK = "off";
const all = (await capture("go", ["list", "./...", ...templatePatterns])).split(/\r?\n/).filter(Boolean);
const packages = [...new Set(all)].sort().filter(shards[shard]);
if (packages.length === 0) fail(`test:shard: OSS '${shard}' shard matched 0 packages`);

console.log(`Running OSS '${shard}' shard (${packages.length} packages)...`);
await goTestRace(packages);
