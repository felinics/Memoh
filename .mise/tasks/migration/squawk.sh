#!/usr/bin/env bash
#MISE description="Lint SQL migration Up sections with Squawk for PostgreSQL 18 lock safety"
set -euo pipefail

migrations_dir="${1:-server/db/migrations}"
config_path="${2:-.squawk.toml}"

if ! command -v squawk >/dev/null 2>&1; then
  echo "migration:squawk: 'squawk' not found in PATH; run 'mise install'" >&2
  exit 1
fi

files=()
while IFS= read -r file; do
  files+=("${file}")
done < <(find "${migrations_dir}" -type f -name '*.sql' ! -path '*/.*' | LC_ALL=C sort)

if [ "${#files[@]}" -eq 0 ]; then
  echo "migration:squawk: no .sql files found in ${migrations_dir}" >&2
  exit 1
fi

status=0
for file in "${files[@]}"; do
  tx_flag="--assume-in-transaction"
  if awk '
    BEGIN { found = 0 }
    {
      line = tolower($0)
      gsub(/^[[:space:]]+|[[:space:]]+$/, "", line)
      if (line ~ /^--[[:space:]]*\+goose[[:space:]]+down([[:space:]]|$)/) exit 1
      if (line ~ /^--[[:space:]]*\+goose[[:space:]]+no[[:space:]]+transaction([[:space:]]|$)/) { found = 1; exit 0 }
    }
    END { exit (found ? 0 : 1) }
  ' "${file}"; then
    tx_flag="--no-assume-in-transaction"
  fi

  # Extract only the "-- +goose Up" section while preserving original line numbers.
  if ! awk '
    BEGIN { in_up = 0 }
    {
      line = tolower($0)
      gsub(/^[[:space:]]+|[[:space:]]+$/, "", line)
      if (line ~ /^--[[:space:]]*\+goose[[:space:]]+up([[:space:]]|$)/) {
        in_up = 1
        print ""
        next
      }
      if (in_up && line ~ /^--[[:space:]]*\+goose[[:space:]]+down([[:space:]]|$)/) {
        in_up = 0
      }
      if (in_up) {
        print $0
      } else {
        print ""
      }
    }
  ' "${file}" | squawk -c "${config_path}" --pg-version=18 --reporter=gcc "${tx_flag}" --stdin-filepath="${file}"; then
    status=1
  fi
done

exit "${status}"
