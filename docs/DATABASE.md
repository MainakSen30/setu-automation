# Setu — PostgreSQL Foundation & Core Schema

**Status:** The PostgreSQL connection-pool foundation, versioned migration tooling, local development container, core identity/organisation schema, P1.1c authentication tables, P1.1d organisation lifecycle services, **P1.1e database-enforced tenant-isolation foundation** and **P1.1f membership lifecycle & invitations** are implemented, and the API connects to PostgreSQL at startup. Migrations `000002_identity_and_organisations` and `000003_authentication` create the identity/organisation and auth tables; migration `000004_tenant_isolation_rls` enables Row Level Security on `organisations` and `organisation_memberships`, adds transaction-scoped user/organisation context helpers, hardens the ownership trigger as `SECURITY DEFINER`, and grants the restricted runtime role `setu_runtime` only the privileges it needs. Migration `000005_membership_lifecycle_and_invitations` adds `organisation_invitations` (RLS, composite tenant FK, pending-per-email uniqueness) and narrow `SECURITY DEFINER` membership/invitation functions with runtime `SELECT`-only table privileges on the three tenant tables; the separate `setu_worker` role has zero direct table privileges. Migration `000006_invitation_timestamp_concurrency` replaces transaction-start `now()` with lock-aware `pg_catalog.clock_timestamp()` inside `setu_create_invitation`, `setu_revoke_invitation` and `setu_accept_invitation` so timestamps written after row-lock waits can never precede the `created_at` they must satisfy. Migrations run with the schema-owning migration role; the API runs with `setu_runtime`, a non-owner, non-superuser role without `BYPASSRLS`. Tenant-scoped repositories for future business-domain tables and production security operations are **not implemented**, so multi-tenancy is foundation-level rather than complete. Production email delivery is not implemented; the P1.4b encrypted invitation outbox (`000007_invitation_outbox`) is implemented with a dedicated `setu_worker` role and in-process worker.

This document covers local setup, configuration, pool usage, migrations, schema (including auth tables), tests and troubleshooting. For authentication design, endpoints and limitations see [ARCHITECTURE.md](ARCHITECTURE.md); for setup and environment variables see [../README.md](../README.md).

---

## 1. Scope

### Implemented

- Environment-driven database configuration with validation and defaults (`internal/platform/database`).
- `pgxpool` construction with ping-on-connect, clean failure handling and pool closure.
- Credential redaction in configuration and migration error messages.
- Explicit versioned SQL migrations (`migrations/`) applied with `golang-migrate` v4 through `cmd/migrate`.
- Baseline migration `000001_baseline` that intentionally creates no schema objects.
- Migration `000002_identity_and_organisations` creating the core identity/organisation schema:
  - `users` — global user accounts.
  - `organisations` — tenant/customer accounts.
  - `organisation_memberships` — organisation-scoped roles and statuses linking users to organisations.
  - Check constraints, unique constraints/indexes, `ON DELETE RESTRICT` foreign keys, the `(organisation_id, id)` composite tenant anchor and deferred trigger enforcement of the active-owner invariant.
- Migration `000003_authentication`:
  - `user_sessions` — opaque database-backed sessions for a global user, storing only SHA-256 hashes of session and CSRF tokens, expiry, throttled `last_used_at`, and revocation timestamp.
  - `email_verification_tokens` — single-use, expiring email verification tokens stored only as SHA-256 hashes, with at most one unconsumed token per user.
  - Lookup/partial indexes and `ON DELETE RESTRICT` foreign keys to `users`.
- Migration `000004_tenant_isolation_rls`:
  - Enables RLS on `organisations` and `organisation_memberships` (without `FORCE ROW LEVEL SECURITY`).
  - Adds `setu_current_user_id()`, `setu_current_organisation_id()`, `setu_has_active_membership(uuid)` and `setu_create_organisation(text, text)`, replacing the ownership trigger function with a `SECURITY DEFINER` version with fixed `search_path = ''`.
  - Adds tenant `SELECT` policies for `setu_runtime` and revokes direct tenant writes; creates the organisations/memberships only through the `SECURITY DEFINER` creation function.
  - Grants `setu_runtime` only the DML/execute privileges required by auth and organisation flows.
- Migration `000005_membership_lifecycle_and_invitations`:
  - Creates `organisation_invitations` (organisation-scoped, lowercased email, `admin`/`member` role only, inviter, unique 32-byte SHA-256 token hash, expiry, accepted/revoked fields, composite FK `(organisation_id, accepted_membership_id)` → `organisation_memberships(organisation_id, id)` with `ON DELETE SET NULL (accepted_membership_id)`, partial unique index for one pending invitation per organisation+email).
  - Enables RLS on `organisation_invitations` with a manager-only `SELECT` policy (active owner/admin in matching organisation context); runtime role has `SELECT` only.
  - Adds `SECURITY DEFINER` functions with fixed empty `search_path`, fully qualified objects, revoked `PUBLIC` execute and runtime-only grants: `setu_current_organisation_role(uuid)`, `setu_list_organisation_members()`, `setu_create_invitation(text, text, bytea, integer)`, `setu_revoke_invitation(uuid)`, `setu_update_membership_role(uuid, text)`, `setu_suspend_membership(uuid)`, `setu_reactivate_membership(uuid)`, `setu_remove_membership(uuid)`, `setu_transfer_ownership(uuid)`, `setu_accept_invitation(bytea)`. Identity/tenant context is derived only from transaction-local `setu.user_id`/`setu.organisation_id`.
  - Membership lifecycle and invitation services in `internal/organisation` and HTTP routes in `internal/httpserver`; versioned AES-256-GCM outbox encryption/keyring and in-process worker (`internal/organisation`), and invitation token delivery via `InvitationSender` with fail-closed default and development-only file sender (no production provider).
- Migration `000006_invitation_timestamp_concurrency` (P1.3.2):
  - `CREATE OR REPLACE`s only the three invitation mutation functions (`setu_create_invitation`, `setu_revoke_invitation`, `setu_accept_invitation`); signatures, `SECURITY DEFINER`, empty `search_path`, ownership, ACLs, RLS, constraints and defaults are unchanged.
  - Replaces transaction-start `now()` with `pg_catalog.clock_timestamp()` evaluated at actual execution time, and captures the timestamp only **after** the relevant row locks are held, eliminating the `revoked_at < created_at` (SQLSTATE `23514`) race described in the summary below.
- Runtime/migration role separation: `cmd/migrate` uses `SETU_MIGRATION_DATABASE_URL` (schema-owning role) and never falls back to the runtime URL; `cmd/api` uses `SETU_DATABASE_URL` (runtime role) and calls `database.VerifyRuntimeRole` at startup.
- Transaction-scoped context APIs in `internal/platform/database/tenant_context.go`: `SetUserContext`/`WithUserContext` and `SetOrganisationContext`/`WithOrganisationContext` validate UUIDs in Go and set/clear `setu.user_id`/`setu.organisation_id` with transaction-local `pg_catalog.set_config(..., true)`.
- API database wiring in `cmd/api`: loads `SETU_DATABASE_URL`/pool settings, opens and pings the runtime pool at startup, verifies that the role is non-superuser, lacks `BYPASSRLS`, owns no public tables and has the expected grants/RLS-enabled tables, passes the pool to the auth and organisation services, and closes it during shutdown. Migrations still run only via `cmd/migrate`.
- Containerised local development stack (P1.2): multi-stage `Dockerfile` producing a minimal non-root image with `setu-api` and `setu-migrate`, and `compose.yaml` services for PostgreSQL 18, idempotent one-shot role bootstrap (`scripts/bootstrap-local-db.sql`), explicit one-shot migrations, and the API with health checks, local-only port bindings and named volumes. The bootstrap creates a dedicated schema-owning `setu_migration` role and the restricted `setu_runtime` role without exposing bootstrap or migration credentials to the API container. See [LOCAL_DEVELOPMENT.md](LOCAL_DEVELOPMENT.md).
- Unit tests and opt-in integration tests against a disposable `_test` database, including schema, constraint, ownership, composite tenant-key, auth/session lifecycle and concurrent revocation/verification tests.

### Not implemented

- Production email delivery (the only non-default senders are development file outboxes; `UnavailableSender` makes registration return `503`, while `UnavailableInvitationSender` leaves queued invitations undelivered for retry). There is no durable outbox for email verification; invitations have a durable encrypted outbox (`000007`).
- OAuth, organisation deletion/switching, password reset and verification-resend endpoints. `users.password_hash` remains nullable in SQL for compatibility, but registration writes Argon2id hashes and login rejects accounts without a hash.
- Tenant-scoped repositories for future business tables, a full RBAC/permission engine, role-restricted domain endpoints, or organisation context persisted on sessions. P1.1e adds database-enforced context and RLS for the existing tenant tables, but every future tenant-owned table must add its own policies and repository scoping.
- Tenant-owned business tables (connections, credentials, workflows, triggers, executions, general-purpose outbox, audit) and policies for them.
- Production database operations, backups, deployment migration orchestration, CI or telemetry. Role separation is implemented and tested locally; production credential management/provisioning automation remains planned.

---

## 2. Components

| Path | Responsibility |
| --- | --- |
| `internal/platform/database/config.go` | `LoadConfig` for the runtime pool (`SETU_DATABASE_URL`), `LoadMigrationConfig` for the migration role (`SETU_MIGRATION_DATABASE_URL` only), `Config.Validate`, `Config.Redact`. |
| `internal/platform/database/tenant_context.go` | Transaction-scoped user/organisation context (`SetUserContext`, `WithUserContext`, `SetOrganisationContext`, `WithOrganisationContext`), UUID validation and `set_config(..., true)` context setting. |
| `internal/platform/database/runtime_role.go` | `VerifyRuntimeRole`: fail-fast startup check that the API connection is a non-owner role without `BYPASSRLS` and has expected table/function/RLS configuration. |
| `internal/platform/database/database.go` | `New(ctx, cfg)` builds a `*pgxpool.Pool`, applies pool settings, pings the database and returns it. `poolConfig` is shared with tests. |
| `internal/platform/database/migrate.go` | `NewMigrator(cfg, dir)` wires golang-migrate with the `pgx5` database driver and `file://` source. |
| `cmd/api/main.go` | Loads HTTP/auth/database config, opens and pings the runtime pool, calls `VerifyRuntimeRole`, constructs the auth and organisation services and HTTP server, closes the pool on shutdown. |
| `internal/auth/` | Password hashing, opaque token generation, validation, auth/session service, rate limiter, config and email sender boundary. |
| `internal/organisation/` | Organisation validation and slug canonicalisation, creation through `setu_create_organisation` under user context, active-organisation listing under user context, membership validation then organisation context resolution, role helper and context carrier. |
| `cmd/migrate/main.go` | Explicit migration CLI using `SETU_MIGRATION_DATABASE_URL`: `up`, `down`, `version`, `force`. |
| `migrations/` | Versioned `.up.sql` / `.down.sql` files (versions 1–5). |
| `Dockerfile` | Multi-stage static build of `cmd/api` and `cmd/migrate`; minimal non-root runtime with CA certificates and `migrations/`, no build tooling or source tree. |
| `.dockerignore` | Excludes secrets, Git metadata, docs, frontend and non-image files from the build context. |
| `compose.yaml` | Local development Compose stack: PostgreSQL 18, one-shot role bootstrap, one-shot explicit migrations, and the API. Development only. |
| `scripts/bootstrap-local-db.sql` | Idempotent local-only role provisioning: creates/updates `setu_migration` and `setu_runtime`, transfers local schema/object ownership from the bootstrap role to `setu_migration`, never runs migrations. |
| `scripts/create-test-db.sql` | Creates `setu_test` owned by `setu_migration` for disposable integration tests. |
| `Makefile` | Convenience targets for build, PostgreSQL, bootstrap, migrate, API, logs, stop/down and test database/integration tests. |
| `.env.example` | Placeholder local credentials, local Compose ports and host-side URLs. Copy to `.env` (ignored by Git). |
| `internal/platform/database/database_integration_test.go` | Opt-in pool, connectivity and migration-discovery integration tests. |
| `internal/platform/database/schema_integration_test.go` | Opt-in migration, catalog, constraint, ownership, multi-organisation and composite-FK integration tests. |
| `internal/platform/database/auth_integration_test.go` | Opt-in auth/session lifecycle, concurrency, schema-constraint and end-to-end HTTP auth flow integration tests. |
| `internal/platform/database/organisation_integration_test.go` | Opt-in organisation creation/rollback/duplicate/concurrent slug, listing/filtering, context-resolution/cross-organisation denial, role-checking and end-to-end HTTP organisation flow integration tests. |
| `internal/platform/database/rls_integration_test.go` | Opt-in RLS/schema hardening, runtime role privileges, cross-tenant denial, creation under RLS, pool isolation, concurrent isolation and runtime-role HTTP/auth/CSRF flow integration tests. |

