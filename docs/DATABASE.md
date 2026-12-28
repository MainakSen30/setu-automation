# Setu — PostgreSQL Foundation & Core Schema

**Status:** The PostgreSQL connection-pool foundation, versioned migration tooling, local development container, core identity/organisation schema, P1.1c authentication tables and P1.1d organisation lifecycle services are implemented, and the API connects to PostgreSQL at startup. Migration `000002_identity_and_organisations` creates `users`, `organisations` and `organisation_memberships`; migration `000003_authentication` adds `user_sessions` and `email_verification_tokens`. P1.1d adds organisation creation/listing and request-scoped membership validation in `internal/organisation` against the existing schema; no new migration was required. Row Level Security policies, tenant-scoped repositories and full membership/role management do **not** exist; application-level membership checks are not equivalent to database-enforced tenant isolation, so multi-tenancy remains incomplete. Production email delivery is not implemented.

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
- API database wiring in `cmd/api`: loads `SETU_DATABASE_URL`/pool settings, opens and pings the pool at startup, passes it to the auth and organisation services, and closes it during shutdown. Migrations still run only via `cmd/migrate`.
- Local PostgreSQL 18 container with a named volume (`compose.yaml`) and placeholder variables (`.env.example`).
- Unit tests and opt-in integration tests against a disposable `_test` database, including schema, constraint, ownership, composite tenant-key, auth/session lifecycle and concurrent revocation/verification tests.

### Not implemented

- Production email delivery (the only non-default sender is a development file outbox; `UnavailableSender` makes registration return `503`).
- OAuth, invitations, membership/role modification, ownership transfer, organisation deletion/switching, password reset and verification-resend endpoints. `users.password_hash` remains nullable in SQL for compatibility, but registration writes Argon2id hashes and login rejects accounts without a hash.
- Tenant-scoped repositories, a full RBAC/permission engine, role-restricted domain endpoints, or organisation context persisted on sessions. P1.1d resolves organisation context per request in application middleware; that is an application-level membership check, not database-enforced tenant isolation.
- Tenant-owned business tables (connections, credentials, workflows, triggers, executions, outbox, audit) and Row Level Security policies.
- Production database operations, backups, least-privilege database roles, deployment migration orchestration, CI or telemetry.

---

## 2. Components

| Path | Responsibility |
| --- | --- |
| `internal/platform/database/config.go` | `LoadConfig`, `Config.Validate`, `Config.Redact`. Parses `SETU_DATABASE_*` variables and rejects invalid URLs or pool settings. |
| `internal/platform/database/database.go` | `New(ctx, cfg)` builds a `*pgxpool.Pool`, applies pool settings, pings the database and returns it. `poolConfig` is shared with tests. |
| `internal/platform/database/migrate.go` | `NewMigrator(cfg, dir)` wires golang-migrate with the `pgx5` database driver and `file://` source. |
| `cmd/api/main.go` | Loads HTTP/auth/database config, opens and pings the pool, constructs the auth and organisation services and HTTP server, closes the pool on shutdown. |
| `internal/auth/` | Password hashing, opaque token generation, validation, auth/session service, rate limiter, config and email sender boundary. |
| `internal/organisation/` | Organisation validation and slug canonicalisation, transactional creation with initial owner membership, active-organisation listing, request-scoped membership/context resolution, role helper and context carrier. |
| `cmd/migrate/main.go` | Explicit migration CLI: `up`, `down`, `version`, `force`. |
| `migrations/` | Versioned `.up.sql` / `.down.sql` files (versions 1–3). |
| `compose.yaml` | Local PostgreSQL 18 container for development only. |
| `.env.example` | Placeholder local credentials and connection URL. Copy to `.env` (ignored by Git). |
| `internal/platform/database/database_integration_test.go` | Opt-in pool, connectivity and migration-discovery integration tests. |
| `internal/platform/database/schema_integration_test.go` | Opt-in migration, catalog, constraint, ownership, multi-organisation and composite-FK integration tests. |
| `internal/platform/database/auth_integration_test.go` | Opt-in auth/session lifecycle, concurrency, schema-constraint and end-to-end HTTP auth flow integration tests. |
| `internal/platform/database/organisation_integration_test.go` | Opt-in organisation creation/rollback/duplicate/concurrent slug, listing/filtering, context-resolution/cross-organisation denial, role-checking and end-to-end HTTP organisation flow integration tests. |

