#!/usr/bin/env bash
#MISE description="Run a deterministic mutually-exclusive OSS -race test shard (e2e, policy-jobs, or rest)"
set -euo pipefail

shard="${1:-}"
if [ -z "${shard}" ]; then
  echo "test:shard: missing shard argument (expected 'e2e', 'policy-jobs', or 'rest')" >&2
  exit 1
fi

export GOWORK="off"

oss_e2e_regex='^github\.com/felinics/memoh/v2/(server/e2e|server/cmd/seed)(/|$)'
oss_policy_jobs_regex='^github\.com/felinics/memoh/v2/(server/policy|server/kernel/jobs)(/|$)'
all_pkgs="$(go list ./... ./server/domains/_template ./server/domains/_template/public ./server/domains/_template/internal/... | LC_ALL=C sort -u)"

pkgs=()
case "${shard}" in
  e2e)
    while IFS= read -r pkg; do
      [ -n "${pkg}" ] && pkgs+=("${pkg}")
    done < <(printf '%s\n' "${all_pkgs}" | grep -E "${oss_e2e_regex}" || true)
    ;;
  policy-jobs)
    while IFS= read -r pkg; do
      [ -n "${pkg}" ] && pkgs+=("${pkg}")
    done < <(printf '%s\n' "${all_pkgs}" | grep -E "${oss_policy_jobs_regex}" || true)
    ;;
  rest)
    while IFS= read -r pkg; do
      [ -n "${pkg}" ] && pkgs+=("${pkg}")
    done < <(printf '%s\n' "${all_pkgs}" | grep -vE "${oss_e2e_regex}" | grep -vE "${oss_policy_jobs_regex}" || true)
    ;;
  *)
    echo "test:shard: unknown OSS test shard '${shard}' (expected 'e2e', 'policy-jobs', or 'rest')" >&2
    exit 1
    ;;
esac

if [ "${#pkgs[@]}" -eq 0 ]; then
  echo "test:shard: OSS '${shard}' shard matched 0 packages" >&2
  exit 1
fi

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../../lib/test-infra.sh
source "${script_dir}/../../lib/test-infra.sh"

echo "Running OSS '${shard}' shard (${#pkgs[@]} packages)..."
if [ "${MEMOH_REQUIRE_INTEGRATION:-0}" = "1" ]; then
  with_test_infra node .github/scripts/go-test-zero-skip.mjs -- go test -race -count=1 "${pkgs[@]}"
else
  with_test_infra go test -race -count=1 "${pkgs[@]}"
fi
