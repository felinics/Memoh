#!/usr/bin/env node
//MISE description="Run devsim scenarios against local stack (SCENARIO=all|auth-onboarding, JSON=1)"
import { scenarioArgs, ossConfig, runDevsim } from "../lib/stack.mjs";

await runDevsim(ossConfig(), scenarioArgs());