The migration CLI is separate from the API binary: `cmd/api` imports `internal/platform/database` for the connection pool and opens it at startup, but never runs migrations.

---

## 3. Local PostgreSQL

The Compose setup is for local development only.

```sh
cp .env.example .env
# Edit POSTGRES_PASSWORD in .env (and keep SETU_DATABASE_URL in sync).
```

`.env` is ignored by Git (`.env.example` is the checked-in template). Docker Compose reads `.env` automatically from the repository root.

Start PostgreSQL 18 (with Colima, run `colima start` first; Docker Desktop and OrbStack work the same way):

```sh
docker compose up -d
docker compose ps
```

The container binds only to `127.0.0.1` and waits until `pg_isready` passes its health check. If host port `5432` is already occupied by another PostgreSQL instance, set `SETU_POSTGRES_PORT` in `.env` (for example `55432`) before starting Compose and use that port in `SETU_DATABASE_URL`.

Export the connection URL for tools run from your shell. Go binaries do not load `.env`:

```sh
set -a; . ./.env; set +a
export SETU_DATABASE_URL="postgres://${POSTGRES_USER}:${POSTGRES_PASSWORD}@localhost:${SETU_POSTGRES_PORT}/${POSTGRES_DB}?sslmode=disable"
```

### Persistence and lifecycle

Data is stored in the named Docker volume `setu_postgres_data` mounted at `/var/lib/postgresql` (PostgreSQL 18 images keep their data directory under `/var/lib/postgresql/18/docker`). Data survives container restarts and `docker compose down`.

| Command | Effect |
| --- | --- |
| `docker compose stop` | Stop the container; container and data remain. |
| `docker compose start` | Start the existing container again. |
| `docker compose down` | Remove the container and network; the named volume and data remain. |
| `docker compose down -v` | Remove the container, network **and the data volume**. Local development data is deleted. |

Changing `POSTGRES_PASSWORD` in `.env` after the volume has been initialised does not change the password stored in PostgreSQL. Either update the role inside PostgreSQL or, for disposable local data only, reset with `docker compose down -v` and start again.

### Using an existing local PostgreSQL instead

A local PostgreSQL 18 server works too; create a development role and database and point `SETU_DATABASE_URL` at them. Do not reuse credentials from any other application or environment. PostgreSQL 18 or newer is required because the schema uses the built-in `uuidv7()` function.

---

## 4. Configuration

Database configuration comes from environment variables and is loaded by `database.LoadConfig()` / `database.Config.Validate()`.

| Variable | Required | Default | Validation |
| --- | --- | --- | --- |
| `SETU_DATABASE_URL` | Yes | — | `postgres://` or `postgresql://` URL with a host and database name; connection parameters must be accepted by `pgx`. |
| `SETU_DATABASE_MAX_CONNS` | No | `10` | Whole number, at least `1`. |
| `SETU_DATABASE_MIN_CONNS` | No | `0` | Whole number, at least `0` and not greater than `SETU_DATABASE_MAX_CONNS`. |
| `SETU_DATABASE_MAX_CONN_LIFETIME` | No | `1h` | Go duration (`30m`, `1h`, …), greater than zero. |

Notes:

- There is no default database URL. If `SETU_DATABASE_URL` is unset or empty, loading configuration fails with `SETU_DATABASE_URL is required`.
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
```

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
└── 000003_authentication.down.sql
```

- File names use `<sequence>_<description>.up.sql` and `.down.sql`.
- golang-migrate applies migrations in version order and records the version (and dirty flag) in the `schema_migrations` table in the target database.
- Migrations are **explicit** and never run on API startup or automatically from any process.
- Every `.up.sql` needs a working `.down.sql`.
- Never edit a migration that has already been applied to a shared environment; add a new sequential migration instead. `000001_baseline` remains unchanged.

