#!/usr/bin/env node
//MISE description="Run bounded continuous devsim load against dedicated local sim-load tenant (RPS=2, DURATION=5m)"
import { loadArgs, ossConfig, runDevsim } from "../../lib/stack.mjs";

await runDevsim(ossConfig(), loadArgs());
