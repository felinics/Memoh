#!/usr/bin/env bash
#MISE description="Stop and remove persistent local test PG18, PgBouncer, and Redis 8 stack"
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../../../lib/test-infra.sh
source "${script_dir}/../../../lib/test-infra.sh"

compose_file="$(test_infra_compose_file)"
project="${MEMOH_TEST_COMPOSE_PROJECT:-memoh-test}"

docker compose -p "${project}" -f "${compose_file}" down -v --remove-orphans
