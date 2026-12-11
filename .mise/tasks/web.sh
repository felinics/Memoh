#!/usr/bin/env bash
#MISE description="Start the Memoh customer web portal Vite dev server (default http://localhost:3000, honors .worktree.env)"
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../lib/common.sh
source "${SCRIPT_DIR}/../lib/common.sh"

ensure_oss_web_deps
exec pnpm --dir web/apps/web run dev
