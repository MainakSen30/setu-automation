-- Local development-only helper: create/reset ownership of the disposable
-- integration test database. Never point integration tests at shared data.
\set ON_ERROR_STOP on

SELECT 'CREATE DATABASE setu_test OWNER setu_migration'
WHERE NOT EXISTS (
    SELECT 1 FROM pg_catalog.pg_database WHERE datname = 'setu_test'
)
\gexec

ALTER DATABASE setu_test OWNER TO setu_migration;