The migration CLI is separate from the API binary: `cmd/api` imports `internal/platform/database` for the connection pool and opens it at startup, but never runs migrations.

---

## 3. Local PostgreSQL

The Compose setup is for **local development only** and is compatible with Colima (macOS), Docker Desktop and OrbStack. Full workflow, security notes and troubleshooting are in [LOCAL_DEVELOPMENT.md](LOCAL_DEVELOPMENT.md); this section summarises the database-facing pieces.

```sh
cp .env.example .env
chmod 600 .env
# Replace the local-only URL-safe passwords (for example: openssl rand -hex 24).
# POSTGRES_PASSWORD is the local bootstrap/admin role password;
# SETU_MIGRATION_DB_PASSWORD and SETU_RUNTIME_DB_PASSWORD are for the dedicated
# migration and runtime roles. Keep SETU_MIGRATION_DATABASE_URL and
# SETU_DATABASE_URL in sync for host-side Go commands.
```

`.env` is ignored by Git (`.env.example` is the checked-in template with placeholders only). Docker Compose reads `.env` automatically from the repository root. Use URL-safe local-only passwords because Compose interpolates them into local database URLs; never reuse real credentials.

Start PostgreSQL 18 (with Colima, run `colima start` first and confirm `docker context show` reports the active context; Docker Desktop and OrbStack work the same way):

```sh
docker compose up -d postgres
docker compose ps    # wait for (healthy)
```

The container binds only to `127.0.0.1` and waits until `pg_isready` passes its health check. If host port `5432` is already occupied by another PostgreSQL instance, set `SETU_POSTGRES_PORT` in `.env` (for example `55432`) before starting Compose and use that port in host-side URLs.

### Local role provisioning (bootstrap)

`setu_runtime` must exist before migration `000004_tenant_isolation_rls` is applied because its policies/grants reference the role. The one-shot `bootstrap` service runs `scripts/bootstrap-local-db.sql` as the local `POSTGRES_USER` admin role after PostgreSQL is healthy:

```sh
docker compose run --rm bootstrap   # or: make bootstrap
```

The bootstrap script is idempotent (safe to re-run) and:

- creates or updates `setu_migration`, `setu_runtime` and `setu_worker` with `LOGIN` and `NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS`;
- sets their passwords from `SETU_MIGRATION_DB_PASSWORD`, `SETU_RUNTIME_DB_PASSWORD` / `SETU_WORKER_DB_PASSWORD` using `psql` environment lookup and SQL literal quoting (`format(..., %L)`), not shell interpolation;
- ensures `setu_runtime` is not a member of `setu_migration`;
- makes `setu_migration` the owner of the local database, the `public` schema and any pre-existing public objects owned by the bootstrap role (an upgrade path for local volumes created before P1.2; data is untouched);
- never runs migrations and never provisions production roles.

The local admin/bootstrap credentials (`POSTGRES_USER`/`POSTGRES_PASSWORD`) are used only by the PostgreSQL container and bootstrap script. They are never passed to the API container. `setu_migration` is a non-superuser login role that owns schema objects and is used only by `cmd/migrate`; `setu_runtime` is a non-owner, non-superuser role without `BYPASSRLS` used only by `cmd/api`; `setu_worker` is a separate non-owner, non-superuser role without `BYPASSRLS` and with zero direct table privileges, used only by the in-process invitation outbox worker through five narrow `SECURITY DEFINER` functions. Re-running bootstrap updates the three role passwords from `.env`. Changing `POSTGRES_PASSWORD` after the volume was initialised does not change the admin role password stored in PostgreSQL.

### Explicit migrations and host-side commands

Apply migrations explicitly with the dedicated migration role (never on API startup):

```sh
docker compose run --rm migrate up       # or: make migrate ARGS="up"
docker compose run --rm migrate version  # or: make migrate ARGS="version"
docker compose run --rm migrate down 1   # deliberate rollback; can remove data
```

The `migrate` container receives only `SETU_MIGRATION_DATABASE_URL` (constructed with hostname `postgres` and the `setu_migration` credentials). The `api` container receives only `SETU_DATABASE_URL` (constructed with hostname `postgres` and the `setu_runtime` credentials). Neither container receives the other's credentials or `POSTGRES_PASSWORD`.

For tools run from your shell, export the host-side URLs. Go binaries do not load `.env`:

```sh
set -a; . ./.env; set +a
export SETU_MIGRATION_DATABASE_URL="postgres://setu_migration:${SETU_MIGRATION_DB_PASSWORD}@localhost:${SETU_POSTGRES_PORT:-5432}/${POSTGRES_DB:-setu}?sslmode=disable"
export SETU_DATABASE_URL="postgres://setu_runtime:${SETU_RUNTIME_DB_PASSWORD}@localhost:${SETU_POSTGRES_PORT:-5432}/${POSTGRES_DB:-setu}?sslmode=disable"
go run ./cmd/migrate up
```

### Persistence and lifecycle

PostgreSQL data is stored in the named Docker volume `setu_postgres_data` mounted at `/var/lib/postgresql` (PostgreSQL 18 images keep their data directory under `/var/lib/postgresql/18/docker`). Development email files use the named volume `setu_dev_email_data`. Data survives ordinary stops, restarts and `docker compose down`.

| Command | Effect |
| --- | --- |
| `docker compose stop` / `make stop` | Stop containers; containers, network and data remain. |
| `docker compose start` | Start the existing containers again. |
| `docker compose down` / `make down` | Remove containers and network; named volumes and data remain. |
| `docker compose down -v` | Remove containers and network **and delete the named data volumes**. Local database data and development emails are destroyed. Never use as normal shutdown. |

Changing `POSTGRES_PASSWORD` in `.env` after the volume has been initialised does not update the admin role password stored in PostgreSQL; update the role explicitly or, for disposable local data only, reset with `docker compose down -v` and start again. Re-running bootstrap updates the `setu_migration` and `setu_runtime` passwords.

### Using an existing local PostgreSQL instead

A local PostgreSQL 18 server works too; create a dedicated non-superuser migration/owner role and database (or let the migration role own the target schema), provision `setu_runtime` with the same restricted attributes and without membership in the migration role, and point `SETU_MIGRATION_DATABASE_URL` and `SETU_DATABASE_URL` at the matching roles. Keep the same password/role separation and never use the admin/superuser URL for the API. Do not reuse credentials from any other application or environment, and never run the local bootstrap script against a shared or production database. PostgreSQL 18 or newer is required because the schema uses the built-in `uuidv7()` function.

---
## 4. Configuration

Database configuration comes from environment variables and is loaded by `database.LoadConfig()` (runtime pool) and `database.LoadMigrationConfig()` (migration CLI), with `database.Config.Validate()`.

Runtime configuration (`cmd/api`):

| Variable | Required | Default | Validation |
| --- | --- | --- | --- |
| `SETU_DATABASE_URL` | Yes | — | `postgres://` or `postgresql://` URL for the restricted `setu_runtime` role, with a host and database name; connection parameters must be accepted by `pgx`. |
| `SETU_DATABASE_MAX_CONNS` | No | `10` | Whole number, at least `1`. |
| `SETU_DATABASE_MIN_CONNS` | No | `0` | Whole number, at least `0` and not greater than `SETU_DATABASE_MAX_CONNS`. |
| `SETU_DATABASE_MAX_CONN_LIFETIME` | No | `1h` | Go duration (`30m`, `1h`, …), greater than zero. |

Migration configuration (`cmd/migrate`):

| Variable | Required | Default | Validation |
| --- | --- | --- | --- |
| `SETU_MIGRATION_DATABASE_URL` | Yes | — | `postgres://` or `postgresql://` URL for the schema-owning migration role, with a host and database name. No fallback to `SETU_DATABASE_URL`; pool settings are ignored (migration defaults are used). |

Notes:

- There is no default database URL. If `SETU_DATABASE_URL` is unset or empty, loading runtime configuration fails with `SETU_DATABASE_URL is required`. If `SETU_MIGRATION_DATABASE_URL` is unset or empty, `cmd/migrate` fails mentioning `SETU_MIGRATION_DATABASE_URL` even when `SETU_DATABASE_URL` is set. The runtime loader never reads the migration URL, preventing accidental runtime use of the migration connection.
- Invalid URLs, unsupported schemes, missing host or database name, unknown connection parameters and invalid pool settings fail fast with an error naming the variable.
- Error messages never include the connection URL or embedded password. `Config.Redact` also replaces them in errors returned by the migrator and CLI.
- Optional connection URL parameters (for example `sslmode=disable` for local development or `connect_timeout=3`) are passed through to `pgx`. When the URL has no `connect_timeout`, pool construction uses a 5-second connect timeout.

