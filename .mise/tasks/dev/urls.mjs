#!/usr/bin/env node
//MISE description="Print local service endpoints and web UI URLs (honors .worktree.env)"
import { ports } from "../../lib/stack.mjs";

console.log(`=== Memoh Local Endpoints (${process.env.COMPOSE_PROJECT_NAME || "memoh-dev"}) ===
  Public API   : http://127.0.0.1:${ports.public}  (/healthz, /readyz)
  Web Portal   : http://localhost:${ports.web}  (start: mise run web)
  Internal RPC : http://127.0.0.1:${ports.internal}
  pprof        : http://127.0.0.1:${ports.pprof}/debug/pprof/
  PostgreSQL   : postgres://role_app_tenant:app_tenant_dev@127.0.0.1:${ports.postgres}/memoh?sslmode=disable
  Redis        : 127.0.0.1:${ports.redis}
  Mailpit UI   : http://127.0.0.1:${ports.mailpitHttp}  (SMTP 127.0.0.1:${ports.mailpitSmtp})
  RustFS S3    : http://127.0.0.1:${ports.s3}  (Console http://127.0.0.1:${ports.s3Console})
  Mock OIDC    : http://127.0.0.1:${ports.mockOidc}/default
  Grafana LGTM : http://127.0.0.1:${ports.grafana}  (OTLP gRPC :${ports.otlpGrpc} / HTTP :${ports.otlpHttp})`);
