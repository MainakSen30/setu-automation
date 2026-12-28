-- Baseline migration for Setu.
--
-- Intentionally creates no schema objects: application tables (organisations,
-- users, memberships, credentials, workflows, executions) are introduced in
-- later migrations once the identity and multi-tenancy design is settled.
-- This migration exists so the migration pipeline and version tracking are
-- exercised from the first checkpoint.
SELECT 1;
