#!/usr/bin/env node
//MISE description="Scaffold a UTC-timestamped Goose SQL migration under server/db/migrations (<slug>)"
import { newMigration } from "../../lib/checks.mjs";
import { fail } from "../../lib/run.mjs";

const [name, ...rest] = process.argv.slice(2);
if (name === undefined || rest.length > 0) fail("Usage: mise run migration:new -- <snake_case_name>");
newMigration({
  name,
  dir: "server/db/migrations",
  peerDir: process.env.PEER_MIGRATIONS_DIR,
  schema: "public",
  objects: "public.<prefix>_*",
});
