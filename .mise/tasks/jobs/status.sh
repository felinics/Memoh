#!/usr/bin/env bash
#MISE description="Inspect River background job counts by queue and state"
set -euo pipefail

docker compose -f deploy/dev/compose.yaml exec -T \
  -e PAGER=cat -e PGPASSWORD=postgres_dev postgres \
  psql -X -v ON_ERROR_STOP=1 -U postgres -d memoh -c \
  "SELECT queue, state, count(*) AS jobs, min(scheduled_at) AS oldest_scheduled_at, max(attempted_at) AS latest_attempt_at FROM public.river_job GROUP BY queue, state ORDER BY queue, state;"
