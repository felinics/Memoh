# shellcheck shell=bash
# Shared helper functions for standalone Memoh OSS mise tasks.
# Intentionally non-executable so mise does not register this file as a task.

resolve_oss_config() {
  if [ -n "${CONFIG:-}" ]; then
    printf '%s\n' "${CONFIG}"
  elif [ -f deploy/configs/oss.local.yaml ]; then
    printf '%s\n' "deploy/configs/oss.local.yaml"
  else
    printf '%s\n' "deploy/configs/oss.yaml"
  fi
}

ensure_oss_web_deps() {
  bash .mise/lib/init-ui.sh
  if [ ! -d node_modules ]; then
    pnpm install --frozen-lockfile
  fi
}
