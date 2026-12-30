-- Local development-only database bootstrap.
--
-- Run as the Compose PostgreSQL bootstrap/admin role. Creates or updates the
-- dedicated schema-owning migration role and the restricted runtime role,
-- transfers the local database/public schema (and any pre-existing public
-- objects owned by the bootstrap role) to the migration role, and leaves
-- migration execution to cmd/migrate. Passwords are read from the environment
-- and quoted with psql/format rather than interpolated by a shell.
--
-- Never run this against a shared or production database.

\set ON_ERROR_STOP on

\getenv migration_password SETU_MIGRATION_DB_PASSWORD
\getenv runtime_password SETU_RUNTIME_DB_PASSWORD
\getenv worker_password SETU_WORKER_DB_PASSWORD

SELECT CASE WHEN length(:'migration_password') > 0 THEN 'true' ELSE 'false' END AS migration_password_ok \gset
\if :migration_password_ok
\else
\echo 'SETU_MIGRATION_DB_PASSWORD must be set to a non-empty local password'
\quit 1
\endif

SELECT CASE WHEN length(:'runtime_password') > 0 THEN 'true' ELSE 'false' END AS runtime_password_ok \gset
\if :runtime_password_ok
\else
\echo 'SETU_RUNTIME_DB_PASSWORD must be set to a non-empty local password'
\quit 1
\endif

SELECT CASE WHEN length(:'worker_password') > 0 THEN 'true' ELSE 'false' END AS worker_password_ok \gset
\if :worker_password_ok
\else
\echo 'SETU_WORKER_DB_PASSWORD must be set to a non-empty local password'
\quit 1
\endif

SELECT 'CREATE ROLE setu_migration'
WHERE NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'setu_migration'
)
\gexec

SELECT format(
    'ALTER ROLE setu_migration WITH LOGIN PASSWORD %L NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS',
    :'migration_password'
)
\gexec

SELECT 'CREATE ROLE setu_runtime'
WHERE NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'setu_runtime'
)
\gexec

SELECT format(
    'ALTER ROLE setu_runtime WITH LOGIN PASSWORD %L NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS',
    :'runtime_password'
)
\gexec

SELECT 'CREATE ROLE setu_worker'
WHERE NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'setu_worker'
)
\gexec

SELECT format(
    'ALTER ROLE setu_worker WITH LOGIN PASSWORD %L NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS',
    :'worker_password'
)
\gexec

-- Runtime and worker roles must never inherit or be members of each other or
-- of the migration role.
DO $bootstrap$
BEGIN
    IF pg_has_role('setu_runtime', 'setu_migration', 'MEMBER') THEN
        EXECUTE 'REVOKE setu_migration FROM setu_runtime';
    END IF;
    IF pg_has_role('setu_worker', 'setu_migration', 'MEMBER') THEN
        EXECUTE 'REVOKE setu_migration FROM setu_worker';
    END IF;
    IF pg_has_role('setu_worker', 'setu_runtime', 'MEMBER') THEN
        EXECUTE 'REVOKE setu_runtime FROM setu_worker';
    END IF;
    IF pg_has_role('setu_runtime', 'setu_worker', 'MEMBER') THEN
        EXECUTE 'REVOKE setu_worker FROM setu_runtime';
    END IF;
END
$bootstrap$;

SELECT format('ALTER DATABASE %I OWNER TO setu_migration', current_database())
\gexec

-- Upgrade path for local volumes created before P1.2, where tables/functions
-- were owned by the bootstrap/admin role. Only objects in public owned by the
-- connected bootstrap role are moved; data is untouched.
DO $bootstrap$
DECLARE
    obj record;
BEGIN
    FOR obj IN
        SELECT c.relname, c.relkind
        FROM pg_catalog.pg_class AS c
        JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
        JOIN pg_catalog.pg_roles AS r ON r.oid = c.relowner
        WHERE n.nspname = 'public'
          AND r.rolname = current_user
          AND c.relkind IN ('r', 'p', 'v', 'm')
    LOOP
        EXECUTE format(
            'ALTER %s public.%I OWNER TO setu_migration',
            CASE obj.relkind
                WHEN 'v' THEN 'VIEW'
                WHEN 'm' THEN 'MATERIALIZED VIEW'
                ELSE 'TABLE'
            END,
            obj.relname
        );
    END LOOP;

    -- Linked sequences (serial/identity) change owner with their table; only
    -- standalone sequences can be altered directly with ALTER SEQUENCE.
    FOR obj IN
        SELECT c.relname
        FROM pg_catalog.pg_class AS c
        JOIN pg_catalog.pg_namespace AS n ON n.oid = c.relnamespace
        JOIN pg_catalog.pg_roles AS r ON r.oid = c.relowner
        WHERE n.nspname = 'public'
          AND r.rolname = current_user
          AND c.relkind = 'S'
          AND NOT EXISTS (
              SELECT 1 FROM pg_catalog.pg_depend AS d
              WHERE d.classid = 'pg_class'::regclass
                AND d.objid = c.oid
                AND d.refclassid = 'pg_class'::regclass
                AND d.deptype IN ('a', 'i')
          )
    LOOP
        EXECUTE format('ALTER SEQUENCE public.%I OWNER TO setu_migration', obj.relname);
    END LOOP;

    FOR obj IN
        SELECT p.oid::regprocedure::text AS signature
        FROM pg_catalog.pg_proc AS p
        JOIN pg_catalog.pg_namespace AS n ON n.oid = p.pronamespace
        JOIN pg_catalog.pg_roles AS r ON r.oid = p.proowner
        WHERE n.nspname = 'public'
          AND r.rolname = current_user
    LOOP
        EXECUTE format('ALTER FUNCTION %s OWNER TO setu_migration', obj.signature);
    END LOOP;
END
$bootstrap$;

ALTER SCHEMA public OWNER TO setu_migration;
