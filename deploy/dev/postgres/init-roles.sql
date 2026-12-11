-- Keep local and CI runtime roles subject to RLS.

CREATE DATABASE memoh;

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_migrator') THEN
        CREATE ROLE role_migrator LOGIN PASSWORD 'migrator_dev' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_app_tenant') THEN
        CREATE ROLE role_app_tenant LOGIN PASSWORD 'app_tenant_dev' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_ro') THEN
        CREATE ROLE role_admin_ro LOGIN PASSWORD 'admin_ro_dev' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_admin_rw') THEN
        CREATE ROLE role_admin_rw LOGIN PASSWORD 'admin_rw_dev' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_system_ro') THEN
        CREATE ROLE role_system_ro NOLOGIN NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'role_worker') THEN
        CREATE ROLE role_worker LOGIN PASSWORD 'worker_dev' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;
    END IF;
END
$$;

GRANT role_system_ro TO role_worker WITH INHERIT FALSE;
GRANT CREATE ON DATABASE memoh TO role_migrator;

\connect memoh
GRANT ALL ON SCHEMA public TO role_migrator;
GRANT USAGE ON SCHEMA public TO role_app_tenant, role_admin_ro, role_admin_rw, role_system_ro, role_worker;