### Commands

Run from the repository root with `SETU_DATABASE_URL` exported:

```sh
go run ./cmd/migrate up          # apply all pending migrations
go run ./cmd/migrate up 1        # apply the next 1 migration
go run ./cmd/migrate version     # print current version (or "no migrations applied")
go run ./cmd/migrate down 1      # roll back the last 1 migration (count required)
go run ./cmd/migrate force 1     # set version without running SQL (dirty recovery)
go run ./cmd/migrate -path DIR up # use a migration directory other than ./migrations
```

`force -1` clears the recorded version (recovery only). `up` prints `no change` when there is nothing pending. A failed migration leaves the database marked dirty; subsequent `up`/`down` runs refuse until the cause is fixed and the version is forced back to the last good state.

With all three migrations applied the version is `3`. Rolling back `000003` with `down 1` returns to version `2` and drops only `email_verification_tokens` and `user_sessions` (no `CASCADE`); rolling back again returns to version `1` and removes only the objects introduced by `000002`. `schema_migrations` and the baseline version remain, and reapplying with `up` succeeds.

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

### Down migrations and data loss

`down` runs the matching `.down.sql` files. On a database with real data this can destroy data; use it deliberately and never point `SETU_DATABASE_URL` at a shared or production database when rolling back. `down 2` with only one migration applied rolls back that migration and then reports `limit 1 short` (golang-migrate behaviour).

---

## 7. Schema

The schema is created by migrations `000002_identity_and_organisations` (identity/organisation tables) and `000003_authentication` (session and verification-token tables). It requires PostgreSQL 18+ (`uuidv7()`).

### 7.1 Relationships overview

```text
users (global identity) 1 ───< organisation_memberships >─── 1 organisations (tenant)
    │                                 │
    │                                 └── UNIQUE (organisation_id, user_id)
    │                                     UNIQUE (organisation_id, id)  ← tenant composite anchor
    ├──< user_sessions (opaque sessions; hashes only)
    └──< email_verification_tokens (single-use, hashed; ≤1 unconsumed per user)

future tenant-owned tables:
  organisation_id uuid NOT NULL REFERENCES organisations (id)
  + composite FK (organisation_id, <parent_id>) REFERENCES <parent> (organisation_id, id)
```

- A user is a **global identity** and is not tied to a single organisation; there is no `organisation_id` column on `users`.
- An organisation can have many users; a user can belong to many organisations. Role and status are stored on `organisation_memberships`.
- A user can have many sessions over time and multiple concurrently active sessions; each session belongs to one user. Sessions carry no organisation or role context.
- A user can have many historic verification-token rows, but at most one unconsumed token at a time (partial unique index).
- Authentication/session logic is implemented in `internal/auth`; organisation creation/listing and request-scoped membership resolution are implemented in `internal/organisation`. Invitations, membership/role modification, organisation switching/deletion and a full RBAC/permission engine are not implemented.

### 7.2 Allowed values

| Table.column | Allowed values | Default | Notes |
| --- | --- | --- | --- |
| `users.status` | `pending_verification`, `active`, `suspended`, `disabled` | `pending_verification` | While `pending_verification`, `email_verified_at` must be `NULL`. |
| `organisations.status` | `active`, `suspended`, `disabled` | `active` | Organisation status is not checked by the owner trigger. |
| `organisation_memberships.role` | `owner`, `admin`, `member` | None | Must be supplied explicitly. No functional permissions are derived yet. |
| `organisation_memberships.status` | `active`, `invited`, `suspended` | None | Must be supplied explicitly. Only `active` owners satisfy the ownership invariant. |

Transitions between allowed values are not restricted by the database beyond the active-owner invariant, timestamp checks and the `pending_verification`/`email_verified_at` rule. Application authentication enforces that only `active` users with `email_verified_at IS NOT NULL` can log in or use sessions: registration creates `pending_verification`; successful email verification sets `active` and `email_verified_at`; `suspended`/`disabled` users are rejected at login (after password verification) and existing sessions are rejected on subsequent requests. Organisation endpoints require active memberships in active organisations; membership invitations, role modification, organisation deletion/transfer and role-restricted domain endpoints remain unimplemented.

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

