#!/usr/bin/env node
//MISE description="Run a non-interactive SQL query against local PG18 (SQL='...', ROLE=role_admin_ro, optional TENANT_ID=...)"
import { composeFiles, queryFromEnv } from "../../lib/stack.mjs";

await queryFromEnv(composeFiles);
