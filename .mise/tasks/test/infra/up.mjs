#!/usr/bin/env node
//MISE description="Start persistent local test PG18 (primary + events tmpfs), PgBouncer, Redis 8, and Redis 8 Cluster stack"
import { fail, run } from "../../../lib/run.mjs";
import { configureClusterPorts, isComplete, stackPorts, testCompose, testProject } from "../../../lib/test-infra.mjs";

const clusterPorts = configureClusterPorts();
await run("docker", testCompose(testProject, ["up", "-d", "--wait"]));

const ports = stackPorts(testProject, clusterPorts);
if (!isComplete(ports)) fail(`test-infra: failed to resolve the host ports of project ${testProject}`);
console.log(`Test infrastructure ready (project=${testProject}):
  postgres-test:        127.0.0.1:${ports.postgres}
  postgres-events-test: 127.0.0.1:${ports.events}
  pgbouncer-test:       127.0.0.1:${ports.pgbouncer}
  redis-test:           127.0.0.1:${ports.redis}
  redis-cluster-test:   ${ports.cluster.map((port) => `127.0.0.1:${port}`).join(",")}
Export endpoints into your shell with:
  eval "$(mise run test:infra:env)"`);