- All five tables (`users`, `organisations`, `organisation_memberships`, `user_sessions`, `email_verification_tokens`) use `id uuid PRIMARY KEY DEFAULT uuidv7()`.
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
- Invited or suspended owners and active non-owners do not satisfy the invariant. Demoting, suspending or deleting the sole active owner fails. Promoting another member to active owner first and then demoting/removing the previous owner (ownership transfer) succeeds.
- For each affected organisation, the trigger locks the `organisations` row with `SELECT ... FOR UPDATE` (organisation IDs are processed in sorted order) before checking for an active owner. This serialises concurrent last-owner removals: if two transactions each try to demote one of two owners, one commits and the other fails the check, leaving at least one active owner. Integration tests exercise this concurrently.
- Deleting an organisation together with all of its memberships in one transaction is allowed: the deferred membership trigger sees the organisation row is gone and does not require an owner.

**Limitations:**

- A row-level check can only enforce the rule for normal `INSERT`/`UPDATE`/`DELETE` DML. `TRUNCATE` does not fire row triggers, and superusers can disable triggers; application roles must not be granted `TRUNCATE` (no database roles are implemented yet). Multi-row statements, direct DDL or replication/session role changes are outside this guard.
- The trigger executes with the invoking role's privileges. A future least-privilege application role that writes organisations/memberships must be able to lock the organisation row (for example `UPDATE` privilege on `organisations`) or the trigger function must be revisited deliberately. No roles exist yet; migrations/connection currently use the owning role.
- The check covers `organisation_memberships.role` and `status` only. It does not require the owning user's `users.status` to be `active`, does not restrict membership status transitions, and does not enforce any role hierarchy beyond requiring an owner.
- Organisation creation is now implemented transactionally in `internal/organisation`: the organisation and initial active `owner` membership are committed together and failed inserts roll back without orphan rows. Ownership transfer/cleanup operations still require future transactional application services; the raw PostgreSQL `check_violation` (SQLSTATE `23514`) is not mapped to a domain error/API response.
- Organisation deletion is not implemented in the API. Deleting an organisation requires deleting its memberships and the organisation in the same transaction; future tenant-owned rows referencing the organisation/memberships must be removed or archived first because foreign keys use `RESTRICT`.

### 7.8 Tenant isolation and composite constraints

**Implemented at the schema level:**

- Global identity (`users`) is separate from organisation-scoped access (`organisation_memberships`); one user can hold different roles in different organisations without duplicate accounts.
- Membership ownership is explicit via `organisation_id`; `UNIQUE (organisation_id, user_id)` prevents duplicate membership in one organisation.
- Future tenant-owned tables are expected to include `organisation_id uuid NOT NULL REFERENCES organisations (id)` and reference org-owned parent rows using composite foreign keys against parent `UNIQUE (organisation_id, id)` anchors. `organisation_memberships` provides the first anchor: `UNIQUE (organisation_id, id)`.
- Integration tests create a temporary representative tenant-owned probe table with `FOREIGN KEY (organisation_id, membership_id) REFERENCES organisation_memberships (organisation_id, id)` and verify that PostgreSQL rejects cross-organisation pairs (for example org A paired with a membership from org B), even though each ID exists individually. The probe table is dropped after the test.

**Implemented application-level checks (P1.1d):**

- Organisation creation requires an authenticated, email-verified user and CSRF validation; the user becomes an active `owner`. Listing joins `organisations` and `organisation_memberships` scoped to the authenticated user and returns only active organisations with active memberships.
- Organisation-context middleware resolves the client-selected `X-Organisation-ID` on every request with a parameterised database query for an active membership in an active organisation; it does not trust client-supplied role/status/membership values and returns one generic denial for unknown, other-user, suspended-membership and inactive-organisation cases. Validated user/organisation/membership IDs and role are attached to the request context only (never persisted in the session).
- These are **application-level membership checks**. They are not equivalent to database-enforced tenant isolation: they protect only the endpoints that run that middleware/query, and no RLS or scoped repository enforces the boundary for arbitrary SQL.

