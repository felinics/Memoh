#!/usr/bin/env bash
# Initializes least-privilege PostgreSQL 18 roles for a dedicated AgentSession events database.
# Mounted at /docker-entrypoint-initdb.d/01-init-roles.sh so event-database runtime pools never run as superuser.
set -euo pipefail

export MEMOH_EVENTS_INIT_TARGET_DB="${POSTGRES_DB}"
export MEMOH_EVENTS_INIT_MIGRATOR_PW="${MEMOH_EVENTS_DB_MIGRATOR_PASSWORD:-${POSTGRES_PASSWORD}}"
export MEMOH_EVENTS_INIT_WORKER_PW="${MEMOH_EVENTS_DB_WORKER_PASSWORD:-${POSTGRES_PASSWORD}}"
export MEMOH_EVENTS_INIT_APP_PW="${MEMOH_EVENTS_DB_APP_PASSWORD:-${POSTGRES_PASSWORD}}"

PGOPTIONS="-c log_statement=none -c log_min_duration_statement=-1" \
psql -v ON_ERROR_STOP=1 \
  --quiet \
  --username "${POSTGRES_USER}" \
  --dbname "${POSTGRES_DB}" <<'EOSQL'
\o /dev/null
\getenv target_db MEMOH_EVENTS_INIT_TARGET_DB
\getenv migrator_pw MEMOH_EVENTS_INIT_MIGRATOR_PW
\getenv worker_pw MEMOH_EVENTS_INIT_WORKER_PW
\getenv app_pw MEMOH_EVENTS_INIT_APP_PW
SELECT set_config('memoh.events_init.target_db', :'target_db', false);
SELECT set_config('memoh.events_init.migrator_pw', :'migrator_pw', false);
SELECT set_config('memoh.events_init.worker_pw', :'worker_pw', false);
SELECT set_config('memoh.events_init.app_pw', :'app_pw', false);
\o

DO $do$
DECLARE
    v_db text := current_setting('memoh.events_init.target_db');
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_migrator') THEN
        EXECUTE format(
            'CREATE ROLE role_migrator LOGIN PASSWORD %L NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE',
            current_setting('memoh.events_init.migrator_pw')
        );
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        CREATE ROLE role_system_ro NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        EXECUTE format(
            'CREATE ROLE role_worker LOGIN PASSWORD %L NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE',
            current_setting('memoh.events_init.worker_pw')
        );
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        EXECUTE format(
            'CREATE ROLE role_app_tenant LOGIN PASSWORD %L NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE',
            current_setting('memoh.events_init.app_pw')
        );
    END IF;

    GRANT role_system_ro TO role_worker WITH INHERIT FALSE;
    EXECUTE format('GRANT CONNECT, CREATE ON DATABASE %I TO role_migrator', v_db);
    EXECUTE format('GRANT CONNECT ON DATABASE %I TO role_worker', v_db);
    EXECUTE format('GRANT CONNECT ON DATABASE %I TO role_app_tenant', v_db);
END
$do$;

\o /dev/null
SELECT set_config('memoh.events_init.migrator_pw', '', false);
SELECT set_config('memoh.events_init.worker_pw', '', false);
SELECT set_config('memoh.events_init.app_pw', '', false);
\o

GRANT ALL ON SCHEMA public TO role_migrator;
GRANT USAGE ON SCHEMA public TO role_system_ro, role_worker, role_app_tenant;
EOSQL
