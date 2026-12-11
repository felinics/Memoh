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

pg_role_password() {
  local role="$1"
  local caller="$2"
  case "${role}" in
    postgres)        printf '%s\n' "postgres_dev" ;;
    role_migrator)   printf '%s\n' "migrator_dev" ;;
    role_app_tenant) printf '%s\n' "app_tenant_dev" ;;
    role_admin_ro)   printf '%s\n' "admin_ro_dev" ;;
    role_admin_rw)   printf '%s\n' "admin_rw_dev" ;;
    role_worker)     printf '%s\n' "worker_dev" ;;
    *)
      echo "${caller}: unsupported ROLE '${role}' (expected postgres, role_migrator, role_app_tenant, role_admin_ro, role_admin_rw, or role_worker)" >&2
      return 1
      ;;
  esac
}

ensure_oss_web_deps() {
  if [ ! -d web/node_modules ]; then
    pnpm --dir web install --frozen-lockfile
  fi
}

run_oss_devsim() {
  local cfg
  cfg="$(resolve_oss_config)"
  local args=(
    -config="${cfg}"
    -base-url="http://127.0.0.1:${DEV_PUBLIC_PORT:-18080}"
    -internal-url="http://127.0.0.1:${DEV_INTERNAL_PORT:-19090}"
    -mailpit-url="http://127.0.0.1:${DEV_MAILPIT_HTTP_PORT:-18025}"
    -smtp-addr="127.0.0.1:${DEV_MAILPIT_SMTP_PORT:-11025}"
  )
  args+=("$@")
  if [ "${JSON:-0}" = "1" ]; then
    args+=(-json)
  fi
  go run ./tools/devsim "${args[@]}"
}
