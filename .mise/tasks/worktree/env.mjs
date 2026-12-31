#!/usr/bin/env node
//MISE description="Generate or refresh isolated ports in .worktree.env, avoiding slots in use (optional SLOT=0..29)"
import { serverEnv, slotPorts, writeWorktreeEnv } from "../../lib/worktree-env.mjs";

const env = await writeWorktreeEnv((slot) => serverEnv("MEMOH", slotPorts(slot)));
console.log(
  `  public=:${env.DEV_PUBLIC_PORT} web=:${env.DEV_WEB_PORT} pg=:${env.DEV_PG_PORT} mailpit=:${env.DEV_MAILPIT_HTTP_PORT}`,
);