**Not implemented (so tenant isolation is not complete):**

- No tenant-owned business tables exist yet (connections, credentials, workflows, triggers, executions, etc.).
- No tenant-scoped repositories, query guards or reusable domain authorisation layer exist; future tables and services must adopt the composite-FK pattern and always scope queries by the validated organisation context.
- Row Level Security is **not enabled** (see below). Application code could still read arbitrary rows with a direct connection until RLS/repositories/permissions exist; do not treat the schema or current application-level checks as full multi-tenant isolation.

### 7.9 Row Level Security decision

RLS is **not enabled** in migrations `000002` or `000003`.

**Why not now:**

- P1.1c sessions remain global-user sessions. P1.1d establishes organisation context per request in Go middleware from `X-Organisation-ID` and an active-membership lookup, but that context is not a PostgreSQL transaction/session setting and no queries are automatically scoped.
- There are no least-privilege application/worker database roles; the owner role bypasses RLS unless `FORCE ROW LEVEL SECURITY` is used, so enabling policies now would provide little real protection while adding complexity to migrations and tests.
- No tenant-owned business tables with organisation-scoped data exist yet.

**Expected future direction (planned, not implemented):**

- Introduce separate migration, application and worker roles with least privilege (application/worker without `BYPASSRLS`).
- Introduce the organisation/membership context in authentication and set it per transaction (for example a transaction-local setting such as `app.current_organisation_id` set with `SET LOCAL`).
- Add `USING` and `WITH CHECK` policies on tenant-owned tables; evaluate `FORCE ROW LEVEL SECURITY` for table owners; ensure trigger functions and background jobs operate correctly under policy.
- Keep application-level organisation scoping and composite foreign keys as defence in depth; RLS is an additional safety net, not a replacement for authorisation or scoped repositories.
- Add cross-tenant isolation tests for every tenant-owned resource before claiming tenant isolation is complete.

### 7.10 Delete behaviour

| Operation | Behaviour | Notes |
| --- | --- | --- |
| Delete a membership (non-owner or when another active owner remains) | Allowed | Does not affect the global user or other organisations. |
| Delete the sole active owner membership | Rejected (`check_violation`, SQLSTATE `23514`) | Ownership invariant via deferred trigger. Transfer ownership or delete the organisation with its memberships in the same transaction first. |
| Delete a user with sessions or verification tokens | Rejected (FK `RESTRICT`, SQLSTATE `23001`) | Deleting a global user requires first deleting its `user_sessions` and `email_verification_tokens` rows; auth records never cascade silently. |
| Delete a user with memberships | Rejected (FK `RESTRICT`, SQLSTATE `23001`) | Global user deletion never cascades into memberships or organisation data. Remove memberships (respecting owner invariant) before deleting the user. |
| Delete a user after removing all auth records and memberships | Allowed | Remaining organisations must still satisfy the active-owner invariant. |
| Delete an organisation with memberships | Rejected (FK `RESTRICT`, SQLSTATE `23001`) | Delete all memberships and the organisation in the same transaction (deleting the last owner membership alone is rejected). Future tenant-owned child rows must also be handled explicitly. |
| Delete an organisation together with all its memberships in one transaction | Allowed | Global user accounts remain; deferred owner trigger sees the organisation is gone. Integration test verifies this. |
| Delete a user after removing all memberships | Allowed | Remaining organisations must still satisfy the active-owner invariant. |

No foreign key uses `ON DELETE CASCADE` or `SET NULL`. The deliberate decision is to prevent deleting a global user from cascading into organisation data, auth records or an organisation's memberships silently; future tenant-owned tables must also choose explicit delete/archive behaviour and document it.

### 7.11 Integrity guarantees vs known limitations

**Guaranteed by PostgreSQL constraints/triggers (verified by integration tests):**

