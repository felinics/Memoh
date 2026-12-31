#!/usr/bin/env node
//MISE description="Check installed toolchain versions, Docker status, and active local port overrides"
import * as doctor from "../lib/doctor.mjs";

console.log(`=== Memoh Toolchain Doctor (GOWORK=${process.env.GOWORK || "unset"}) ===`);
const tools = ["go", "node", "pnpm", "buf", "sqlc", "squawk", "golangci-lint", "air", "govulncheck", "git", "docker"];
const ok = doctor.checkTools(tools);
doctor.checkDocker();
doctor.checkWorktreeEnv();
await doctor.checkPorts(doctor.portChecks);
doctor.checkTestInfra();
doctor.finish(ok);
