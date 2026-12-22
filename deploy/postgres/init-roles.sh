#!/usr/bin/env bash
# Initializes least-privilege PostgreSQL 18 roles for standalone Memoh OSS self-hosting.
# Mounted at /docker-entrypoint-initdb.d/01-init-roles.sh so memoh-oss never connects as a superuser.
set -euo pipefail

migrator_pw="${MEMOH_DB_MIGRATOR_PASSWORD:-${POSTGRES_PASSWORD}}"
app_pw="${MEMOH_DB_APP_PASSWORD:-${POSTGRES_PASSWORD}}"
worker_pw="${MEMOH_DB_WORKER_PASSWORD:-${POSTGRES_PASSWORD}}"
admin_ro_pw="${MEMOH_DB_ADMIN_RO_PASSWORD:-${POSTGRES_PASSWORD}}"
admin_rw_pw="${MEMOH_DB_ADMIN_RW_PASSWORD:-${POSTGRES_PASSWORD}}"

psql -v ON_ERROR_STOP=1 \
  --username "${POSTGRES_USER}" \
  --dbname "${POSTGRES_DB}" \
  -v target_db="${POSTGRES_DB}" \
  -v migrator_pw="${migrator_pw}" \
  -v app_pw="${app_pw}" \
  -v worker_pw="${worker_pw}" \
  -v admin_ro_pw="${admin_ro_pw}" \
  -v admin_rw_pw="${admin_rw_pw}" <<'EOSQL'
SELECT set_config('memoh.init.target_db', :'target_db', false);
SELECT set_config('memoh.init.migrator_pw', :'migrator_pw', false);
SELECT set_config('memoh.init.app_pw', :'app_pw', false);
SELECT set_config('memoh.init.worker_pw', :'worker_pw', false);
SELECT set_config('memoh.init.admin_ro_pw', :'admin_ro_pw', false);
SELECT set_config('memoh.init.admin_rw_pw', :'admin_rw_pw', false);

DO $do$
DECLARE
    v_db text := current_setting('memoh.init.target_db');
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_migrator') THEN
        EXECUTE format(
            'CREATE ROLE role_migrator LOGIN PASSWORD %L NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE',
            current_setting('memoh.init.migrator_pw')
        );
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        EXECUTE format(
            'CREATE ROLE role_app_tenant LOGIN PASSWORD %L NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE',
            current_setting('memoh.init.app_pw')
        );
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        EXECUTE format(
            'CREATE ROLE role_admin_ro LOGIN PASSWORD %L NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE',
            current_setting('memoh.init.admin_ro_pw')
        );
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_rw') THEN
        EXECUTE format(
            'CREATE ROLE role_admin_rw LOGIN PASSWORD %L NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE',
            current_setting('memoh.init.admin_rw_pw')
        );
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        CREATE ROLE role_system_ro NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        EXECUTE format(
            'CREATE ROLE role_worker LOGIN PASSWORD %L NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE',
            current_setting('memoh.init.worker_pw')
        );
    END IF;

    GRANT role_system_ro TO role_worker WITH INHERIT FALSE;
    EXECUTE format('GRANT CONNECT, CREATE ON DATABASE %I TO role_migrator', v_db);
    EXECUTE format('GRANT CONNECT ON DATABASE %I TO role_app_tenant, role_admin_ro, role_admin_rw, role_worker', v_db);
END
$do$;

GRANT ALL ON SCHEMA public TO role_migrator;
GRANT USAGE ON SCHEMA public TO role_app_tenant, role_admin_ro, role_admin_rw, role_system_ro, role_worker;
EOSQL