- Required fields, non-blank display/organisation names, canonical slug format and unique slugs.
- Case-insensitive email uniqueness while preserving stored case; email shape/length and no surrounding whitespace.
- Allowed values for user status, organisation status, membership role and membership status.
- Membership references existing user and organisation; unique membership per `(organisation_id, user_id)`; composite unique anchor `(organisation_id, id)`.
- UUIDv7 primary key generation for all five tables.
- Timestamp ordering checks (`email_verified_at >= created_at`, `updated_at >= created_at`, session/verification expiry and usage timestamps) and `pending_verification` requiring `email_verified_at IS NULL`.
- At least one active owner per organisation at commit (including concurrent last-owner demotion serialisation).
- Restrictive foreign keys with no cascading deletes; composite foreign key rejects cross-organisation references (verified with a probe table).
- Auth tables: 32-byte hash length checks for session/CSRF/verification hashes, unique token hashes, at most one unconsumed verification token per user, session expiry/revocation/last-used ordering checks, and verification-token expiry/consumption checks.
- Auth service semantics verified by integration tests: Argon2id hashes stored and verifiable; pending accounts inactive; single-use atomic verification under concurrency; reissue invalidation; session hashes stored, expiry/revocation/status enforced; throttled `last_used_at`; CSRF session binding; concurrent revocation.
- Organisation service semantics verified by integration tests: atomic creation with initial active owner; rollback leaves no orphan organisation when membership insertion fails; duplicate and concurrent canonical slug collisions yield one organisation and `ErrSlugTaken` for losers; UUIDv7 IDs; listing excludes inactive organisations, suspended/invited memberships and other users' organisations and returns deterministic order; context resolution rejects missing/malformed IDs with validation errors and unknown/other-user/suspended-membership/inactive-organisation cases with one `ErrAccessDenied`; roles resolve per selected organisation and the role helper behaves accordingly.
- Rollback of `000003` then `000002` removes only their own objects and preserves the baseline version; reapply succeeds. P1.1d added no migration; the latest version remains 3.

**Known limitations / deferred to later checkpoints:**

