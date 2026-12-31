#!/usr/bin/env node
//MISE description="Print shell exports for the running local test PG18 (primary + events), PgBouncer, Redis 8, and Redis 8 Cluster stack"
import { fail } from "../../../lib/run.mjs";
import { configureClusterPorts, endpoints, isComplete, stackPorts, testProject } from "../../../lib/test-infra.mjs";

const ports = stackPorts(testProject, configureClusterPorts());
if (!isComplete(ports)) {
  fail(`test:infra:env: test stack '${testProject}' is not running; start it with 'mise run test:infra:up'`);
}
for (const [key, value] of Object.entries(endpoints(ports))) console.log(`export ${key}='${value}'`);
