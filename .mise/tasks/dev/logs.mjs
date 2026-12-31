#!/usr/bin/env node
//MISE description="Tail local Docker Compose logs (optional SERVICE=<name>)"
import { composeFiles, composeLogs } from "../../lib/stack.mjs";

await composeLogs(composeFiles);
