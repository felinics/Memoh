#!/usr/bin/env bash
#MISE description="Non-interactively wipe local volumes, restart stack, and re-seed fixtures"
set -euo pipefail

docker compose -f deploy/dev/compose.yaml --profile obs --profile app down -v
docker compose -f deploy/dev/compose.yaml up -d --wait
mise run seed
