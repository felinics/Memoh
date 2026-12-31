#!/usr/bin/env node
//MISE description="Run migrations, load parameterized idempotent dev fixtures, and sync Mock OIDC (PROFILE=minimal|rich|scale, SPEC=, SEED=, AT=, SCALE=, JSON=1)"
import { seedOss } from "../lib/seed.mjs";

await seedOss(process.argv.slice(2));