- No production email delivery provider (development file outbox only; `UnavailableSender` causes registration `503`). No verification-resend HTTP endpoint, password reset, refresh tokens, OAuth, invitations, membership/role modification, ownership transfer, organisation deletion/switching APIs or full permission engine. Rate limits are in-process only.
- Sessions are global-user sessions; organisation context is resolved per request in application middleware from `X-Organisation-ID` and is not stored in sessions. There are no tenant-scoped repositories or RLS enforcement, so current membership checks are application-level only and do not constitute complete tenant isolation.
- Database constraints are authoritative for storage; Go validation duplicates some rules for client errors (email shape/case-insensitive uniqueness, password length, pending/verified status). Future Go constants (roles/statuses) should be kept aligned with and tested against SQL checks.
- Token expiry/revocation is evaluated by the application (`expires_at > now()`, `revoked_at IS NULL`); expired/revoked rows are retained for audit/history and are not automatically purged. No cleanup job exists.
- Verification token rows are retained after consumption; reissuing deletes only unconsumed rows. Changing the policy would require updating the service and tests together.
- `updated_at` is not auto-updated; future writes must set it.
- Status/role transitions are not audited or history-tracked; no audit table, soft delete or archival.
- No RLS policies, least-privilege roles or tenant-scoped repositories; tenant isolation is **not complete** beyond the constraints/anchor above.
- Ownership invariant has the trigger/privilege/`TRUNCATE` limitations listed in [7.7](#77-ownership-invariant); it does not check user account status.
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

Unit tests cover environment parsing, defaults and overrides, invalid/missing configuration, credential redaction, pool configuration, pool failure handling without a database, migrator validation and CLI argument parsing, Argon2id hashing/verification and parameter decoding, token generation/hashing, auth input validation, auth configuration, rate limiting, email outbox behaviour and HTTP auth handlers/middleware/cookies/CSRF/error mapping. Integration tests are excluded by default via the `integration` build tag.

Race-enabled unit tests and integration-tagged vet:

```sh
go test -race -count=1 ./...
go vet -tags integration ./...
```

### Integration tests

Integration tests live in `internal/platform/database/database_integration_test.go`, `schema_integration_test.go` and `auth_integration_test.go` and are opt-in. They require a disposable PostgreSQL 18 database whose name ends in `_test`:

```sh
psql "postgres://setu:replace-with-local-password@localhost:5432/setu?sslmode=disable" -c "CREATE DATABASE setu_test;"

SETU_TEST_DATABASE_URL='postgres://setu:replace-with-local-password@localhost:5432/setu_test?sslmode=disable' \
  go test -tags=integration -count=1 ./...
```

Safety properties:

- If `SETU_TEST_DATABASE_URL` is unset, integration tests skip; they never read `SETU_DATABASE_URL`.
- If the URL's database name does not end in `_test`, the tests fail immediately without connecting.
- Tests reset and drop only the objects created by the tests (all five migrated tables, their indexes/constraints/triggers/function, `schema_migrations` and temporary probe tables `setu_migration_probe`, `setu_rollback_canary`, `setu_tenant_probe`). They do not drop unrelated objects. Do not run integration packages in parallel against the same test database because each test resets the schema.
- Use only disposable local test databases and throwaway credentials. Never point `SETU_TEST_DATABASE_URL` at a shared, staging or production database.

Coverage:

- **Pool and migrations:** pool construction/settings/ping/close, failure on missing database without password leakage, migration discovery/execution/rollback using the real `migrations/` directory and a temporary probe migration.
- **Schema catalog (`000002` and `000003`):** migrations apply at version 3; all five tables, required columns, primary/unique/check/foreign-key constraints, restrictive delete actions, indexes (including the `lower(email)` unique index, partial active-owners index, auth token indexes/partial unique unconsumed index), trigger function and deferred triggers exist. Rolling back `000003` removes only its two tables at version 2; rolling back `000002` leaves `schema_migrations` at version 1 and reapplying restores all objects.
- **User integrity:** duplicate email rejected (exact and case variations), email case preserved, email shape/length/whitespace checks, display name/password hash/status/timestamp/verification-state checks, UUIDv7 IDs.
- **Organisation integrity:** duplicate slug rejected, slug format checks, non-unique names, status/timestamp checks, organisation without an active owner rejected at commit.
- **Membership integrity:** duplicate membership rejected, nonexistent user/organisation rejected, invalid role/status rejected, required explicit role/status rejected, timestamp check, rejection of demoting/suspending/deleting the last active owner.
- **Delete behaviour:** membership deletion, restrictive user and organisation deletion (SQLSTATE `23001`), deleting a user after memberships are removed, and deleting an organisation with all memberships in one transaction while preserving the global user.
- **Multi-organisation:** one user in multiple organisations, multiple users in one organisation, different roles per organisation, same role across organisations, membership updates/removals isolated per organisation.
- **Ownership invariant:** invited/suspended owners and active non-owners do not count; ownership transfer succeeds; concurrent last-owner demotion lets exactly one transaction commit and leaves one active owner.
- **Tenant composite FK:** a temporary representative tenant-owned table using `(organisation_id, membership_id) REFERENCES organisation_memberships (organisation_id, id)` accepts same-organisation references and rejects cross-organisation references (SQLSTATE `23503`) and referenced membership deletion (RESTRICT, SQLSTATE `23001`).
- **Auth schema constraints (`000003`):** 32-byte hash length checks, unique session/verification token hashes, session expiry/revocation checks, verification-token expiry/consumption checks, restrictive user foreign keys (including rejecting user deletion while sessions/tokens exist), and at most one unconsumed verification token per user (partial unique index, including concurrent-like duplicate attempts).
- **Registration:** trim/case preservation, Argon2id hash storage/verification, pending-verification state, single hashed unconsumed verification token, no sessions or organisations created, case-insensitive duplicate registration is silent/no-op, validation failures create nothing, unavailable email sender creates nothing.
- **Email verification lifecycle:** valid token activates once and is marked consumed; reuse/unknown/empty tokens rejected; invalid attempts do not consume valid tokens; expired tokens rejected without activation/consumption; internal reissue invalidates prior unconsumed tokens and enforces one unconsumed token; active accounts cannot be reissued; concurrent verification succeeds exactly once (race-enabled integration run).
- **Login and sessions:** validation vs credential errors; unknown user/wrong password share `ErrInvalidCredentials`; pending/suspended/disabled rejected only after valid password; each login creates distinct raw tokens and stores only SHA-256 hashes of session and CSRF tokens; `Authenticate` resolves minimal identity, rejects tampered/missing/expired/revoked sessions and suspended/disabled users; `last_used_at` writes throttle to 5 minutes; CSRF pair/session binding validation; logout revokes one session and preserves others; `RevokeAllSessions` revokes remaining sessions and tests concurrent revoke/authenticate/logout behaviour.
- **End-to-end HTTP auth flow:** runs the real service through `httpserver` handlers and asserts register/duplicate/verify/login/`/me`/logout statuses and bodies, cookie attributes (`HttpOnly`, `Secure`, `SameSite=Lax`, CSRF cookie readable), absence of tokens in JSON, `Cache-Control: no-store`, CSRF-protected logout, cleared cookies, rejected expired cookies and suspended accounts, and that captured logs contain no passwords or raw session/CSRF/verification tokens.

Drop the test database when finished (or remove the local Compose volume with `docker compose down -v`):

```sh
psql "postgres://setu:replace-with-local-password@localhost:5432/setu?sslmode=disable" -c "DROP DATABASE setu_test;"
```

---

## 9. Troubleshooting

| Symptom | Likely cause and fix |
| --- | --- |
| `SETU_DATABASE_URL is required` | Export the variable in the current shell; Go binaries do not load `.env`. |
| `docker compose` error about `POSTGRES_PASSWORD` | Copy `.env.example` to `.env` and set a local-only password. |
| `SETU_DATABASE_URL: ... URL scheme must be postgres or postgresql` | Use a `postgres://` or `postgresql://` URL including host and database name. |
| `ping database: ... connection refused` | PostgreSQL is not running or the port is wrong. Check `docker compose ps`, wait for `healthy`, and verify the port in `SETU_DATABASE_URL`. With Colima, run `colima start`. |
| `password authentication failed` | Password in `SETU_DATABASE_URL` does not match the role. Changing `POSTGRES_PASSWORD` after the volume was initialised has no effect on the existing role; reset disposable data with `docker compose down -v` or alter the role. |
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
| `SETU_TEST_DATABASE_URL must target a database whose name ends in _test` | The safety guard rejected the database name. Create and use a dedicated `*_test` database. |
| API exits with `load database config: SETU_DATABASE_URL is required` | Export `SETU_DATABASE_URL`; `cmd/api` now requires PostgreSQL at startup (Go binaries do not load `.env`). |
| `POST /api/v1/auth/register` returns `503 email delivery unavailable` | No email sender is configured. In local development set `SETU_AUTH_DEV_EMAIL_DIR` and `SETU_ENV=development`; production has no email provider yet. |
| register/login returns `503 authentication temporarily unavailable` | The bounded Argon2id concurrency cap (4) is busy; retry shortly. |
| login/register/verify returns `429` | In-process fixed-window rate limit hit; wait for `Retry-After` seconds. Restarting clears counters (single-process only). |
| `POST /api/v1/auth/register` returns `202` but no user is created | The email already exists (case-insensitive); duplicates are intentionally silent and do not issue a new token or email. |
| `401` on `/me` with a valid-looking cookie | Session may be expired or revoked, or the user may be suspended/disabled; sessions are also invalidated logically when user status is not `active` or email is unverified. |

---

## 10. Related

- [README.md](../README.md) — project overview, development setup, environment variables and auth endpoint references.
- [ARCHITECTURE.md](ARCHITECTURE.md) — implemented authentication/session design, target architecture, multi-tenancy, ownership invariant, RLS direction and planned schema.
- [PRODUCT.md](PRODUCT.md) — product brief and discovery hypotheses.
