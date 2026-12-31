#!/usr/bin/env node
//MISE description="Inspect River background job counts by queue and state"
import { composeFiles, jobsStatus } from "../../lib/stack.mjs";

await jobsStatus(composeFiles);