Authentication-specific settings are loaded by `internal/auth` (`SETU_ENV`, `SETU_AUTH_COOKIE_NAME`, `SETU_AUTH_COOKIE_DOMAIN`, `SETU_AUTH_COOKIE_SECURE`, `SETU_AUTH_SESSION_TTL`, `SETU_AUTH_VERIFICATION_TTL`, `SETU_AUTH_DEV_EMAIL_DIR`) and are listed in [../README.md](../README.md#configuration). Defaults are production-safe: `SETU_ENV=production`, secure cookies required, development outbox rejected, 24h session and verification TTLs. The session TTL controls both database session expiry (`user_sessions.expires_at`) and cookie expiry; the verification TTL controls `email_verification_tokens.expires_at`.

---

## 5. Pool usage

`cmd/api` uses the pool lifecycle directly: it loads database config once at startup, calls `database.New(ctx, dbCfg)` with the signal-aware process context, closes the pool with `defer pool.Close()`, and exits with a redacted error if configuration or connectivity fails. The pool is shared by the auth and organisation services for the life of the process. Migrations are never run here.

```go
cfg, err := database.LoadConfig()
if err != nil {
    return fmt.Errorf("load database config: %w", err)
}
pool, err := database.New(ctx, cfg)
if err != nil {
    return fmt.Errorf("connect database: %s", cfg.Redact(err.Error()))
}
defer pool.Close()
if err := database.VerifyRuntimeRole(ctx, pool); err != nil {
    return fmt.Errorf("verify runtime database role: %w", err)
}
```

`VerifyRuntimeRole` fails startup unless the connected role is non-superuser, lacks `BYPASSRLS`, owns no public tables, has RLS enabled on `organisations`/`organisation_memberships` without `FORCE`, has the expected table/function grants, and does not hold table-owner/direct tenant write privileges. This makes a wrong runtime connection (for example the migration role) fail loudly instead of silently bypassing tenant isolation.

Application queries that touch tenant tables run through the transaction-scoped context helpers in `internal/platform/database/tenant_context.go`:

- `WithUserContext(ctx, pool, userID, fn)` opens a transaction, sets `setu.user_id` and explicitly clears `setu.organisation_id` with transaction-local `pg_catalog.set_config(..., true)`, then commits or rolls back and returns the callback value/error. Context clears automatically at commit/rollback and on pool reuse.
- `WithOrganisationContext(ctx, pool, userID, organisationID, fn)` sets both transaction-local settings after validating both UUIDs; callers must first validate active membership (as `organisation.Service.ResolveContext` does) before elevating from user to organisation context.
- `SetUserContext`/`SetOrganisationContext` apply the settings to a caller-supplied `pgx.Tx` for flows that need control of the transaction (for example organisation creation). Values are passed as parameterised `set_config` arguments, never interpolated SQL strings; invalid UUIDs fail before SQL execution.
- Context is transaction-local and never stored on sessions or connections; transactions/connection pools cannot leak it across requests, even after commit, rollback or concurrent pool reuse.

`database.New` validates the configuration, creates the `pgxpool`, applies `MaxConns`, `MinConns` and `MaxConnLifetime`, pings to verify connectivity, and closes the pool before returning an error if anything fails. The caller owns the pool and must call `Close()` once. Pools are safe for concurrent use.

Auth queries use parameterised SQL only (`$1`, `$2`, …) and rely on the indexes listed below for session lookup (`token_hash`), active-session revocation by user (`user_id` partial index), verification-token lookup (`token_hash`), and per-user token maintenance.

---

## 6. Migrations

Migrations are plain SQL files in `migrations/`:

```text
migrations/
├── 000001_baseline.up.sql
├── 000001_baseline.down.sql
├── 000002_identity_and_organisations.up.sql
├── 000002_identity_and_organisations.down.sql
├── 000003_authentication.up.sql
├── 000003_authentication.down.sql
├── 000004_tenant_isolation_rls.up.sql
├── 000004_tenant_isolation_rls.down.sql
├── 000005_membership_lifecycle_and_invitations.up.sql
├── 000005_membership_lifecycle_and_invitations.down.sql
├── 000006_invitation_timestamp_concurrency.up.sql
├── 000006_invitation_timestamp_concurrency.down.sql
├── 000007_invitation_outbox.up.sql
└── 000007_invitation_outbox.down.sql
```

- File names use `<sequence>_<description>.up.sql` and `.down.sql`.
- golang-migrate applies migrations in version order and records the version (and dirty flag) in the `schema_migrations` table in the target database.
- Migrations are **explicit** and never run on API startup or automatically from any process.
- Every `.up.sql` needs a working `.down.sql`.
- Never edit a migration that has already been applied to a shared environment; add a new sequential migration instead. `000001_baseline` remains unchanged.

### Commands

Run from the repository root with `SETU_MIGRATION_DATABASE_URL` exported (the migration role owns schema objects; the runtime URL is never used by `cmd/migrate`):

```sh
go run ./cmd/migrate up          # apply all pending migrations
go run ./cmd/migrate up 1        # apply the next 1 migration
go run ./cmd/migrate version     # print current version (or "no migrations applied")
go run ./cmd/migrate down 1      # roll back the last 1 migration (count required)
go run ./cmd/migrate force 1     # set version without running SQL (dirty recovery)
go run ./cmd/migrate -path DIR up # use a migration directory other than ./migrations
```

`force -1` clears the recorded version (recovery only). `up` prints `no change` when there is nothing pending. A failed migration leaves the database marked dirty; subsequent `up`/`down` runs refuse until the cause is fixed and the version is forced back to the last good state.

With all six migrations applied the version is `6`. Rolling back `000006` with `down 1` returns to version `5` and restores the exact `000005` function bodies (transaction-start `now()` semantics, re-exposing the timestamp race until `000006` is reapplied); it is lossless — `CREATE OR REPLACE FUNCTION` only, no table, constraint, RLS or row data is touched. Rolling back `000005` with `down 1` returns to version `4`, drops the membership/invitation functions and grants and drops `organisation_invitations` (deliberately losing invitation history); the other tables and policies remain. Rolling back `000004` returns to version `3`, disables/drops the RLS policies and context/security-definer helper functions, revokes runtime grants and restores the P1.1b invoker-mode ownership trigger function; `000002`/`000003` objects remain. Rolling back `000003` returns to version `2` and drops only `email_verification_tokens` and `user_sessions` (no `CASCADE`); rolling back again returns to version `1` and removes only the objects introduced by `000002` (including the ownership trigger function). `schema_migrations` and the baseline version remain, and reapplying with `up` succeeds. The `setu_runtime` role is cluster-provisioned and is not dropped by rollback.

### Why the baseline creates no tables

`000001_baseline` intentionally defines no schema objects. It was introduced when the identity/tenancy design was not settled; it exercises migration discovery, ordering, up/down execution and version tracking end to end. Identity and organisation schema arrived in `000002`.

### Summary of `000002_identity_and_organisations`

Up migration:

- Creates `users`, `organisations` and `organisation_memberships` with PostgreSQL 18 native `uuidv7()` primary keys.
- Adds check constraints, unique constraints/indexes, restrictive foreign keys and lookup/partial indexes (listed in [section 7](#7-schema)).
- Creates PL/pgSQL function `setu_assert_organisation_has_active_owner()` and two deferred constraint triggers:
  - `organisations_require_active_owner` (after insert on `organisations`).
  - `organisation_memberships_require_active_owner` (after insert, update or delete on `organisation_memberships`).
- Does not create extensions; `uuidv7()` is built into PostgreSQL 18.

Down migration:

- Drops `organisation_memberships`, `organisations`, `users` (in that order), then drops `setu_assert_organisation_has_active_owner()`.
- Does **not** use `CASCADE`: if an unexpected dependent object exists, rollback fails instead of silently dropping unrelated objects. Dropping the tables removes their indexes and triggers automatically.

### Summary of `000003_authentication`

Up migration:

- Creates `user_sessions` and `email_verification_tokens` with PostgreSQL 18 native `uuidv7()` primary keys, hash-length/expiry/timestamp/revocation/consumption checks, restrictive `ON DELETE RESTRICT` foreign keys to `users`, lookup indexes and the partial unique index `email_verification_tokens_one_unconsumed_per_user_idx` (`WHERE consumed_at IS NULL`).
- Does not create extensions or seed data. It does not alter `users`; registration uses the existing nullable `password_hash` column for Argon2id PHC hashes.
- Raw session, CSRF and verification tokens are never stored; only 32-byte SHA-256 hashes are persisted.

Down migration:

- Drops `email_verification_tokens` first, then `user_sessions`, without `CASCADE`. Existing data in those tables is lost deliberately. It leaves all `users`/`organisations` tables intact.

### Summary of `000004_tenant_isolation_rls`

Up migration (requires the `setu_runtime` role to already exist):

- Creates `public.setu_current_user_id()`, `public.setu_current_organisation_id()`, `public.setu_has_active_membership(uuid)` and `public.setu_create_organisation(text, text)` with fixed `SET search_path = ''`; revokes `EXECUTE` from `PUBLIC` and grants it only to `setu_runtime`.
- Replaces `public.setu_assert_organisation_has_active_owner()` with a `SECURITY DEFINER`, empty-`search_path` version so the deferred ownership trigger can inspect all owner memberships when invoked by the runtime role after a `SECURITY DEFINER` creation returns.
- Enables RLS on `organisations` and `organisation_memberships` (without `FORCE ROW LEVEL SECURITY`), adds `SELECT` policies for `setu_runtime`, grants tenant `SELECT` only, grants auth-table DML required by `internal/auth`, and grants `USAGE` on `public` to `setu_runtime`.
- Requires no extensions; uses PostgreSQL 18 native `uuidv7()`.

Down migration:

- Drops both policies, disables RLS on the two tenant tables, drops the four new helper functions, revokes table grants and schema usage on `setu_runtime`, and restores the original `SECURITY INVOKER` ownership trigger function with default `search_path` and `PUBLIC` execute grant. It does not drop tables or the cluster-provisioned runtime role.

### Summary of `000005_membership_lifecycle_and_invitations`

Up migration (requires the `setu_runtime` role to already exist):

- Creates `organisation_invitations` with PostgreSQL 18 native `uuidv7()`, `organisation_id uuid NOT NULL REFERENCES organisations(id) ON DELETE RESTRICT`, neutralised lowercase-email check and `admin`/`member` role check, unique 32-byte `token_hash`, expiry/created ordering checks, accepted/revoked timestamp checks, `UNIQUE (organisation_id, accepted_membership_id)` / composite FK `organisation_invitations_accepted_membership_fkey` to `organisation_memberships(organisation_id, id)` with `ON DELETE SET NULL (accepted_membership_id)`, lookup/pending indexes including partial unique `organisation_invitations_one_pending_per_email_idx` on `(organisation_id, email) WHERE accepted_at IS NULL AND revoked_at IS NULL`.
- Enables RLS (without `FORCE`) on `organisation_invitations` and adds manager-only `SELECT` policy `organisation_invitations_select_managers` for `setu_runtime` (active owner/admin membership in the organisation context). No write policies; runtime role granted `SELECT` only on this table.
- Creates the ten `SECURITY DEFINER` helper/management functions listed above with fixed `SET search_path = ''`, fully qualified relation/function names, `PUBLIC` execute revoked and `EXECUTE` granted only to `setu_runtime`.
- Function rules: `setu_create_invitation` revalidates caller as active owner/admin, revokes prior pending invitation for the organisation+email, inserts the fresh invitation and enforces TTL (1..2,592,000 seconds); `setu_accept_invitation` rejects organisation-scoped context, locks the invitation row, rejects unknown/expired/revoked/accepted tokens with a generic invalid error, locks the organisation (active only) and any existing membership, requires an active user with verified email matching the invitation, inserts an active membership, marks the invitation accepted, and consumes the token atomically; membership functions revalidate caller role and target membership within organisation context; `setu_transfer_ownership` locks the organisation row, re-reads caller role, promotes an active non-self target and demotes the caller to admin atomically. The deferred active-owner trigger remains the commit-time backstop.

Down migration:

- Revokes `EXECUTE`/table grants from `setu_runtime`, drops the membership/invitation functions, drops the `organisation_invitations_select_managers` policy, disables RLS and drops `organisation_invitations` without `CASCADE`. Existing invitation data is lost deliberately. All earlier objects are left intact.

### Summary of `000006_invitation_timestamp_concurrency`

Up migration (P1.3.2; function bodies only — no table, constraint, index, default, RLS policy or grant change):

- **Root cause fixed:** PostgreSQL `now()` is *transaction start time*, while READ COMMITTED gives each statement a fresh snapshot. A transaction that began before another committed can execute its `UPDATE` afterwards, see the newly committed invitation (`created_at` later than its own `now()`) and write `revoked_at = now() < created_at`, violating `organisation_invitations_revoked_check` (SQLSTATE `23514`). The same stale-transaction-timestamp hazard existed for `updated_at`, `accepted_at` and the expiry check after `FOR UPDATE` lock waits.
- **`setu_create_invitation`:** the reissue `UPDATE` stamps `revoked_at`/`updated_at` with `pg_catalog.clock_timestamp()` per row (always ≥ `created_at` of any row visible to that statement); `v_now` is then captured **after** the `UPDATE` finishes acquiring all row locks and is used explicitly for the new row's `created_at`, `updated_at` and `expires_at`, so a reissued invitation never predates the rows it revoked.
- **`setu_revoke_invitation`:** `v_now` is captured **after** `SELECT ... FOR UPDATE` acquires the invitation row lock, so lock waits cannot leave a stale timestamp.
- **`setu_accept_invitation`:** the expiry check uses `clock_timestamp()` evaluated after the invitation row lock is held, and `accepted_at`/`updated_at` use a `v_now` captured after all row locks (invitation, organisation, membership) are held — an invitation expiring during a lock wait is rejected rather than accepted on a stale timestamp.
- Signatures, `SECURITY DEFINER`, empty `search_path`, ownership, revoked `PUBLIC` execute and `setu_runtime`-only grants are re-asserted unchanged. The `revoked_at >= created_at` invariant and all other constraints are preserved, not weakened.

Down migration:

- `CREATE OR REPLACE`s the same three functions with the exact `000005` bodies (transaction-start `now()`), restoring previous definitions byte-for-byte. Lossless and non-destructive: no data, constraint, RLS policy or grant is modified. Rolling back intentionally re-exposes the timestamp race until `000006` is reapplied.

### Summary of `000007_invitation_outbox`

Up migration (P1.4b; see [INVITATION_OUTBOX_DESIGN.md](INVITATION_OUTBOX_DESIGN.md) for the full design and reconciliation):

- **Table `public.invitation_outbox`:** one row per invitation with `id`, `invitation_id` (unique), `organisation_id`, composite tenant FK `(organisation_id, invitation_id)` → `organisation_invitations`, `idempotency_key` (unique, stable per delivery intent), `key_version`, nullable `encrypted_payload` (71 bytes: 12-byte nonce || 43-char base64url token || 16-byte GCM tag; NULL means crypto-shredded), `payload_purged_at`, `status`, `attempts`, `max_attempts` (default 8, single authoritative limit), `next_retry_at`, `lease_owner`, `claim_token`, `lease_expires_at`, `last_error_class`, `last_error_at`, `provider_message_id`, `delivered_at`, `cancelled_at`, `created_at`, `updated_at`. The token hash, email, role and timestamps used for AES-GCM AAD are read from the joined `organisation_invitations`/`organisations` rows, never duplicated into the outbox. Trigger-enforced state transition graph and a per-organisation cap of 100 active (`pending`, `processing`, `retryable_failed`) rows.
- **Two-phase enqueue:** drops the 4-argument `setu_create_invitation` and replaces it with `setu_reserve_invitation(text,text,bytea,integer,uuid,uuid,text)` (returns authoritative `created_at`/`expires_at` after taking the organisation row lock) + `setu_insert_invitation_outbox(uuid,uuid,text,bytea)` so the API can build canonical AAD and encrypt before inserting both rows in one transaction.
- **Cancellation trigger:** `invitation_outbox_cancel_check` on `organisation_invitations` cancels and crypto-shreds queued rows as soon as `accepted_at` or `revoked_at` is set.
- **Worker role:** `setu_worker` receives `USAGE` on `public` and `EXECUTE` on exactly five `SECURITY DEFINER` functions (`setu_claim_invitation_outbox`, `setu_worker_validate_delivery`, `setu_complete_invitation_outbox`, `setu_fail_invitation_outbox`, `setu_release_invitation_outbox`), all with `search_path = ''`, schema-qualified objects and no `PUBLIC EXECUTE`. `VerifyWorkerRole` asserts this allowlist, role attributes and zero direct table privileges. Migration/ops-only helpers handle expiry and purge.

Down migration:

- Drops the cancellation trigger/function, outbox triggers, table and all `000007` functions/ACLs, and restores the exact `000006` bodies and ACLs for the invitation functions. **Destructive to outbox rows** (queued invitations cannot be recovered after rollback).

### Down migrations and data loss

`down` runs the matching `.down.sql` files. On a database with real data this can destroy data; use it deliberately and never point the migration URL at a shared or production database when rolling back. `down 2` with only one migration applied rolls back that migration and then reports `limit 1 short` (golang-migrate behaviour).

---

## 7. Schema

The schema is created by migrations `000002_identity_and_organisations` (identity/organisation tables), `000003_authentication` (session and verification-token tables), `000005_membership_lifecycle_and_invitations` (invitation table; `000004` adds RLS/functions/grants over the existing tables) and `000007_invitation_outbox` (encrypted invitation outbox and worker functions; `000006` fixes timestamp concurrency). It requires PostgreSQL 18+ (`uuidv7()`).

### 7.1 Relationships overview

```text
users (global identity) 1 ───< organisation_memberships >─── 1 organisations (tenant)
    │                                 │
    │                                 └── UNIQUE (organisation_id, user_id)
    │                                     UNIQUE (organisation_id, id)  ← tenant composite anchor
    ├──< user_sessions (opaque sessions; hashes only)
    ├──< email_verification_tokens (single-use, hashed; ≤1 unconsumed per user)
    └──< organisation_invitations >── organisations (tenant; hashed token; ≤1 pending per email)
           └── composite FK (organisation_id, accepted_membership_id) → organisation_memberships (organisation_id, id)

future tenant-owned tables:
  organisation_id uuid NOT NULL REFERENCES organisations (id)
  + composite FK (organisation_id, <parent_id>) REFERENCES <parent> (organisation_id, id)
```

- A user is a **global identity** and is not tied to a single organisation; there is no `organisation_id` column on `users`.
- An organisation can have many users; a user can belong to many organisations. Role and status are stored on `organisation_memberships`.
- A user can have many sessions over time and multiple concurrently active sessions; each session belongs to one user. Sessions carry no organisation or role context.
- A user can have many historic verification-token rows, but at most one unconsumed token at a time (partial unique index).
- Authentication/session logic is implemented in `internal/auth`; organisation creation/listing, request-scoped membership resolution, membership lifecycle (role change, suspend/reactivate/remove, ownership transfer) and invitations are implemented in `internal/organisation`. Organisation switching/deletion, tenant-scoped repositories for future business tables and a general-purpose permissions engine are not implemented.

### 7.2 Allowed values

| Table.column | Allowed values | Default | Notes |
| --- | --- | --- | --- |
| `users.status` | `pending_verification`, `active`, `suspended`, `disabled` | `pending_verification` | While `pending_verification`, `email_verified_at` must be `NULL`. |
| `organisations.status` | `active`, `suspended`, `disabled` | `active` | Organisation status is not checked by the owner trigger. |
| `organisation_memberships.role` | `owner`, `admin`, `member` | None | Must be supplied explicitly. Used by membership/invitation permission checks (see 7.9). |
| `organisation_memberships.status` | `active`, `invited`, `suspended` | None | Must be supplied explicitly. Only `active` owners satisfy the ownership invariant. |
| `organisation_invitations.role` | `admin`, `member` | None | Must be supplied explicitly. `owner` cannot be invited. |
| `organisation_invitations.email` | normalised email | None | Trimmed, lowercased, matches `^[^[:space:]@]+@[^[:space:]@]+$`, max 254 chars. |
| `organisation_invitations.token_hash` | 32-byte bytea | None | SHA-256 of 32-byte random base64url token; unique. |

Transitions between allowed membership values are enforced by the membership functions and the active-owner invariant: role changes exist only between `admin`/`member`; suspension works from `active`, reactivation from `suspended`, and removal works on non-owner memberships. Status/role transitions are not otherwise restricted by raw database checks beyond the active-owner invariant, timestamp checks and the `pending_verification`/`email_verified_at` rule. Application authentication enforces that only `active` users with `email_verified_at IS NOT NULL` can log in or use sessions: registration creates `pending_verification`; successful email verification sets `active` and `email_verified_at`; `suspended`/`disabled` users are rejected at login (after password verification) and existing sessions are rejected on subsequent requests. Organisation endpoints require active memberships in active organisations; invitation acceptance creates an active membership for an already-registered, verified user matching the invitation email.

### 7.3 Tables

#### `users` — global identity

| Column | Type | Null / default | Rules |
| --- | --- | --- | --- |
| `id` | `uuid` | `NOT NULL`, default `uuidv7()` | Primary key. UUID version 7. |
| `email` | `text` | `NOT NULL` | `users_email_check`: no leading/trailing whitespace (`email = btrim(email)`), at most 254 characters, shape `local@domain` via `^[^[:space:]@]+@[^[:space:]@]+$`. Stored **as supplied** (case preserved). |
| `display_name` | `text` | `NOT NULL` | `users_display_name_check`: `btrim(display_name) <> ''`. Not unique. |
| `password_hash` | `text` | Nullable | `users_password_hash_check`: `NULL` or non-empty. Registration writes an Argon2id PHC hash (`$argon2id$v=19$m=65536,t=3,p=2$...`). Nullable remains for schema compatibility with pre-P1.1c rows; login treats `NULL` as invalid credentials. Plaintext passwords are never stored. |
| `status` | `text` | `NOT NULL`, default `'pending_verification'` | `users_status_check` (allowed values above). `users_pending_verification_check`: `pending_verification` requires `email_verified_at IS NULL`. |
| `email_verified_at` | `timestamptz` | Nullable | `users_email_verified_at_check`: `NULL` or `>= created_at`. |
| `created_at` | `timestamptz` | `NOT NULL`, default `now()` | |
| `updated_at` | `timestamptz` | `NOT NULL`, default `now()` | `users_timestamps_check`: `updated_at >= created_at`. The database does not update it automatically; future writes must set it. |

Index: `users_email_lower_key` — unique index on `lower(email)`.

No authentication tokens, sessions, phone numbers, addresses or other personal data are stored here.

#### `organisations` — tenant/business account

| Column | Type | Null / default | Rules |
| --- | --- | --- | --- |
| `id` | `uuid` | `NOT NULL`, default `uuidv7()` | Primary key. UUID version 7. |
| `name` | `text` | `NOT NULL` | `organisations_name_check`: `btrim(name) <> ''`. **Not unique**; two organisations may share a display name. |
| `slug` | `text` | `NOT NULL` | `organisations_slug_format_check`: length 3–63, matches `^[a-z0-9]+(-[a-z0-9]+)*$`. Unique constraint `organisations_slug_key`. |
| `status` | `text` | `NOT NULL`, default `'active'` | `organisations_status_check` (allowed values above). |
| `created_at` | `timestamptz` | `NOT NULL`, default `now()` | |
| `updated_at` | `timestamptz` | `NOT NULL`, default `now()` | `organisations_timestamps_check`: `updated_at >= created_at`. Not auto-updated. |

Indexes/constraints: primary key `organisations_pkey`; unique `organisations_slug_key` on `(slug)`. No billing, GST, tax or manufacturing fields are collected yet.

#### `organisation_memberships` — organisation-scoped access

| Column | Type | Null / default | Rules |
| --- | --- | --- | --- |
| `id` | `uuid` | `NOT NULL`, default `uuidv7()` | Primary key. UUID version 7. |
| `organisation_id` | `uuid` | `NOT NULL` | FK `organisation_memberships_organisation_id_fkey` → `organisations(id)` `ON DELETE RESTRICT`. |
| `user_id` | `uuid` | `NOT NULL` | FK `organisation_memberships_user_id_fkey` → `users(id)` `ON DELETE RESTRICT`. |
| `role` | `text` | `NOT NULL`, no default | `organisation_memberships_role_check`: `owner`, `admin`, `member`. Must be explicit. |
| `status` | `text` | `NOT NULL`, no default | `organisation_memberships_status_check`: `active`, `invited`, `suspended`. Must be explicit. |
| `created_at` | `timestamptz` | `NOT NULL`, default `now()` | |
| `updated_at` | `timestamptz` | `NOT NULL`, default `now()` | `organisation_memberships_timestamps_check`: `updated_at >= created_at`. Not auto-updated. |

Constraints:

- `organisation_memberships_organisation_id_user_id_key`: `UNIQUE (organisation_id, user_id)` — no duplicate membership for the same user in the same organisation.
- `organisation_memberships_organisation_id_id_key`: `UNIQUE (organisation_id, id)` — composite tenant anchor for future tenant-scoped foreign keys.
- `organisation_memberships_organisation_id_fkey`: `FOREIGN KEY (organisation_id) REFERENCES organisations (id) ON DELETE RESTRICT`.
- `organisation_memberships_user_id_fkey`: `FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE RESTRICT`.
- Role, status and timestamp check constraints listed above.

Indexes:

- `organisation_memberships_user_id_idx` on `(user_id)` — supports “which organisations does this user belong to?”.
- `organisation_memberships_active_owners_idx` on `(organisation_id)` `WHERE role = 'owner' AND status = 'active'` — supports ownership checks and owner lookups.
- The unique constraint indexes on `(organisation_id, user_id)`, `(organisation_id, id)` and the primary key on `(id)` also serve lookups (the composite indexes cover leading `organisation_id` lookups).

#### `user_sessions` — opaque sessions

Created by migration `000003_authentication`. A session is a server-side record keyed by the SHA-256 hash of an opaque session token; the raw token exists only in the client cookie.

| Column | Type | Null / default | Rules |
| --- | --- | --- | --- |
| `id` | `uuid` | `NOT NULL`, default `uuidv7()` | Primary key. UUID version 7. |
| `user_id` | `uuid` | `NOT NULL` | FK `user_sessions_user_id_fkey` → `users(id)` `ON DELETE RESTRICT`. |
| `token_hash` | `bytea` | `NOT NULL` | SHA-256 of the raw session token; `user_sessions_token_hash_check` requires `octet_length = 32`; unique constraint `user_sessions_token_hash_key`. Raw token never stored. |
| `csrf_token_hash` | `bytea` | `NOT NULL` | SHA-256 of the session-bound CSRF token; `user_sessions_csrf_token_hash_check` requires `octet_length = 32`. Raw CSRF token never stored. |
| `created_at` | `timestamptz` | `NOT NULL`, default `now()` | |
| `expires_at` | `timestamptz` | `NOT NULL` | Absolute expiry; `user_sessions_expiry_check`: `expires_at > created_at`. |
| `last_used_at` | `timestamptz` | `NOT NULL`, default `now()` | `user_sessions_last_used_at_check`: `last_used_at >= created_at`. Updated at most once per 5 minutes using database `now()`. |
| `revoked_at` | `timestamptz` | Nullable | `user_sessions_revoked_at_check`: `NULL` or `>= created_at`. Set on logout or revoke-all. |

Indexes/constraints: primary key; unique `user_sessions_token_hash_key` on `(token_hash)` (session lookup); partial index `user_sessions_user_id_active_idx` on `(user_id) WHERE revoked_at IS NULL` (active session revocation/lookup). The unique constraint's index also enforces token-hash uniqueness.

Lifecycle:

- On successful login (active, verified user), the service generates a 32-byte random session token and a separate 32-byte random CSRF token (base64url, 43 characters), stores only their SHA-256 hashes, and sets `expires_at = now() + session TTL` (default 24h). Raw tokens are returned only via cookies.
- Every authenticated request looks up `token_hash`, requires `revoked_at IS NULL`, `expires_at > now()`, and a user with `status = 'active'` and non-null `email_verified_at`. Expired or revoked sessions are rejected but not deleted automatically.
- If `last_used_at` is older than 5 minutes, authentication updates it to database `now()` (guarded so concurrent requests do not write more often than the throttle); recent requests do not write.
- Logout sets `revoked_at = now()` for that session only. `RevokeAllSessions` updates all `revoked_at IS NULL` rows for a user (internal service capability; no HTTP endpoint yet).
- The schema permits a user to have multiple active sessions. Sessions have no organisation/role columns.

#### `email_verification_tokens` — email verification tokens

Created by migration `000003_authentication`. A row represents a single-use, time-limited email verification token, stored only as a hash.

| Column | Type | Null / default | Rules |
| --- | --- | --- | --- |
| `id` | `uuid` | `NOT NULL`, default `uuidv7()` | Primary key. UUID version 7. |
| `user_id` | `uuid` | `NOT NULL` | FK `email_verification_tokens_user_id_fkey` → `users(id)` `ON DELETE RESTRICT`. |
| `token_hash` | `bytea` | `NOT NULL` | SHA-256 of raw verification token; `email_verification_tokens_token_hash_check` requires `octet_length = 32`; unique constraint `email_verification_tokens_token_hash_key`. |
| `created_at` | `timestamptz` | `NOT NULL`, default `now()` | |
| `expires_at` | `timestamptz` | `NOT NULL` | `email_verification_tokens_expiry_check`: `expires_at > created_at`. |
| `consumed_at` | `timestamptz` | Nullable | `email_verification_tokens_consumed_at_check`: `NULL` or `>= created_at`. Set when verification succeeds. |

Indexes/constraints: primary key; unique `email_verification_tokens_token_hash_key` on `(token_hash)`; index `email_verification_tokens_user_id_idx` on `(user_id)`; partial unique index `email_verification_tokens_one_unconsumed_per_user_idx` on `(user_id) WHERE consumed_at IS NULL` enforcing **at most one unconsumed token per user**.

Lifecycle and policy:

- **Issuance:** registration creates a `pending_verification` user and a token (32 random bytes base64url, 43 chars; only SHA-256 hash stored) in the same transaction, with `expires_at = now() + verification TTL` (default 24h). Delivery is via the `EmailSender` boundary; production has no provider yet.
- **Verification:** the service hashes the submitted token, finds a row matching `token_hash` with `consumed_at IS NULL` and `expires_at > now()`, locks the owning user row (`FOR UPDATE`), marks the token consumed, and sets the user to `active` with `email_verified_at = now()` only if the user is still `pending_verification` with `email_verified_at IS NULL`. Token consumption and activation commit atomically; concurrent attempts with the same token succeed exactly once and others get a generic invalid-token error.
- **Failures:** unknown, previously consumed, expired or reissued tokens are rejected with the same `400` response. Invalid attempts do not consume a valid token. Expired unconsumed rows remain until superseded; they are never accepted.
- **Reissue policy:** issuing a new token (`IssueEmailVerificationToken`, internal only; no HTTP resend endpoint) locks the pending user, deletes **all** prior unconsumed tokens for that user, inserts a new token and delivers it in the same transaction. Issuing is rejected for users who are not `pending_verification`/`email_verified_at IS NULL`. The partial unique index guarantees the one-unconsumed-token invariant even against concurrent issuance.
- **Multiple registrations:** a duplicate case-insensitive registration succeeds silently for the caller (`202`) without creating a user, issuing a token, invalidating an existing token or sending email.

#### `organisation_invitations` — organisation-scoped invitations

Created by migration `000005_membership_lifecycle_and_invitations`. An invitation is a single-use, expiring offer of an `admin` or `member` membership to an email address; only the SHA-256 hash of its token is stored.

| Column | Type | Null / default | Rules |
| --- | --- | --- | --- |
| `id` | `uuid` | `NOT NULL`, default `uuidv7()` | Primary key. UUID version 7. |
| `organisation_id` | `uuid` | `NOT NULL` | FK `organisation_invitations_organisation_id_fkey` → `organisations(id)` `ON DELETE RESTRICT`. |
| `email` | `text` | `NOT NULL` | `organisation_invitations_email_check`: trimmed/lowercase shape check, max 254 characters. |
| `role` | `text` | `NOT NULL` | `organisation_invitations_role_check`: `admin` or `member` only. |
| `invited_by_user_id` | `uuid` | `NOT NULL` | FK `organisation_invitations_invited_by_user_id_fkey` → `users(id)` `ON DELETE RESTRICT`. Derived from caller context, not client input. |
| `token_hash` | `bytea` | `NOT NULL` | SHA-256 of raw invitation token; `organisation_invitations_token_hash_check` requires `octet_length = 32`; unique constraint `organisation_invitations_token_hash_key`. |
| `created_at` | `timestamptz` | `NOT NULL`, default `now()` | |
| `expires_at` | `timestamptz` | `NOT NULL` | `organisation_invitations_expiry_check`: `expires_at > created_at`. |
| `accepted_at` | `timestamptz` | Nullable | Set atomically with acceptance. |
| `accepted_membership_id` | `uuid` | Nullable | Composite FK `(organisation_id, accepted_membership_id)` → `organisation_memberships(organisation_id, id)` `ON DELETE SET NULL (accepted_membership_id)`; check ties it to `accepted_at`. |
| `revoked_at` | `timestamptz` | Nullable | Set on explicit revoke or when a newer invitation for the same organisation+email is issued. |
| `updated_at` | `timestamptz` | `NOT NULL`, default `now()` | `updated_at >= created_at`; functions update it on state changes. |

Indexes/constraints: primary key; unique `organisation_invitations_token_hash_key` on `(token_hash)`; partial unique `organisation_invitations_one_pending_per_email_idx` on `(organisation_id, email) WHERE accepted_at IS NULL AND revoked_at IS NULL`; lookup indexes on `(organisation_id, created_at)` and `(organisation_id, email)`; check constraints reject invalid email/role/hash/expiry/timestamp states and prevent accepted/revoked inconsistency.

Lifecycle and token handling:

- **Creation:** owner/admin in organisation context calls `POST /api/v1/organisations/current/invitations`. The email is trimmed/lowercased and role restricted to `admin`/`member`; the service generates 32 random bytes (43-char base64url), stores only the SHA-256 hash, and calls `setu_create_invitation(email, role, hash, ttl)`. The function revalidates caller role/tenant context, revokes any prior pending invitation for the same organisation+email, and inserts the new pending row. TTL defaults to 7 days (`SETU_INVITATION_TTL`, max 30 days) and the DB enforces the same maximum.
- **Reissue:** creating again for the same organisation+email revokes the previous pending invitation (its token stops working) and creates a new row/token; token hashes are unique and pending uniqueness is enforced by the partial index.
- **Acceptance:** `POST /api/v1/invitations/accept` requires an authenticated session+CSRF, sends only the raw token, and runs `setu_accept_invitation(hash)` under user context with organisation context explicitly cleared. The function locks the invitation, rejects unknown/expired/revoked/accepted tokens with one generic invalid error, locks the active organisation and any existing membership, requires an active user with `email_verified_at IS NOT NULL` whose lowercased email matches, creates the active membership with the invitation role, and marks the invitation accepted. Unregistered invitees must register, verify and log in first; no membership row exists before acceptance.
- **Revocation:** `DELETE .../invitations/{id}` marks a pending invitation revoked; revoking an accepted/revoked invitation returns a conflict. Revoked/expired invitations are retained (not deleted) and always rejected on acceptance.
- **Timestamp semantics (P1.3.2, migration `000006`):** the invitation mutation functions stamp `revoked_at`, `accepted_at`, `updated_at`, `created_at` and `expires_at` with `pg_catalog.clock_timestamp()` (real wall-clock execution time), captured only after the relevant `FOR UPDATE`/`UPDATE` row locks are held — never transaction-start `now()`. This keeps `revoked_at >= created_at`, `updated_at >= created_at` and `expires_at > created_at` true even when a transaction waited on locks while another transaction committed an invitation meanwhile.
- **Token security:** raw tokens are 256-bit random 43-character base64url strings; `organisation_invitations.token_hash` and `invitation_outbox.token_hash` store only 32-byte SHA-256 hashes over that string. Raw tokens are never returned by API/list types or logged; they exist transiently in memory for delivery and at rest only as AES-256-GCM ciphertext bound by canonical AAD to the key version, outbox/invitation/organisation IDs, hash, email, role and timestamps. The versioned JSON keyring requires owner-only file permissions; the worker decrypts only live, claimed rows and crypto-shreds `encrypted_payload` (NULL + `payload_purged_at`) on acceptance, revocation, expiry or permanent failure. There is no production email provider; `InvitationSender` fails closed (the development-only mode-`0600` file sender is rejected in production), so queued invitations wait for a sender instead of failing creation.

### 7.4 Email normalisation and uniqueness

- **Storage:** the database does not lowercase, trim or otherwise rewrite `email`. The value is stored exactly as supplied (case preserved), and the check constraint rejects leading/trailing whitespace and malformed or over-long values.
- **Uniqueness:** a unique index on `lower(email)` makes uniqueness case-insensitive: `Alice@Example.com`, `alice@example.com` and `ALICE@EXAMPLE.COM` collide. This is based on the database collation.
- **Application layer (P1.1c):** registration and login trim surrounding whitespace and validate shape/length before querying or inserting, preserving the trimmed case in the stored value. Login and duplicate-registration checks match case-insensitively via `lower(email)`. No provider-specific canonicalisation (for example dot-stripping or plus-tag removal) is attempted.
- **Verification:** email ownership is established by the single-use verification token flow (`email_verification_tokens`) before an account becomes `active`. Delivery goes through `EmailSender`; the only non-default implementation is a development-only file outbox, and no production provider exists yet.
- If the application later decides to canonicalise stored emails, change the storage rule deliberately in a migration/documentation update rather than relying on implicit rewriting.

### 7.5 Organisation slug strategy

- **Canonical form:** lowercase ASCII letters and digits only, hyphen-separated, 3–63 characters, no leading/trailing hyphen and no repeated hyphens (`^[a-z0-9]+(-[a-z0-9]+)*$`).
- **Normalisation:** the database does not silently rewrite slugs. It rejects non-canonical input via `organisations_slug_format_check`. `internal/organisation` canonicalises API input before insert: trim surrounding whitespace; lowercase ASCII letters; map runs of spaces/underscores/hyphens to a single hyphen; drop leading/trailing hyphens; reject non-ASCII or disallowed characters; enforce 3–63 characters. The canonical slug is stored and returned to the caller; malformed input receives a `400` validation error.
- **Uniqueness:** `organisations_slug_key` is an exact unique constraint because valid slugs are already lowercase/canonical. API creation maps duplicate slugs (including canonical collisions and concurrent insert races) to `409` without exposing SQL errors; no automatic suffixing is performed.
- **Names:** organisation names are display values and are not unique. The API trims names, rejects empty/control-character input and names over 200 characters, and stores the trimmed value; slug collisions are not resolved automatically.
- **Reserved slugs:** no blocked/reserved-word list (for example `admin`, `api`, `www`) is enforced yet; add it when routing/slug resolution is implemented.

### 7.6 UUID strategy

- All six tables (`users`, `organisations`, `organisation_memberships`, `user_sessions`, `email_verification_tokens`, `organisation_invitations`) use `id uuid PRIMARY KEY DEFAULT uuidv7()`.
- `uuidv7()` is PostgreSQL 18's built-in time-ordered UUID generator. No extension (such as `pgcrypto` or `uuid-ossp`) is required, so there are no extension ownership/installation concerns or rollback side effects.
- No Go UUID package is introduced; insert paths omit `id` and let PostgreSQL generate it.
- The migration requires PostgreSQL 18+; against an older server it fails on `uuidv7()`. The local Compose image is pinned to PostgreSQL 18.

### 7.7 Ownership invariant

**Rule:** every organisation must have at least one membership with `role = 'owner'` and `status = 'active'`.

**Enforcement (database triggers):**

- Two `DEFERRABLE INITIALLY DEFERRED` constraint triggers call `setu_assert_organisation_has_active_owner()`:
  - After `INSERT` on `organisations`.
  - After `INSERT`, `UPDATE` or `DELETE` on `organisation_memberships`.
- Checks run at `COMMIT`. Creating an organisation and its first active owner membership must happen in the **same transaction** (normally an implicit single-statement transaction for single-row inserts); a standalone `INSERT INTO organisations ...` fails at commit with SQLSTATE `23514` and the organisation is rolled back.
- Invited or suspended owners and active non-owners do not satisfy the invariant. Demoting, suspending or deleting the sole active owner fails. Promoting another member to active owner first and then demoting/removing the previous owner (ownership transfer) succeeds; `setu_transfer_ownership` performs both updates atomically under an organisation-row lock.
- For each affected organisation, the trigger locks the `organisations` row with `SELECT ... FOR UPDATE` (organisation IDs are processed in sorted order) before checking for an active owner. This serialises concurrent last-owner removals: if two transactions each try to demote one of two owners, one commits and the other fails the check, leaving at least one active owner. Integration tests exercise this concurrently.
- Deleting an organisation together with all of its memberships in one transaction is allowed: the deferred membership trigger sees the organisation row is gone and does not require an owner.

**Limitations:**

- A row-level check can only enforce the rule for normal `INSERT`/`UPDATE`/`DELETE` DML. `TRUNCATE` does not fire row triggers, and superusers can disable triggers; application roles must not be granted `TRUNCATE` (no database roles are implemented yet). Multi-row statements, direct DDL or replication/session role changes are outside this guard.
- The trigger function is `SECURITY DEFINER` (empty `search_path`, runtime-only execute), so it can inspect all memberships when invoked after runtime-role writes; the runtime role still has no direct `INSERT`/`UPDATE`/`DELETE` privilege on memberships or organisations.
- The check covers `organisation_memberships.role` and `status` only. It does not require the owning user's `users.status` to be `active`, does not restrict membership status transitions, and does not enforce any role hierarchy beyond requiring an owner.
- Organisation creation is now implemented transactionally in `internal/organisation`: the organisation and initial active `owner` membership are committed together and failed inserts roll back without orphan rows. P1.1f implements ownership transfer (`setu_transfer_ownership`) and maps the trigger's `check_violation` (SQLSTATE `23514`) to `ErrLastOwner` / HTTP `409` in the membership services; other raw SQL paths still see the PostgreSQL error directly.
- Organisation deletion is not implemented in the API. Deleting an organisation requires deleting its memberships and the organisation in the same transaction; future tenant-owned rows referencing the organisation/memberships must be removed or archived first because foreign keys use `RESTRICT`.

### 7.8 Tenant isolation and composite constraints

**Implemented at the schema level:**

- Global identity (`users`) is separate from organisation-scoped access (`organisation_memberships`); one user can hold different roles in different organisations without duplicate accounts.
- Membership ownership is explicit via `organisation_id`; `UNIQUE (organisation_id, user_id)` prevents duplicate membership in one organisation.
- Tenant-owned tables include `organisation_id uuid NOT NULL REFERENCES organisations (id)` and reference org-owned parent rows using composite foreign keys against parent `UNIQUE (organisation_id, id)` anchors. `organisation_memberships` provides the first anchor; `organisation_invitations` is the first tenant-owned table using a composite FK (`(organisation_id, accepted_membership_id)` → `organisation_memberships(organisation_id, id)`).
- Integration tests create a temporary representative tenant-owned probe table with `FOREIGN KEY (organisation_id, membership_id) REFERENCES organisation_memberships (organisation_id, id)` and verify that PostgreSQL rejects cross-organisation pairs (for example org A paired with a membership from org B), even though each ID exists individually. The probe table is dropped after the test.

**Implemented application/database checks (P1.1d–P1.1f):**

- Organisation creation requires an authenticated, email-verified user and CSRF validation; the user becomes an active `owner`. Listing joins `organisations` and `organisation_memberships` scoped to the authenticated user and returns only active organisations with active memberships.
- Organisation-context middleware resolves the client-selected `X-Organisation-ID` on every request with a parameterised database query for an active membership in an active organisation; it does not trust client-supplied role/status/membership values and returns one generic denial for unknown, other-user, suspended-membership and inactive-organisation cases. Validated user/organisation/membership IDs and role are attached to the request context only (never persisted in the session).
- Membership and invitation management is enforced inside the `SECURITY DEFINER` database functions using transaction-scoped user/organisation context, and `organisation_invitations` has RLS; cross-organisation membership/invitation IDs are treated as unknown/generic not-found, and cross-organisation composite FK references are rejected. These are defence-in-depth checks, not a complete tenant-isolation guarantee: future tenant-owned tables and all repositories must follow the same patterns.

**Not implemented (so tenant isolation is not complete):**

- No tenant-owned business tables exist yet (connections, credentials, workflows, triggers, executions, etc.). RLS is enabled only on `organisations`, `organisation_memberships` and `organisation_invitations`; future tables still need policies.
- No tenant-scoped repositories, query guards or reusable domain authorisation layer exist for business data; future tables and services must adopt the composite-FK pattern, RLS policies and validated transaction context.
- Production secrets/role provisioning automation, backups and monitoring are not implemented. Do not treat the current RLS foundation as complete production multi-tenant isolation by itself.

### 7.9 Row Level Security (implemented in `000004`)

RLS is enabled on `organisations` and `organisation_memberships` in migration `000004_tenant_isolation_rls` and on `organisation_invitations` in migration `000005_membership_lifecycle_and_invitations`. Global auth tables (`users`, `user_sessions`, `email_verification_tokens`) deliberately have **no RLS** because authentication and pre-org flows must perform global lookups (login by email, session/verification-token lookup by hash, per-user token rotation). They are protected by least-privilege runtime grants and application/service validation instead, not by tenant RLS.

**Context and policies:**

- Transaction-scoped settings are `setu.user_id` and `setu.organisation_id`. They are set only through parameterised `pg_catalog.set_config(..., true)` calls by `internal/platform/database/tenant_context.go`; context is local to the transaction and disappears at commit/rollback. `SetUserContext` also explicitly clears `setu.organisation_id` so a pooled connection can never retain organisation scope.
- `setu_current_user_id()` and `setu_current_organisation_id()` parse the settings with a UUID regex and return `NULL` for missing/malformed values. Policies therefore **fail closed** on absent or malformed context instead of falling back to broad visibility or raising cast errors.
- `organisations_select_tenant` (`SELECT`, `TO setu_runtime`): a row is visible only when it is `active`, the current user has an active membership in it, and — when `setu.organisation_id` is set — the row id equals that organisation. User context (no organisation setting) lists all active organisations the user actively belongs to; organisation context narrows to that one organisation.
- `organisation_memberships_select_own_active` (`SELECT`, `TO setu_runtime`): a membership row is visible only when it belongs to the current user, is `active`, the organisation is active and the current user has an active membership in it (which also enforces organisation context when set). Suspended/invited memberships and suspended/disabled organisations are hidden. The full member roster is served by `setu_list_organisation_members()` rather than widening this policy.
- `organisation_invitations_select_managers` (`SELECT`, `TO setu_runtime`): an invitation row is visible only in matching organisation context when the current user has an active owner/admin membership in that organisation and it is active. Members, suspended users, missing context and other organisations see zero rows.
- There are **no `INSERT`/`UPDATE`/`DELETE` policies or grants** on tenant tables. The runtime role has `SELECT` only. Tenant writes go only through `SECURITY DEFINER` functions (`setu_create_organisation`, membership/invitation functions) that derive identity/tenant from transaction context.
- Policies check membership through the helper `setu_has_active_membership(uuid)` rather than querying memberships inline, avoiding recursive RLS evaluation. The helper derives the user from transaction context and takes no user parameter, so callers cannot request another user's membership. It is `SECURITY DEFINER` so it can read the membership rows while the runtime role's own policy is being evaluated.

**RLS and the table owner / `FORCE` decision:**

- `FORCE ROW LEVEL SECURITY` is intentionally **not enabled**. The table owner is the trusted migration role (and the owner of the narrow `SECURITY DEFINER` helpers). The owner needs to bypass RLS during migrations and inside those helpers (for example creating an organisation and its owner membership, or the ownership trigger reading all owner rows). The runtime role `setu_runtime` is a non-owner and can never acquire ownership/membership in the owner role or `BYPASSRLS` in the intended provisioning; it is therefore always subject to RLS. If RLS were forced, the owner-run creation and ownership-trigger helpers would be blocked unless redesigned with further privileged escalation. The trade-off is that a compromised migration/owner credential bypasses RLS; that credential is restricted to migration/operations and is never given to the API.
- `VerifyRuntimeRole` at API startup plus integration tests assert the runtime role is non-superuser, lacks `BYPASSRLS`, owns no public tables and is not a member of the owner role.

**`SECURITY DEFINER` functions and rationale:**

| Function | Security | Why it must be definer | Safety measures |
| --- | --- | --- | --- |
| `setu_has_active_membership(uuid)` | `SECURITY DEFINER`, `STABLE` | Policy helper must read `organisation_memberships`/`organisations` without recursively applying the memberships policy under the runtime caller. | Empty fixed `search_path`, fully qualified objects, user derived only from transaction context, `PUBLIC` execute revoked, grant to `setu_runtime` only, tests check definer/search_path/grants. |
| `setu_create_organisation(text, text)` | `SECURITY DEFINER` | Runtime has no direct tenant `INSERT`; this atomically inserts `organisations` and the initial active owner `organisation_memberships` row as owner. Rejects missing/malformed user context and rejects organisation-scoped context. | Empty `search_path`, qualified objects, `uuidv7()` keys, no caller-supplied user id, `PUBLIC` revoke, runtime-only grant, integration tests cover success, slug uniqueness, validation rollback and wrong-context rejection. |
| `setu_assert_organisation_has_active_owner()` | `SECURITY DEFINER` (trigger) | Deferred constraint trigger runs at commit as the invoking runtime role; it must inspect all owner memberships for the organisation, which RLS would otherwise hide. | Empty `search_path`, qualified tables, uses `pg_catalog.unnest`, `PUBLIC` revoke, runtime-only grant, restores invoker behaviour on `000004` rollback. |
| `setu_current_organisation_role(uuid)`, `setu_list_organisation_members()` | `SECURITY DEFINER` | Revalidate caller role in organisation context and return the roster hidden by the own-active-membership RLS policy. | Empty `search_path`, qualified objects, identity from `setu.user_id`/`setu.organisation_id`, `PUBLIC` revoke, runtime-only grant; integration tests assert context/permission denial. |
| `setu_create_invitation(text, text, bytea, integer)`, `setu_revoke_invitation(uuid)`, `setu_update_membership_role(uuid, text)`, `setu_suspend_membership(uuid)`, `setu_reactivate_membership(uuid)`, `setu_remove_membership(uuid)`, `setu_transfer_ownership(uuid)`, `setu_accept_invitation(bytea)` | `SECURITY DEFINER` | Runtime has no tenant writes and RLS hides rows needed for manager/acceptance checks; functions atomically enforce permission matrix, ownership invariant, single-use invitations and organisation scoping. | Empty `search_path`, fully qualified tables/functions, identity/tenant from transaction context only, `PUBLIC` revoke, runtime-only grant; cross-org targets treated as not found; tests cover permission matrix, last-owner, concurrency, cross-org denial and misuse context rejection. |

**Membership/invitation permission matrix (enforced in services and revalidated in DB functions; see sections 7.3 and 7.9):**

| Actor | View roster / invitations | Invite / revoke | Change role / suspend / reactivate / remove | Transfer ownership |
| --- | --- | --- | --- | --- |
| Active owner | Yes | Yes | Yes for active non-self members (including co-owners), except cannot assign `owner` via role change; cannot remove/suspend/change own role; last active owner protected | Yes, to one active non-self member, atomically demotes caller to admin |
| Active admin | Roster yes; invitations owner/admin only for invite/list/revoke | Yes | Only active non-owner members other than self; never owners, never own role/status, cannot assign `owner` | No (`403`) |
| Active member | Roster yes; invitations no (`403`) | No | No | No |
| Suspended / non-member / unknown org | No (`403` generic org access denied) | No | No | No |

**Organisation creation under RLS:** `internal/organisation.Service.Create` opens `WithUserContext` (setting only `setu.user_id` and clearing organisation context) and calls `SELECT * FROM public.setu_create_organisation($1, $2)`. The function inserts both rows as the owner; the deferred ownership trigger validates the active owner at commit. Duplicate slugs surface as the `organisations_slug_key` unique violation and map to `ErrSlugTaken`; callback/transaction errors roll back both inserts. Direct `INSERT`/`UPDATE`/`DELETE` on tenant tables remains denied even with valid context.

**Runtime privileges (`setu_runtime`):**

- `USAGE` on schema `public`.
- `SELECT` on `organisations`, `organisation_memberships` and `organisation_invitations`; no `INSERT`/`UPDATE`/`DELETE`/`TRUNCATE` on any of them.
- `SELECT, INSERT, UPDATE` on `users`; `SELECT, INSERT, UPDATE` on `user_sessions`; `SELECT, INSERT, UPDATE, DELETE` on `email_verification_tokens` (auth service needs). No `TRUNCATE` anywhere.
- `EXECUTE` on the fifteen `setu_*` functions above (five from `000004`, ten from `000005`); `PUBLIC` has no execute on them.
- No privileges on `schema_migrations`; no DDL/role/policy privileges; no ability to disable/force RLS or alter roles.

**Limitations:** RLS protects only `organisations`, `organisation_memberships` and `organisation_invitations`. Future tenant-owned tables must add RLS policies referencing the same transaction context and composite tenant foreign keys, and tenant-scoped repositories/services must still scope queries and authorise actions; RLS is defence in depth, not a replacement for authorisation. Auth tables remain global and rely on application checks and least-privilege grants. Pooled context is safe only if callers use the transaction context helpers (or equivalent `set_config(..., true)` inside a transaction) and never reuse a transaction/session after commit; raw pooled connections without context see no tenant rows. `FORCE RLS` is not enabled, so the migration/owner credential is trusted. Production provisioning of roles/secrets, rotation, backups and monitoring is still not implemented.

### 7.10 Delete behaviour

| Operation | Behaviour | Notes |
| --- | --- | --- |
| Delete a membership (non-owner or when another active owner remains) | Allowed | Does not affect the global user or other organisations. Accepted invitations keep their row with `accepted_membership_id` set to `NULL` via the composite FK's `ON DELETE SET NULL` action. |
| Remove a member through API | Allowed for owner/admin on non-owner self/owner rules | Calls `setu_remove_membership`; self/admin-owner cases `403`, last owner `409`. |
| Delete the sole active owner membership | Rejected (`check_violation`, SQLSTATE `23514`) | Ownership invariant via deferred trigger. Transfer ownership or delete the organisation with its memberships in the same transaction first. |
| Delete a user with sessions or verification tokens | Rejected (FK `RESTRICT`, SQLSTATE `23001`) | Deleting a global user requires first deleting its `user_sessions` and `email_verification_tokens` rows; auth records never cascade silently. |
| Delete a user with memberships or invitations | Rejected (FK `RESTRICT`, SQLSTATE `23001`) | Global user deletion never cascades into memberships, invitations or organisation data. Remove memberships (respecting owner invariant) and invitations before deleting the user. |
| Delete a user after removing all auth records and memberships | Allowed | Remaining organisations must still satisfy the active-owner invariant. |
| Delete an organisation with memberships | Rejected (FK `RESTRICT`, SQLSTATE `23001`) | Delete all memberships and the organisation in the same transaction (deleting the last owner membership alone is rejected). Future tenant-owned child rows must also be handled explicitly. |
| Delete an organisation together with all its memberships in one transaction | Allowed | Global user accounts remain; deferred owner trigger sees the organisation is gone. Integration test verifies this. |
| Delete a user after removing all memberships | Allowed | Remaining organisations must still satisfy the active-owner invariant. |

No foreign key uses `ON DELETE CASCADE`; the only `SET NULL` is `organisation_invitations.accepted_membership_id` (via the composite FK `ON DELETE SET NULL (accepted_membership_id)`) so invitation history survives membership removal without retaining a dangling reference. The deliberate decision is to prevent deleting a global user from cascading into organisation data, auth records or an organisation's memberships silently; future tenant-owned tables must also choose explicit delete/archive behaviour and document it.

### 7.11 Integrity guarantees vs known limitations

**Guaranteed by PostgreSQL constraints/triggers (verified by integration tests):**

- Required fields, non-blank display/organisation names, canonical slug format and unique slugs.
- Case-insensitive email uniqueness while preserving stored case; email shape/length and no surrounding whitespace.
- Allowed values for user status, organisation status, membership role and membership status.
- Membership references existing user and organisation; unique membership per `(organisation_id, user_id)`; composite unique anchor `(organisation_id, id)`.
- UUIDv7 primary key generation for all six tables.
- Timestamp ordering checks (`email_verified_at >= created_at`, `updated_at >= created_at`, session/verification expiry and usage timestamps) and `pending_verification` requiring `email_verified_at IS NULL`.
- At least one active owner per organisation at commit (including concurrent last-owner demotion serialisation).
- Restrictive foreign keys with no cascading deletes; composite foreign keys reject cross-organisation references (verified with a probe table and the invitation→membership composite FK). Invitation constraints: lowercased/valid email, `admin`/`member` only, 32-byte unique token hash, expiry/status timestamp rules, one pending invitation per organisation+email, composite accepted-membership FK.
- Auth tables: 32-byte hash length checks for session/CSRF/verification hashes, unique token hashes, at most one unconsumed verification token per user, session expiry/revocation/last-used ordering checks, and verification-token expiry/consumption checks.
- Auth service semantics verified by integration tests: Argon2id hashes stored and verifiable; pending accounts inactive; single-use atomic verification under concurrency; reissue invalidation; session hashes stored, expiry/revocation/status enforced; throttled `last_used_at`; CSRF session binding; concurrent revocation.
- Membership lifecycle and invitations verified by integration tests under the runtime role: invite/list/revoke/reissue/accept flows; token only delivered and stored as SHA-256 hash; TTL/expiry; revoked/consumed/unknown tokens rejected generically; unverified and email-mismatch rejection; unregistered invitee register→verify→login→accept; duplicate membership and double consumption prevented; concurrent acceptance yields one membership; delivery failure/unavailable sender behaviour; permission matrix for owner/admin/member including self-promotion/admin-managing-owner/self restrictions, owner cannot be invited, last-owner protection, suspend/reactivate/remove, atomic and concurrent ownership transfer; cross-org membership/invitation IDs not found and unchanged; invitation RLS missing/wrong/manager/member context; runtime direct-write denial on invitations and memberships; function misuse without context denied; composite FK mismatch rejected; concurrent mutual owner suspension leaves one active owner; HTTP auth/CSRF/org-header/error mapping/no-secret-in-response/no-secret-in-logs flows.
- Organisation service semantics verified by integration tests: atomic creation with initial active owner; rollback leaves no orphan organisation when membership insertion fails; duplicate and concurrent canonical slug collisions yield one organisation and `ErrSlugTaken` for losers; UUIDv7 IDs; listing excludes inactive organisations, suspended/invited memberships and other users' organisations and returns deterministic order; context resolution rejects missing/malformed IDs with validation errors and unknown/other-user/suspended-membership/inactive-organisation cases with one `ErrAccessDenied`; roles resolve per selected organisation and the role helper behaves accordingly.
- RLS/tenant-isolation foundation verified under the real restricted `setu_runtime` role: own/other-user/org-context/missing-context/suspended-membership/inactive-org denial; tenant SELECT visibility; no direct tenant writes; organisation creation atomicity and duplicate-slug mapping; ownership invariant and unique slug under runtime flow; context clearing across commit/rollback with `MaxConns=1` pool reuse; concurrent tenant isolation; runtime auth/org/CSRF HTTP flow; runtime role privilege/DDL/policy/role-change denials; `VerifyRuntimeRole` pass/fail; `SECURITY DEFINER`/`search_path`/grant catalog checks.
- Rollback of `000005` removes its table/policy/functions/grants and returns to version 4; `000004` then `000003` then `000002` remove only their own objects and preserve earlier versions; reapply succeeds. The latest version is 5.

**Known limitations / deferred to later checkpoints:**

- No production email delivery provider (development file outboxes only; `UnavailableSender` causes registration `503`, `UnavailableInvitationSender` leaves invitations queued for retry). No durable outbox for verification email; invitation delivery uses the durable encrypted outbox in `000007`. No verification-resend HTTP endpoint, password reset, refresh tokens, OAuth, organisation deletion/switching APIs or full permission engine. Rate limits are in-process only.
- Sessions are global-user sessions; organisation context is resolved per request in application middleware from `X-Organisation-ID` and is not stored in sessions. RLS and `SECURITY DEFINER` functions enforce the three existing tenant tables, but there are no tenant-scoped repositories or policies for future business tables, so tenant isolation is not complete beyond the existing tables and foundation.
- Database constraints are authoritative for storage; Go validation duplicates some rules for client errors (email shape/case-insensitive uniqueness, password length, pending/verified status). Future Go constants (roles/statuses) should be kept aligned with and tested against SQL checks.
- Token expiry/revocation is evaluated by the application (`expires_at > now()`, `revoked_at IS NULL`); expired/revoked rows are retained for audit/history and are not automatically purged. No cleanup job exists.
- Verification token rows are retained after consumption; reissuing deletes only unconsumed rows. Changing the policy would require updating the service and tests together.
- `updated_at` is not auto-updated; future writes must set it.
- Status/role transitions are not audited or history-tracked; no audit table, soft delete or archival.
- RLS covers only `organisations`, `organisation_memberships` and `organisation_invitations`; no business-domain tenant tables or tenant-scoped repositories exist yet. Auth tables have no RLS by design. The migration/owner role bypasses RLS because `FORCE` is not enabled; runtime role separation is provisioned externally and verified at API startup. Production role/secret automation is still missing, so full production tenant isolation/operations remain incomplete.
- Ownership invariant has the trigger/`TRUNCATE` limitations listed in [7.7](#77-ownership-invariant); it does not check user account status. The trigger function is `SECURITY DEFINER` under the owner role with fixed empty `search_path` and runtime-only execute; the migration/owner credential remains trusted.
- Organisation deletion/membership cleanup is intentionally transactionally explicit; no cascading deletes by design.
- PostgreSQL 18+ is required for `uuidv7()`; no compatibility fallback for older versions.
- No production operations: backups/PITR, encryption at rest, TLS requirements, monitoring, CI or deployment automation. Local Compose credentials are development-only.
- Email canonicalisation is limited to trim + case-insensitive uniqueness/shape checks; slug reserved words are not blocked yet.
- Auth lifecycle is not audited: no login/logout/revocation audit table, account lockout, anomaly detection or session listing/management endpoints. `last_used_at` has 5-minute granularity by design.

---

## 8. Tests

### Unit tests

```sh
go test ./...
```

Unit tests cover environment parsing, defaults and overrides, runtime/migration/worker URL separation (no fallback, migration loader ignores runtime pool vars), invalid/missing configuration, credential redaction, pool configuration, pool failure handling without a database, migrator validation and CLI argument parsing, Argon2id hashing/verification and parameter decoding, token generation/hashing, auth input validation, auth configuration, invitation TTL/email/role/token/sender validation and error mapping, AES-256-GCM keyring/AAD/ciphertext encryption and decryption, worker config/error classification/backoff, rate limiting, email outbox behaviour and HTTP auth/organisation/membership handlers/middleware/cookies/CSRF/error mapping. Integration tests are excluded by default via the `integration` build tag.

Race-enabled unit tests and integration-tagged vet:

```sh
go test -race -count=1 ./...
go vet -tags integration ./...
```

### Integration tests

Integration tests live in `internal/platform/database/` (including `database_integration_test.go`, `schema_integration_test.go`, `auth_integration_test.go`, `rls_integration_test.go`, `organisation_integration_test.go` and `membership_invitation_integration_test.go`) and are opt-in. They require a disposable PostgreSQL 18 database whose name ends in `_test` and the `setu_migration`/`setu_runtime` roles (run bootstrap first):
```sh
docker compose run --rm bootstrap
make test-db            # creates/resets ownership of setu_test as setu_migration
make test-integration   # runs go test -tags integration -count=1 ./... with disposable URLs
```

Manual equivalent using the local container and the two dedicated roles:

```sh
docker compose exec -T postgres sh -c 'psql -U "$POSTGRES_USER" -d postgres -v ON_ERROR_STOP=1' < scripts/create-test-db.sql

set -a; . ./.env; set +a
SETU_TEST_DATABASE_URL="postgres://setu_migration:${SETU_MIGRATION_DB_PASSWORD}@localhost:${SETU_POSTGRES_PORT:-5432}/setu_test?sslmode=disable" \
SETU_TEST_RUNTIME_DATABASE_URL="postgres://setu_runtime:${SETU_RUNTIME_DB_PASSWORD}@localhost:${SETU_POSTGRES_PORT:-5432}/setu_test?sslmode=disable" \
  go test -tags=integration -count=1 ./...
```

Safety properties:

- If `SETU_TEST_DATABASE_URL` is unset, admin integration tests skip; runtime-role tests additionally require `SETU_TEST_RUNTIME_DATABASE_URL` and skip when unset. Tests never read `SETU_DATABASE_URL` or `SETU_MIGRATION_DATABASE_URL`. `SETU_TEST_DATABASE_URL` should use the schema-owning `setu_migration` role and `SETU_TEST_RUNTIME_DATABASE_URL` the restricted `setu_runtime` role for the same `_test` database.
- Each test URL's database name must end in `_test`; the runtime URL must also target the same database as the admin URL. Invalid names fail immediately without connecting.
- Tests reset and drop only the objects created by the tests (all six migrated tables, indexes/constraints/triggers, `setu_*` functions, policies, `schema_migrations` and temporary probe tables `setu_migration_probe`, `setu_rollback_canary`, `setu_tenant_probe`, `setu_ungranted_probe`). They do not drop unrelated objects. Do not run integration packages in parallel against the same test database because each test resets the schema. The `setu_runtime` role itself is not dropped by tests.
- Use only disposable local test databases and throwaway credentials. Never point test URLs at a shared, staging or production database.

Coverage:

- **Pool and migrations:** pool construction/settings/ping/close, failure on missing database without password leakage, migration discovery/execution/rollback using the real `migrations/` directory and a temporary probe migration.
- **Schema catalog (`000002`, `000003`, `000004`, `000005`):** migrations apply at version 5; all six tables, required columns, primary/unique/check/foreign-key constraints, restrictive delete actions, indexes (including the `lower(email)` unique index, partial active-owners index, auth token indexes/partial unique unconsumed index, invitation pending-per-email unique index), trigger function and deferred triggers exist. `000004` catalog checks assert RLS enabled/not forced on `organisations`/`organisation_memberships`, no RLS on auth tables, the SELECT-only policies, function signatures, `SECURITY DEFINER` state, fixed empty `search_path`, runtime `EXECUTE` grant and absence of `PUBLIC` execute. `000005` catalog checks assert `organisation_invitations` schema/constraints/indexes/composite FK, RLS enabled/not forced with manager-only policy, runtime SELECT-only privilege, all ten function signatures/`SECURITY DEFINER`/empty `search_path`/grants, and absence after rollback. Rolling back `000005` returns to version 4 and removes only its objects; rolling back `000004` returns to version 3 and removes policies/functions/grants while restoring the invoker-mode trigger function; rolling back `000003` removes only its two tables at version 2; rolling back `000002` leaves version 1; full rollback to version 0 and reapply succeed.
- **RLS/runtime isolation (`rls_integration_test.go`):** under the actual `setu_runtime` role: runtime role attributes and privilege checks (`VerifyRuntimeRole` accepts runtime, rejects admin; no superuser/BYPASSRLS/ownership/role membership; expected table grants and function executes; ungranted table denied; DDL/ALTER TABLE/disable-or-force RLS/CREATE POLICY/CREATE ROLE/ALTER ROLE/schema_migrations/direct tenant writes all denied); RLS tenant visibility for own active organisations/memberships only, exclusion of other users, suspended memberships and inactive organisations; missing context denies all; malformed/missing/only-org context fails closed; organisation context isolates to the selected organisation; organisation creation through `setu_create_organisation` under runtime role succeeds atomically with active owner, duplicate slug returns `ErrSlugTaken` without partial rows, org-scoped/no-user context rejected, direct INSERT denied and callback error rolls back; pool reuse with `MaxConns=1` clears settings and tenants after commit and rollback and switching user/org context; concurrent context isolation across workers; runtime auth registration/verification/login/session/CSRF/revoke lifecycle; full HTTP auth + organisation + CSRF + header-spoofing flow under runtime role with no secret leakage in logs.
- **User integrity:** duplicate email rejected (exact and case variations), email case preserved, email shape/length/whitespace checks, display name/password hash/status/timestamp/verification-state checks, UUIDv7 IDs.
- **Organisation integrity:** duplicate slug rejected, slug format checks, non-unique names, status/timestamp checks, organisation without an active owner rejected at commit.
- **Membership integrity:** duplicate membership rejected, nonexistent user/organisation rejected, invalid role/status rejected, required explicit role/status rejected, timestamp check, rejection of demoting/suspending/deleting the last active owner.
- **Delete behaviour:** membership deletion, restrictive user and organisation deletion (SQLSTATE `23001`), deleting a user after memberships are removed, and deleting an organisation with all memberships in one transaction while preserving the global user.
- **Multi-organisation:** one user in multiple organisations, multiple users in one organisation, different roles per organisation, same role across organisations, membership updates/removals isolated per organisation.
- **Ownership invariant:** invited/suspended owners and active non-owners do not count; ownership transfer succeeds; concurrent last-owner demotion lets exactly one transaction commit and leaves one active owner.
- **Tenant composite FK:** a temporary representative tenant-owned table using `(organisation_id, membership_id) REFERENCES organisation_memberships (organisation_id, id)` accepts same-organisation references and rejects cross-organisation references (SQLSTATE `23503`) and referenced membership deletion (RESTRICT, SQLSTATE `23001`). The real `organisation_invitations` composite FK rejects cross-organisation `accepted_membership_id` links (SQLSTATE `23503`) and clears the reference on membership deletion.
- **Auth schema constraints (`000003`):** 32-byte hash length checks, unique session/verification token hashes, session expiry/revocation checks, verification-token expiry/consumption checks, restrictive user foreign keys (including rejecting user deletion while sessions/tokens exist), and at most one unconsumed verification token per user (partial unique index, including concurrent-like duplicate attempts).
- **Registration:** trim/case preservation, Argon2id hash storage/verification, pending-verification state, single hashed unconsumed verification token, no sessions or organisations created, case-insensitive duplicate registration is silent/no-op, validation failures create nothing, unavailable email sender creates nothing.
- **Email verification lifecycle:** valid token activates once and is marked consumed; reuse/unknown/empty tokens rejected; invalid attempts do not consume valid tokens; expired tokens rejected without activation/consumption; internal reissue invalidates prior unconsumed tokens and enforces one unconsumed token; active accounts cannot be reissued; concurrent verification succeeds exactly once (race-enabled integration run).
- **Login and sessions:** validation vs credential errors; unknown user/wrong password share `ErrInvalidCredentials`; pending/suspended/disabled rejected only after valid password; each login creates distinct raw tokens and stores only SHA-256 hashes of session and CSRF tokens; `Authenticate` resolves minimal identity, rejects tampered/missing/expired/revoked sessions and suspended/disabled users; `last_used_at` writes throttle to 5 minutes; CSRF pair/session binding validation; logout revokes one session and preserves others; `RevokeAllSessions` revokes remaining sessions and tests concurrent revoke/authenticate/logout behaviour.
- **Membership/invitation integration and HTTP flow (`membership_invitation_integration_test.go`):** invitation create/list/revoke/reissue/accept, expiry/unverified/mismatch/double-use/already-member/unregistered flow, token hash-only storage and no plaintext, no token/hash leakage in responses or logs, delivery failure rollback/unavailable sender, permission matrix and self/owner restrictions, suspend/reactivate/remove, atomic and concurrent ownership transfer, concurrent last-owner suspension, cross-org denial and FK/RLS/direct-write/function-misuse security, HTTP auth/CSRF/org-header enforcement and error mapping. Unit tests in `internal/organisation/membership_test.go` and `internal/httpserver/membership_http_test.go` cover TTL config, validation, token generation, senders, error mapping and handler response secrecy/error mapping.
- **End-to-end HTTP auth flow:** runs the real service through `httpserver` handlers and asserts register/duplicate/verify/login/`/me`/logout statuses and bodies, cookie attributes (`HttpOnly`, `Secure`, `SameSite=Lax`, CSRF cookie readable), absence of tokens in JSON, `Cache-Control: no-store`, CSRF-protected logout, cleared cookies, rejected expired cookies and suspended accounts, and that captured logs contain no passwords or raw session/CSRF/verification tokens. The runtime-role HTTP/org/auth/CSRF flow (`TestRuntimeHTTPFlowIntegration`) verifies the same handlers against `setu_runtime` plus organisation creation/list/current and header-spoofing denial.

Drop the test database when finished (or remove the local Compose volumes with `docker compose down -v`, which also deletes local development data):

```sh
docker compose exec -T postgres sh -c 'psql -U "$POSTGRES_USER" -d postgres -c "DROP DATABASE setu_test;"'
```

---

## 9. Troubleshooting

| Symptom | Likely cause and fix |
| --- | --- |
| `SETU_DATABASE_URL is required` | Export the runtime variable in the current shell; Go binaries do not load `.env`. `cmd/migrate` uses `SETU_MIGRATION_DATABASE_URL` instead. |
| `SETU_MIGRATION_DATABASE_URL is required` | `cmd/migrate` needs the migration/owner connection URL; there is no fallback to `SETU_DATABASE_URL`. |
| `verify runtime database role: ...` / API refuses to start with admin/migration URL | `cmd/api` refuses a superuser, owner-role member, `BYPASSRLS` role or role without the expected runtime grants/RLS state. Provision/use `setu_runtime` for `SETU_DATABASE_URL`; keep the owner/migration URL only for `cmd/migrate`. |
| `docker compose` error about `POSTGRES_PASSWORD` or `SETU_*` missing | Copy `.env.example` to `.env`, restrict permissions (`chmod 600 .env`) and replace all required local-only placeholders. |
| `permission denied for schema public` / runtime cannot create tables | Expected: run migrations with the schema-owning `setu_migration` role and the API with `setu_runtime`. Never provision the runtime role as schema owner. |
| `SETU_DATABASE_URL: ... URL scheme must be postgres or postgresql` | Use a `postgres://` or `postgresql://` URL including host and database name. |
| `ping database: ... connection refused` | PostgreSQL is not running or the port is wrong. Check `docker compose ps`, wait for `healthy`, and verify the port in `SETU_DATABASE_URL`. With Colima, run `colima start`. |
| `password authentication failed` | Password in the URL does not match the role. Re-run `docker compose run --rm bootstrap` after changing `SETU_MIGRATION_DB_PASSWORD`/`SETU_RUNTIME_DB_PASSWORD` in `.env`. Changing `POSTGRES_PASSWORD` after the volume was initialised has no effect on the existing admin role; reset disposable data with `docker compose down -v` or alter the role. |
| Port `5432` already allocated | Another PostgreSQL is listening. Set `SETU_POSTGRES_PORT` (for example `55432`) in `.env` and update the port in `SETU_DATABASE_URL`. Check with `lsof -nP -iTCP:5432 -sTCP:LISTEN`. |
| `migrations directory: stat ... no such file` | Run from the repository root or pass `-path` pointing at your migrations directory. |
| `function uuidv7() does not exist` | The server is older than PostgreSQL 18. Use PostgreSQL 18+ (local Compose is pinned to 18). |
| `organisation <uuid> must have at least one active owner` (SQLSTATE `23514`) | Creating an organisation without an active owner at commit, or demoting/suspending/deleting the last active owner. Insert the organisation and initial `owner`/`active` membership in one transaction; transfer ownership before demoting/removing the old owner. |
| `violates RESTRICT setting of foreign key constraint ...` (SQLSTATE `23001`) | Deleting a user or organisation that still has memberships, or a user that still has sessions/verification tokens. Remove auth records/memberships first; for an organisation delete memberships and the organisation in the same transaction. Do not expect cascading deletes. |
| `violates foreign key constraint ...` on membership insert/tenant reference (SQLSTATE `23503`) | Referenced user/organisation does not exist, or a composite `(organisation_id, parent_id)` pair belongs to another organisation. Use IDs from the same organisation. |
| `violates unique constraint "organisation_memberships_organisation_id_user_id_key"` | The user is already a member of that organisation (including any role/status). Update the existing membership instead of inserting a duplicate. |
| `violates unique constraint "users_email_lower_key"` | Another account already uses that email ignoring case. |
| `violates unique constraint "organisations_slug_key"` | Slug already taken; choose another canonical lowercase slug. |
| `Dirty database version N. Fix and force version.` | A migration failed partway. Fix the database/cause, then `go run ./cmd/migrate force <last-good-version>` (use `-1` to clear if nothing was applied). |
| `migrate down: ... limit N short` | Requested rollback of more migrations than are applied. |
| Integration tests show as skipped | Run with `-tags=integration` and set `SETU_TEST_DATABASE_URL`; the package summary looks the same as passing when all tests skip, so add `-v` to confirm. |
| `SETU_TEST_DATABASE_URL must target a database whose name ends in _test` / runtime variant | The safety guard rejected the database name or the runtime URL targets a different database from the admin URL. Create/use one dedicated `*_test` database for both URLs. |
| API exits with `load database config: SETU_DATABASE_URL is required` | Export `SETU_DATABASE_URL`; `cmd/api` now requires PostgreSQL at startup (Go binaries do not load `.env`). |
| `POST /api/v1/auth/register` returns `503 email delivery unavailable` | No email sender is configured. In local development set `SETU_AUTH_DEV_EMAIL_DIR` and `SETU_ENV=development`; production has no email provider yet. |
| register/login returns `503 authentication temporarily unavailable` | The bounded Argon2id concurrency cap (4) is busy; retry shortly. |
| login/register/verify returns `429` | In-process fixed-window rate limit hit; wait for `Retry-After` seconds. Restarting clears counters (single-process only). |
| `POST /api/v1/auth/register` returns `202` but no user is created | The email already exists (case-insensitive); duplicates are intentionally silent and do not issue a new token or email. |
| `401` on `/me` with a valid-looking cookie | Session may be expired or revoked, or the user may be suspended/disabled; sessions are also invalidated logically when user status is not `active` or email is unverified. |

---

## 10. Related

- [README.md](../README.md) — project overview, development setup, environment variables and auth endpoint references.
- [ARCHITECTURE.md](ARCHITECTURE.md) — implemented authentication/session design, target architecture, multi-tenancy, ownership invariant, RLS foundation and planned schema.
- [PRODUCT.md](PRODUCT.md) — product brief and discovery hypotheses.
