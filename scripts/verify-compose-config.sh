#!/bin/sh
# Validate a rendered "docker compose config --format json" output for Setu's
# local stack safety invariants. Usage: scripts/verify-compose-config.sh FILE
set -eu

config="${1:-}"
if [ -z "$config" ] || [ ! -f "$config" ]; then
    echo "usage: $0 <rendered compose config json>" >&2
    exit 2
fi

fail() {
    echo "compose config verification failed: $1" >&2
    exit 1
}

jq -e 'type == "object" and (.services | type == "object")' "$config" >/dev/null \
    || fail "input is not rendered Compose JSON"

for service in postgres bootstrap migrate api; do
    jq -e --arg service "$service" '.services[$service] != null' "$config" >/dev/null \
        || fail "missing service $service (render config with --profile tools)"
done

# Credential separation: migration service has only SETU_MIGRATION_DATABASE_URL;
# API has only its runtime URL plus non-secret development settings.
jq -e '
    (.services.migrate.environment | keys | sort) == ["SETU_MIGRATION_DATABASE_URL"]
    and (.services.migrate.environment.SETU_MIGRATION_DATABASE_URL | startswith("postgres://setu_migration:"))
' "$config" >/dev/null || fail "migration service must receive only SETU_MIGRATION_DATABASE_URL for setu_migration"

jq -e '
    (.services.api.environment | has("SETU_DATABASE_URL"))
    and (.services.api.environment.SETU_DATABASE_URL | startswith("postgres://setu_runtime:"))
    and (.services.api.environment | has("SETU_WORKER_DATABASE_URL"))
    and (.services.api.environment.SETU_WORKER_DATABASE_URL | startswith("postgres://setu_worker:"))
    and (.services.api.environment.SETU_OUTBOX_KEYRING_FILE == "/run/secrets/setu_outbox_keyring.json")
    and (.services.api.environment | has("SETU_MIGRATION_DATABASE_URL") | not)
    and (.services.api.environment | has("SETU_MIGRATION_DB_PASSWORD") | not)
    and (.services.api.environment | has("SETU_WORKER_DB_PASSWORD") | not)
    and (.services.api.environment | has("POSTGRES_PASSWORD") | not)
    and (.services.api.environment | has("PGPASSWORD") | not)
    and (.services.api.environment | to_entries | all((.value | contains("setu_migration:")) | not))
' "$config" >/dev/null || fail "API environment must use setu_runtime and setu_worker, mount the outbox keyring, and contain no migration/admin credentials"

jq -e '
    (.services.api.volumes | any(
        .type == "bind" and .read_only == true
        and .target == "/run/secrets/setu_outbox_keyring.json"
        and (.source | endswith("outbox-keyring.json"))
    ))
    and (.services.bootstrap.environment | has("SETU_WORKER_DB_PASSWORD"))
' "$config" >/dev/null || fail "API must bind-mount the outbox keyring read-only and bootstrap must receive SETU_WORKER_DB_PASSWORD"

# Separate service roles/commands: migrate is a one-shot CLI override, API is long-running.
jq -e '
    (.services.migrate.entrypoint == ["/usr/local/bin/setu-migrate"])
    and (.services.migrate.restart == "no")
    and ((.services.api.entrypoint // null) == null)
    and (.services.api.restart == "unless-stopped")
    and (.services.bootstrap.restart == "no")
' "$config" >/dev/null || fail "API, migration and bootstrap services have unexpected lifecycle/entrypoint settings"

# Local-only host bindings and no container host networking / extra exposed ports.
jq -e '
    (.services.postgres.ports | length == 1)
    and (.services.postgres.ports | all(.host_ip == "127.0.0.1"))
    and (.services.api.ports | length == 1)
    and (.services.api.ports | all(.host_ip == "127.0.0.1"))
    and ((.services.migrate.ports // []) | length == 0)
    and ((.services.bootstrap.ports // []) | length == 0)
    and (.services | to_entries | all((.value.network_mode // "") != "host"))
' "$config" >/dev/null || fail "ports must bind only to 127.0.0.1 and host networking is forbidden"

# No privileged mode or Docker socket mounts anywhere in the rendered model.
jq -e '
    (.services | to_entries | all((.value.privileged // false) == false))
    and ((. | tostring | contains("docker.sock")) | not)
    and ((.services.api.build.args // {}) == {})
' "$config" >/dev/null || fail "privileged mode, Docker socket mounts or build args are not allowed"

# Container hardening and startup/health dependencies preserved.
jq -e '
    (.services | to_entries | map(select(.key != "postgres")) | all(
        (.value.read_only == true)
        and ((.value.cap_drop // []) | index("ALL") != null)
        and ((.value.security_opt // []) | any(. == "no-new-privileges:true" or . == "no-new-privileges"))
        and (.value.depends_on.postgres.condition == "service_healthy")
    ))
    and (.services.postgres.healthcheck.test != null)
    and (.services.api.healthcheck.test != null)
' "$config" >/dev/null || fail "expected read_only/cap_drop/no-new-privileges/health dependencies are missing"

echo "Compose configuration checks passed"