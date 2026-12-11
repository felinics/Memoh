#!/usr/bin/env bash
#MISE description="Print local service endpoints and web UI URLs (honors .worktree.env)"
set -euo pipefail

cat <<EOF
=== Memoh Local Endpoints (${COMPOSE_PROJECT_NAME:-memoh-dev}) ===
  Public API   : http://127.0.0.1:${DEV_PUBLIC_PORT:-18080}  (/healthz, /readyz)
  Web Portal   : http://localhost:${DEV_WEB_PORT:-3000}  (start: mise run web)
  Internal RPC : http://127.0.0.1:${DEV_INTERNAL_PORT:-19090}
  pprof        : http://127.0.0.1:${DEV_PPROF_PORT:-6060}/debug/pprof/
  PostgreSQL   : postgres://role_app_tenant:app_tenant_dev@127.0.0.1:${DEV_PG_PORT:-15432}/memoh?sslmode=disable
  Redis        : 127.0.0.1:${DEV_REDIS_PORT:-16379}
  Mailpit UI   : http://127.0.0.1:${DEV_MAILPIT_HTTP_PORT:-18025}  (SMTP 127.0.0.1:${DEV_MAILPIT_SMTP_PORT:-11025})
  RustFS S3    : http://127.0.0.1:${DEV_S3_PORT:-19000}  (Console http://127.0.0.1:${DEV_S3_CONSOLE_PORT:-19001})
  Mock OIDC    : http://127.0.0.1:${DEV_MOCK_OIDC_PORT:-18095}/default
  Grafana LGTM : http://127.0.0.1:${DEV_GRAFANA_PORT:-13000}  (OTLP gRPC :${DEV_OTLP_GRPC_PORT:-14317} / HTTP :${DEV_OTLP_HTTP_PORT:-14318})
EOF
