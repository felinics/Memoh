#!/usr/bin/env node
//MISE description="Lint GitHub Actions workflows, Dockerfiles, and shell scripts"
import { lintCi } from "../../lib/checks.mjs";

await lintCi(["Dockerfile"]);
