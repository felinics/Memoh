#!/usr/bin/env bash
#MISE description="Run devsim scenarios against local stack (SCENARIO=all|auth-onboarding, JSON=1)"
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../lib/common.sh
source "${SCRIPT_DIR}/../lib/common.sh"

run_oss_devsim -scenario="${SCENARIO:-all}"
