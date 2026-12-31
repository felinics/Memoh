#!/usr/bin/env node
//MISE description="Verify Go sources (gofumpt/gci) and Protobuf schemas have zero formatting drift"
import { checkFormat } from "../../lib/checks.mjs";

await checkFormat(["./...", "./server/domains/_template/..."], "Go");
