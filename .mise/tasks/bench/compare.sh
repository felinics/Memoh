#!/usr/bin/env bash
#MISE description="Compare two or more benchstat benchmark output files via golang.org/x/perf/cmd/benchstat"
set -euo pipefail

if [ "$#" -lt 2 ]; then
  echo "Usage: mise run bench:compare -- <baseline.txt> <candidate.txt>" >&2
  exit 1
fi
exec go run golang.org/x/perf/cmd/benchstat@v0.0.0-20261117185222-4febdb082b2c "$@"
