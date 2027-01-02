-- Keep local and CI runtime roles for the dedicated AgentSession events database subject to RLS.

CREATE DATABASE memoh_agent_events;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_migrator') THEN
        CREATE ROLE role_migrator LOGIN PASSWORD 'migrator_dev' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        CREATE ROLE role_system_ro NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        CREATE ROLE role_worker LOGIN PASSWORD 'worker_dev' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        CREATE ROLE role_app_tenant LOGIN PASSWORD 'app_dev' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
    END IF;
END
$$;

GRANT role_system_ro TO role_worker WITH INHERIT FALSE;
GRANT CONNECT, CREATE ON DATABASE memoh_agent_events TO role_migrator;
GRANT CONNECT ON DATABASE memoh_agent_events TO role_worker, role_app_tenant;

\connect memoh_agent_events
GRANT ALL ON SCHEMA public TO role_migrator;
GRANT USAGE ON SCHEMA public TO role_system_ro, role_worker, role_app_tenant;
