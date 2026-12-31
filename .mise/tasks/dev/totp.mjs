#!/usr/bin/env node
//MISE description="Compute a live 6-digit TOTP code for seeded admin-2 or any pasted Base32 secret / otpauth:// URI (RAW=1, NO_CLIP=1)"
import { join } from "node:path";

import { printCode } from "../../lib/clipboard.mjs";
import { capture } from "../../lib/run.mjs";

const moduleDir = join(import.meta.dirname, "../../..");
const secret = process.argv[2] || process.env.SECRET;
const args = ["-totp", "-json"];
if (process.env.SEED) args.push(`-seed=${process.env.SEED}`);
if (secret) args.push(`-totp-secret=${secret}`);

const totp = JSON.parse(await capture("go", ["-C", moduleDir, "run", "./server/cmd/seed", ...args]));
printCode("TOTP", totp.code, `valid ${totp.remaining_seconds}s · ${totp.account}`);
