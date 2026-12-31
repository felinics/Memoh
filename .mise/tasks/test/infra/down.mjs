#!/usr/bin/env node
//MISE description="Stop and remove persistent local test PG18, PgBouncer, and Redis 8 stack"
import { run } from "../../../lib/run.mjs";
import { testCompose, testProject } from "../../../lib/test-infra.mjs";

await run("docker", testCompose(testProject, ["down", "-v", "--remove-orphans"]));
