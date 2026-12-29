#!/usr/bin/env bash
#MISE description="Verify timer-only startup, recovery and disable safety on a fresh role-free PostgreSQL 18 cluster"
set -euo pipefail

# Never use a caller's test endpoint: this fixture changes table ownership and RLS.
for key in "${!MEMOH_@}"; do unset "$key"; done
# shellcheck source=../../lib/test-infra.sh
source .mise/lib/test-infra.sh
compose_file=$(test_infra_compose_file)
project=memoh-owner-$(openssl rand -hex 10)
work=$(mktemp -d "${TMPDIR:-/tmp}/memoh-owner.XXXXXXXX")
pid=''
compose() { docker compose -p "$project" -f "$compose_file" "$@"; }
pg() { compose exec -T postgres-test psql -XAtq -v ON_ERROR_STOP=1 -U postgres -d postgres "$@"; }
cleanup() {
  if [[ -n $pid ]]; then kill -TERM "$pid" 2>/dev/null || true; wait "$pid" || true; fi
  cd /
  rm -rf -- "$work"
  compose down -v
}
trap cleanup EXIT
trap 'exit 130' INT TERM
go build -race -o "$work/memoh-oss" ./server/cmd/memoh-oss
cd "$work"
pg_password=$(openssl rand -hex 24)
MEMOH_TEST_PG_PASSWORD=$pg_password MEMOH_TEST_PG_PORT=0 MEMOH_TEST_REDIS_PORT=0 \
  compose up -d --wait postgres-test redis-test
port=$(test_infra_port "$project" "$compose_file" postgres-test 5432)
redis_port=$(test_infra_port "$project" "$compose_file" redis-test 6379)
[[ $(pg -c "SELECT count(*) FROM pg_roles WHERE rolname LIKE 'role_%'") == 0 ]]
MEMOH_SECURITY__SECRET_KEY=$(openssl rand -hex 32)
MEMOH_PUBLIC_HTTP__ADDR=$(node -e 'const s=require("node:net").createServer().listen(0,"127.0.0.1",()=>{console.log("127.0.0.1:"+s.address().port);s.close()})')
export MEMOH_SECURITY__SECRET_KEY MEMOH_PUBLIC_HTTP__ADDR
export MEMOH_ENV=production MEMOH_SECURITY__TRANSPORT_MODE=private_network
export MEMOH_DB__DSN="postgres://postgres:${pg_password}@127.0.0.1:${port}/postgres?sslmode=disable"
export MEMOH_DB__MAX_CONNS=42 MEMOH_REDIS__ADDRS="127.0.0.1:$redis_port"
export MEMOH_AGENT_WORKER__ENABLED=true MEMOH_AGENT_EVENTS__ENABLED=false

./memoh-oss >server.log 2>&1 & pid=$!
curl --noproxy '*' --retry 8 --retry-connrefused --retry-max-time 25 --max-time 3 -fs "http://$MEMOH_PUBLIC_HTTP__ADDR/readyz"
# No River job is seeded. Only the primary fallback scan can discover this timer.
pg >/dev/null <<'SQL'
INSERT INTO agent_sessions(id,tenant_id,turn_clock,next_await_timeout_at)
VALUES (uuidv7(),uuidv7(),1,now()-interval '2 minutes');
INSERT INTO agent_session_commits(id,tenant_id,agent_session_id,commit_index,part_index,commit_type,payload)
SELECT uuidv7(),tenant_id,id,1,0,'Snapshot.PendingTools',jsonb_build_object('type','Snapshot.PendingTools',
  'calls',jsonb_build_array(jsonb_build_object('instance_id','owner_timer','call_id','c','name','await_event',
  'kind','await_event','arguments','{"message":"wait","timeout":60}'::jsonb,'await_meta','{"message":"wait"}'::jsonb,
  'timeout_at',next_await_timeout_at))) FROM agent_sessions;
SELECT 1 WHERE NOT EXISTS (SELECT FROM agent_session_commits WHERE commit_type='Work.CompletedTool')
  OR NOT EXISTS (SELECT FROM agentcore_jobs.river_job WHERE args->>'instance_id'='owner_timer' AND state='completed')
\watch 2 c=45 m=1
SQL
[[ $(pg -c "SELECT count(*) FROM agentcore_jobs.river_job WHERE args->>'instance_id'='owner_timer' AND state='completed'") == 1 ]]
[[ $(pg -c "SELECT count(*) FROM agent_session_commits WHERE commit_type='Work.CompletedTool' AND payload::text LIKE '%timed_out%'") == 1 ]]
kill -TERM "$pid"; wait "$pid"; pid=''

reject() {
  node -e 'const r=require("node:child_process").spawnSync("./memoh-oss", [], {encoding:"utf8",timeout:20000});
    if (r.error || !r.status || !(r.stdout+r.stderr).includes(process.argv[1])) {
      console.error("Expected startup rejection:", process.argv[1]); process.exit(1);
    }' "$1"
}
pg <<'SQL'
TRUNCATE agent_sessions CASCADE;
INSERT INTO agent_sessions(id,tenant_id,turn_clock,turn_open) VALUES (uuidv7(),uuidv7(),1,true);
INSERT INTO agent_session_commits(id,tenant_id,agent_session_id,commit_index,part_index,commit_type,payload)
SELECT uuidv7(), tenant_id, id, 1, 0, 'Snapshot.PendingTools',
  '{"type":"Snapshot.PendingTools","calls":[{"instance_id":"owner_dynamic","call_id":"c","name":"await_event","kind":"await_event",
    "arguments":{"events":["terminal:owner:exited"],"message":"wait","timeout":60},
    "await_meta":{"event_ids":["terminal:owner:exited"],"message":"wait"},"timeout_at":"2030-01-01T00:00:00Z"}]}'::jsonb FROM agent_sessions;
SQL
reject 'active dynamic await_event wait owner_dynamic'
pg -c 'UPDATE agent_sessions SET turn_open=false, next_await_timeout_at=now()'
reject 'active dynamic await_event wait owner_dynamic'
pg -c "TRUNCATE agent_session_commits; INSERT INTO agent_session_completion_intents(tenant_id,session_id,seq,operation) SELECT tenant_id,id,1,'reset' FROM agent_sessions"
reject 'unacknowledged completion relay intents'
pg -c 'TRUNCATE agent_sessions CASCADE; ALTER TABLE agent_sessions NO FORCE ROW LEVEL SECURITY'
reject 'role_system_ro'
pg -c 'ALTER TABLE agent_sessions FORCE ROW LEVEL SECURITY; ALTER TABLE agent_session_commits DISABLE ROW LEVEL SECURITY'
reject 'role_system_ro'
pg <<'SQL'
ALTER TABLE agent_session_commits ENABLE ROW LEVEL SECURITY;
CREATE ROLE limited_owner NOLOGIN NOSUPERUSER NOBYPASSRLS;
ALTER TABLE agent_sessions OWNER TO limited_owner;
ALTER TABLE agent_session_commits OWNER TO limited_owner;
ALTER TABLE agent_session_completion_intents OWNER TO limited_owner;
SQL
export MEMOH_MIGRATOR__DSN=$MEMOH_DB__DSN
export MEMOH_DB__DSN="${MEMOH_DB__DSN}&role=limited_owner"
reject 'role_system_ro'
