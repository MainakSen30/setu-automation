#!/usr/bin/env bash
# Verify scripts/bootstrap-local-db.sql's pre-P1.2 ownership upgrade against a
# disposable legacy fixture inside a throwaway PostgreSQL 18 container. Never
# targets an existing Compose project, named volume or developer database.
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
container="setu-legacy-verify-$$-${RANDOM}"

cleanup() {
    docker rm -fv "$container" >/dev/null 2>&1 || true
}
trap cleanup EXIT

admin_user="setu_legacy_admin"
admin_password="$(openssl rand -hex 24)"
migration_password="$(openssl rand -hex 24)"
runtime_password="$(openssl rand -hex 24)"
worker_password="$(openssl rand -hex 24)"
export SETU_MIGRATION_DB_PASSWORD="$migration_password"
export SETU_RUNTIME_DB_PASSWORD="$runtime_password"
export SETU_WORKER_DB_PASSWORD="$worker_password"

psql_admin() {
    local db="$1"
    shift
    docker exec -i "$container" psql -v ON_ERROR_STOP=1 -q -U "$admin_user" -d "$db" "$@"
}

echo "Starting disposable PostgreSQL container for legacy ownership fixture..."
docker run -d --name "$container" \
    -e POSTGRES_USER="$admin_user" \
    -e "POSTGRES_PASSWORD=$admin_password" \
    -e POSTGRES_DB=postgres \
    --health-cmd 'pg_isready -U "$POSTGRES_USER" -d postgres' \
    --health-interval 2s --health-timeout 5s --health-retries 30 \
    postgres:18-alpine >/dev/null

status=""
for _ in $(seq 1 60); do
    status="$(docker inspect --format '{{.State.Health.Status}}' "$container" 2>/dev/null || true)"
    if [ "$status" = "healthy" ]; then
        break
    fi
    sleep 1
done
if [ "$status" != "healthy" ]; then
    echo "disposable PostgreSQL container did not become healthy (status: $status)" >&2
    docker logs "$container" >&2 || true
    exit 1
fi

psql_admin postgres -c 'CREATE DATABASE setu_legacy_fixture' >/dev/null
psql_admin setu_legacy_fixture <<'SQL' >/dev/null
CREATE TABLE public.legacy_items (id serial PRIMARY KEY, label text NOT NULL);
INSERT INTO public.legacy_items (label) VALUES ('preserved-row');
CREATE FUNCTION public.legacy_note() RETURNS text LANGUAGE sql IMMUTABLE AS $$ SELECT 'legacy'::text $$;
CREATE VIEW public.legacy_items_view AS SELECT id, label FROM public.legacy_items;
CREATE TABLE public.legacy_identity (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, note text);
INSERT INTO public.legacy_identity (note) VALUES ('identity-row');
CREATE SEQUENCE public.legacy_standalone_seq START 42;
SQL

# Simulate both an upgrade on legacy admin-owned objects and an idempotent re-run.
for _ in 1 2; do
    docker exec -i \
        -e SETU_MIGRATION_DB_PASSWORD \
        -e SETU_RUNTIME_DB_PASSWORD \
        -e SETU_WORKER_DB_PASSWORD \
        "$container" psql -v ON_ERROR_STOP=1 -q \
        -U "$admin_user" -d setu_legacy_fixture \
        < "$repo_root/scripts/bootstrap-local-db.sql" >/dev/null
done

psql_admin setu_legacy_fixture <<'SQL'
DO $verify$
DECLARE
    bad_roles text;
BEGIN
    SELECT string_agg(rolname, ', ') INTO bad_roles
    FROM pg_catalog.pg_roles
    WHERE rolname IN ('setu_migration', 'setu_runtime', 'setu_worker')
      AND (rolsuper OR rolcreatedb OR rolcreaterole OR rolinherit OR rolreplication OR rolbypassrls);
    IF bad_roles IS NOT NULL THEN
        RAISE EXCEPTION 'roles have forbidden attributes: %', bad_roles;
    END IF;

    IF pg_catalog.pg_has_role('setu_runtime', 'setu_migration', 'MEMBER') THEN
        RAISE EXCEPTION 'setu_runtime is still a member of setu_migration';
    END IF;

    IF pg_catalog.pg_has_role('setu_worker', 'setu_migration', 'MEMBER')
       OR pg_catalog.pg_has_role('setu_worker', 'setu_runtime', 'MEMBER') THEN
        RAISE EXCEPTION 'setu_worker must not be a member of setu_migration or setu_runtime';
    END IF;

    IF (SELECT pg_get_userbyid(datdba) FROM pg_database WHERE datname = 'setu_legacy_fixture') <> 'setu_migration' THEN
        RAISE EXCEPTION 'fixture database is not owned by setu_migration';
    END IF;

    IF (SELECT pg_get_userbyid(nspowner) FROM pg_namespace WHERE nspname = 'public') <> 'setu_migration' THEN
        RAISE EXCEPTION 'public schema is not owned by setu_migration';
    END IF;

    IF EXISTS (
        SELECT 1
        FROM pg_catalog.pg_class c
        JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname = 'public'
          AND c.relname IN ('legacy_items', 'legacy_items_id_seq', 'legacy_items_view', 'legacy_identity', 'legacy_identity_id_seq', 'legacy_standalone_seq')
          AND pg_get_userbyid(c.relowner) <> 'setu_migration'
    ) THEN
        RAISE EXCEPTION 'legacy table/sequence/view ownership was not transferred';
    END IF;

    IF (SELECT pg_get_userbyid(proowner) FROM pg_proc WHERE proname = 'legacy_note') <> 'setu_migration' THEN
        RAISE EXCEPTION 'legacy function ownership was not transferred';
    END IF;

    IF (SELECT label FROM public.legacy_items WHERE id = 1) IS DISTINCT FROM 'preserved-row' THEN
        RAISE EXCEPTION 'legacy data was changed';
    END IF;

    IF (SELECT note FROM public.legacy_identity WHERE id = 1) IS DISTINCT FROM 'identity-row'
       OR (SELECT last_value FROM public.legacy_standalone_seq) <> 42 THEN
        RAISE EXCEPTION 'identity or sequence state was changed';
    END IF;

    IF to_regclass('public.schema_migrations') IS NOT NULL THEN
        RAISE EXCEPTION 'bootstrap unexpectedly ran migrations';
    END IF;
END
$verify$;
SQL

echo "Legacy ownership upgrade fixture passed (owners transferred, data intact, bootstrap idempotent, no migrations run)."