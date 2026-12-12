#!/usr/bin/env bash
#MISE description="Run OSS open-loop benchmark harness passing through CLI flags"
set -euo pipefail

exec go run ./server/tools/bench "$@"
