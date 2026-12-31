#!/usr/bin/env node
//MISE description="Run incremental golangci-lint v2 on all changed Go packages (BASE_REV=HEAD~1, STAGED_ONLY=0|1)"
import { lintChanged } from "../../lib/checks.mjs";

await lintChanged({
  lintArgs: [],
  allPackages: ["./...", "./server/domains/_template/..."],
  configFiles: [".golangci.yml", "go.mod", "go.sum"],
  label: "Go",
});
