#!/usr/bin/env bash
#MISE description="Tail local Docker Compose logs (optional SERVICE=<name>)"
set -euo pipefail

if [ -n "${SERVICE:-}" ]; then
  exec docker compose -f deploy/dev/compose.yaml --profile obs --profile app logs -f --tail=100 "${SERVICE}"
fi
exec docker compose -f deploy/dev/compose.yaml --profile obs --profile app logs -f --tail=100
