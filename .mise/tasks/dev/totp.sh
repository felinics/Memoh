#!/usr/bin/env bash
#MISE description="Compute a live 6-digit TOTP code for seeded admin-2 or any pasted Base32 secret / otpauth:// URI (RAW=1, NO_CLIP=1)"
set -euo pipefail

secret_input="${1:-${SECRET:-}}"
args=(-totp -json)
[ -n "${SEED:-}" ] && args+=(-seed="${SEED}")
[ -n "${secret_input}" ] && args+=(-totp-secret="${secret_input}")

payload="$(go run ./server/cmd/seed "${args[@]}")"
code="$(printf '%s' "${payload}" | node -e 'const d = JSON.parse(require("node:fs").readFileSync(0, "utf8")); process.stdout.write(d.code);')"
ttl="$(printf '%s' "${payload}" | node -e 'const d = JSON.parse(require("node:fs").readFileSync(0, "utf8")); process.stdout.write(String(d.remaining_seconds));')"
account="$(printf '%s' "${payload}" | node -e 'const d = JSON.parse(require("node:fs").readFileSync(0, "utf8")); process.stdout.write(d.account);')"

if [ "${RAW:-0}" = "1" ]; then
  printf '%s\n' "${code}"
  exit 0
fi

copied=""
if [ "${NO_CLIP:-0}" != "1" ]; then
  if command -v pbcopy >/dev/null 2>&1; then
    printf '%s' "${code}" | pbcopy
    copied=" · copied to clipboard"
  elif command -v wl-copy >/dev/null 2>&1; then
    printf '%s' "${code}" | wl-copy
    copied=" · copied to clipboard"
  elif command -v xclip >/dev/null 2>&1; then
    printf '%s' "${code}" | xclip -selection clipboard
    copied=" · copied to clipboard"
  elif command -v xsel >/dev/null 2>&1; then
    printf '%s' "${code}" | xsel --clipboard --input
    copied=" · copied to clipboard"
  fi
fi

printf 'TOTP: %s  (valid %ss · %s%s)\n' "${code}" "${ttl}" "${account}" "${copied}"
