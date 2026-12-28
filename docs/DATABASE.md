# Setu — PostgreSQL Foundation & Core Schema

**Status:** The PostgreSQL connection-pool foundation, versioned migration tooling, local development container and the core identity/organisation schema are implemented. Migration `000002_identity_and_organisations` creates `users`, `organisations` and `organisation_memberships` with database constraints, indexes, restrictive foreign keys and an active-owner invariant trigger. The API process does **not** connect to PostgreSQL yet and starts without any database configuration. Authentication, sessions, Row Level Security policies and tenant-scoped repositories do **not** exist; multi-tenancy is a schema foundation, not complete enforcement.

This document covers local setup, configuration, pool usage, migrations, the core schema, tests and troubleshooting. For product and system design see [ARCHITECTURE.md](ARCHITECTURE.md); for general development setup see [../README.md](../README.md).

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
- Local PostgreSQL 18 container with a named volume (`compose.yaml`) and placeholder variables (`.env.example`).
- Unit tests and opt-in integration tests against a disposable `_test` database, including schema, constraint, ownership and composite tenant-key tests.

### Not implemented

- Database wiring in `cmd/api` (the API does not import `internal/platform/database` or read database variables).
- Authentication, sessions, password hashing, email verification delivery, OAuth, invitations or organisation/role management APIs. `users.password_hash` is reserved for P1.1c and is nullable.
- Repositories, domain services, RBAC/permission engine or organisation switching.
- Tenant-owned business tables (connections, credentials, workflows, triggers, executions, outbox, audit) and Row Level Security policies.
- Production database operations, backups, least-privilege database roles, deployment migration orchestration, CI or telemetry.

---

## 2. Components

| Path | Responsibility |
| --- | --- |
| `internal/platform/database/config.go` | `LoadConfig`, `Config.Validate`, `Config.Redact`. Parses `SETU_DATABASE_*` variables and rejects invalid URLs or pool settings. |
| `internal/platform/database/database.go` | `New(ctx, cfg)` builds a `*pgxpool.Pool`, applies pool settings, pings the database and returns it. `poolConfig` is shared with tests. |
| `internal/platform/database/migrate.go` | `NewMigrator(cfg, dir)` wires golang-migrate with the `pgx5` database driver and `file://` source. |
| `cmd/migrate/main.go` | Explicit migration CLI: `up`, `down`, `version`, `force`. |
| `migrations/` | Versioned `.up.sql` / `.down.sql` files. |
| `compose.yaml` | Local PostgreSQL 18 container for development only. |
| `.env.example` | Placeholder local credentials and connection URL. Copy to `.env` (ignored by Git). |
| `internal/platform/database/database_integration_test.go` | Opt-in pool, connectivity and migration-discovery integration tests. |
| `internal/platform/database/schema_integration_test.go` | Opt-in migration, catalog, constraint, ownership, multi-organisation and composite-FK integration tests. |

The migration CLI is separate from the API binary. `cmd/api` does not import `internal/platform/database`, so its dependency footprint and startup behaviour are unchanged.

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

---

## 5. Pool usage (future API/worker code)

The pool constructor is ready for future use but is not called by `cmd/api` today. The intended lifecycle is: load config once at startup, construct the pool with a bounded context, keep it for the process lifetime, and close it during graceful shutdown.

```go
package main

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/setu/internal/platform/database"
)

func openDatabase(ctx context.Context) (*pgxpool.Pool, error) {
	cfg, err := database.LoadConfig()
	if err != nil {
		return nil, fmt.Errorf("load database config: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	pool, err := database.New(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect database: %w", err)
	}
	return pool, nil
}

// In a long-lived process:
//   pool, err := openDatabase(ctx)
//   ...
//   defer pool.Close() // or close during orderly shutdown
```

`database.New` validates the configuration, creates the `pgxpool`, applies `MaxConns`, `MinConns` and `MaxConnLifetime`, pings to verify connectivity, and closes the pool before returning an error if anything fails. The caller owns the pool and must call `Close()` once. Pools are safe for concurrent use.

---

## 6. Migrations

Migrations are plain SQL files in `migrations/`:

```text
migrations/
├── 000001_baseline.up.sql
├── 000001_baseline.down.sql
├── 000002_identity_and_organisations.up.sql
└── 000002_identity_and_organisations.down.sql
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

With both migrations applied the version is `2`. Rolling back `000002` with `down 1` returns to version `1` and removes only the tables, indexes, triggers and function introduced by `000002`; `schema_migrations` and the baseline version remain. Reapplying with `up` succeeds.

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

### Down migrations and data loss

`down` runs the matching `.down.sql` files. On a database with real data this can destroy data; use it deliberately and never point `SETU_DATABASE_URL` at a shared or production database when rolling back. `down 2` with only one migration applied rolls back that migration and then reports `limit 1 short` (golang-migrate behaviour).

---

## 7. Schema

The core schema is created by migration `000002_identity_and_organisations` and requires PostgreSQL 18+ (`uuidv7()`).

### 7.1 Relationships overview

```text
users (global identity) 1 ───< organisation_memberships >─── 1 organisations (tenant)
                                      │
                                      └── UNIQUE (organisation_id, user_id)
                                          UNIQUE (organisation_id, id)  ← tenant composite anchor

future tenant-owned tables:
  organisation_id uuid NOT NULL REFERENCES organisations (id)
  + composite FK (organisation_id, <parent_id>) REFERENCES <parent> (organisation_id, id)
```

- A user is a **global identity** and is not tied to a single organisation; there is no `organisation_id` column on `users`.
- An organisation can have many users; a user can belong to many organisations.
- Role and status are stored on `organisation_memberships`, so the same user can be `owner` of one organisation and `admin` or `member` in another.
- A user can have at most one membership per organisation.
- The schema stores roles/statuses but implements no authentication, session, invitation, permission or RBAC logic.

### 7.2 Allowed values

| Table.column | Allowed values | Default | Notes |
| --- | --- | --- | --- |
| `users.status` | `pending_verification`, `active`, `suspended`, `disabled` | `pending_verification` | While `pending_verification`, `email_verified_at` must be `NULL`. |
| `organisations.status` | `active`, `suspended`, `disabled` | `active` | Organisation status is not checked by the owner trigger. |
| `organisation_memberships.role` | `owner`, `admin`, `member` | None | Must be supplied explicitly. No functional permissions are derived yet. |
| `organisation_memberships.status` | `active`, `invited`, `suspended` | None | Must be supplied explicitly. Only `active` owners satisfy the ownership invariant. |

Transitions between allowed values are not restricted by the database beyond the active-owner invariant, timestamp checks and `pending_verification`/`email_verified_at` rule. Invitation tokens, email delivery and password hashing are not implemented.

### 7.3 Tables

#### `users` — global identity

| Column | Type | Null / default | Rules |
| --- | --- | --- | --- |
| `id` | `uuid` | `NOT NULL`, default `uuidv7()` | Primary key. UUID version 7. |
| `email` | `text` | `NOT NULL` | `users_email_check`: no leading/trailing whitespace (`email = btrim(email)`), at most 254 characters, shape `local@domain` via `^[^[:space:]@]+@[^[:space:]@]+$`. Stored **as supplied** (case preserved). |
| `display_name` | `text` | `NOT NULL` | `users_display_name_check`: `btrim(display_name) <> ''`. Not unique. |
| `password_hash` | `text` | Nullable | `users_password_hash_check`: `NULL` or non-empty. Stores only a future password hash; authentication is not implemented and plaintext passwords must never be stored. |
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

### 7.4 Email normalisation and uniqueness

- **Storage:** the database does not lowercase, trim or otherwise rewrite `email`. The value is stored exactly as supplied (case preserved), and the check constraint rejects leading/trailing whitespace and malformed or over-long values.
- **Uniqueness:** a unique index on `lower(email)` makes uniqueness case-insensitive: `Alice@Example.com`, `alice@example.com` and `ALICE@EXAMPLE.COM` collide. This is based on the database collation.
- **Future application layer:** registration/profile APIs (not implemented) should trim input and validate before inserting, and must not silently rewrite a user-visible email without documenting it. No provider-specific canonicalisation (for example dot-stripping or plus-tag removal) is attempted, and email ownership is not verified until verification delivery exists in a later checkpoint.
- If a future application decides to canonicalise stored emails, change the storage rule deliberately in a migration/documentation update rather than relying on implicit rewriting.

### 7.5 Organisation slug strategy

- **Canonical form:** lowercase ASCII letters and digits only, hyphen-separated, 3–63 characters, no leading/trailing hyphen and no repeated hyphens (`^[a-z0-9]+(-[a-z0-9]+)*$`).
- **Normalisation:** the database does not silently rewrite slugs. It rejects non-canonical input via `organisations_slug_format_check`. Future application/API code (not implemented) should derive or normalise slugs before insert (trim, lowercase, map spaces/separators to single hyphens, trim hyphens) and surface validation errors; it must show the resulting canonical slug to the user.
- **Uniqueness:** `organisations_slug_key` is an exact unique constraint because valid slugs are already lowercase/canonical.
- **Names:** organisation names are display values and are not unique; slug collisions are resolved by the application (for example with a suffix), not by suffixing automatically in the database.
- **Reserved slugs:** no blocked/reserved-word list (for example `admin`, `api`, `www`) is enforced yet; add it when routing/slug resolution is implemented.

### 7.6 UUID strategy

- All three tables use `id uuid PRIMARY KEY DEFAULT uuidv7()`.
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
- Ownership transfer/cleanup operations must still be orchestrated transactionally by future application services. The raw PostgreSQL error (`check_violation`, SQLSTATE `23514`) is not yet mapped to a domain error/API response.
- Organisation deletion requires deleting its memberships and the organisation in the same transaction; future tenant-owned rows referencing the organisation/memberships must be removed or archived first because foreign keys use `RESTRICT`.

### 7.8 Tenant isolation and composite constraints

**Implemented at the schema level:**

- Global identity (`users`) is separate from organisation-scoped access (`organisation_memberships`); one user can hold different roles in different organisations without duplicate accounts.
- Membership ownership is explicit via `organisation_id`; `UNIQUE (organisation_id, user_id)` prevents duplicate membership in one organisation.
- Future tenant-owned tables are expected to include `organisation_id uuid NOT NULL REFERENCES organisations (id)` and reference org-owned parent rows using composite foreign keys against parent `UNIQUE (organisation_id, id)` anchors. `organisation_memberships` provides the first anchor: `UNIQUE (organisation_id, id)`.
- Integration tests create a temporary representative tenant-owned probe table with `FOREIGN KEY (organisation_id, membership_id) REFERENCES organisation_memberships (organisation_id, id)` and verify that PostgreSQL rejects cross-organisation pairs (for example org A paired with a membership from org B), even though each ID exists individually. The probe table is dropped after the test.

**Not implemented (so tenant isolation is not complete):**

- No tenant-owned business tables exist yet (connections, credentials, workflows, triggers, executions, etc.).
- No tenant-scoped repositories, query guards or authorisation middleware exist; future tables and services must adopt the composite-FK pattern and always scope queries by the authenticated organisation context.
- Row Level Security is **not enabled** (see below). Application code could still read arbitrary rows with a direct connection until RLS/repositories/permissions exist; do not treat the schema as full multi-tenant isolation.

### 7.9 Row Level Security decision

RLS is **not enabled** in migration `000002`.

**Why not now:**

- There is no authentication or session context to derive the current organisation. Policies would need a session setting that nothing sets yet, or would effectively hard-code an auth model before P1.1c is designed.
- There are no least-privilege application/worker database roles; the owner role bypasses RLS unless `FORCE ROW LEVEL SECURITY` is used, so enabling policies now would provide little real protection while adding complexity to migrations and tests.
- No tenant-owned business tables with organisation-scoped data exist yet.

**Expected future direction (planned, not implemented):**

- Revisit alongside authentication/session management (P1.1c). Introduce separate migration, application and worker roles with least privilege (application/worker without `BYPASSRLS`).
- Set the organisation context per transaction (for example a transaction-local setting such as `app.current_organisation_id` set with `SET LOCAL`) from the authenticated membership.
- Add `USING` and `WITH CHECK` policies on tenant-owned tables; evaluate `FORCE ROW LEVEL SECURITY` for table owners; ensure trigger functions and background jobs operate correctly under policy.
- Keep application-level organisation scoping and composite foreign keys as defence in depth; RLS is an additional safety net, not a replacement for authorisation or scoped repositories.
- Add cross-tenant isolation tests for every tenant-owned resource before claiming tenant isolation is complete.

### 7.10 Delete behaviour

| Operation | Behaviour | Notes |
| --- | --- | --- |
| Delete a membership (non-owner or when another active owner remains) | Allowed | Does not affect the global user or other organisations. |
| Delete the sole active owner membership | Rejected (`check_violation`, SQLSTATE `23514`) | Ownership invariant via deferred trigger. Transfer ownership or delete the organisation with its memberships in the same transaction first. |
| Delete a user with memberships | Rejected (FK `RESTRICT`, SQLSTATE `23001`) | Global user deletion never cascades into memberships or organisation data. Remove memberships (respecting owner invariant) before deleting the user. |
| Delete an organisation with memberships | Rejected (FK `RESTRICT`, SQLSTATE `23001`) | Delete all memberships and the organisation in the same transaction (deleting the last owner membership alone is rejected). Future tenant-owned child rows must also be handled explicitly. |
| Delete an organisation together with all its memberships in one transaction | Allowed | Global user accounts remain; deferred owner trigger sees the organisation is gone. Integration test verifies this. |
| Delete a user after removing all memberships | Allowed | Remaining organisations must still satisfy the active-owner invariant. |

No foreign key uses `ON DELETE CASCADE` or `SET NULL`. The deliberate decision is to prevent deleting a global user from cascading into organisation data or deleting an organisation's memberships silently; future tenant-owned tables must also choose explicit delete/archive behaviour and document it.

### 7.11 Integrity guarantees vs known limitations

**Guaranteed by PostgreSQL constraints/triggers (verified by integration tests):**

- Required fields, non-blank display/organisation names, canonical slug format and unique slugs.
- Case-insensitive email uniqueness while preserving stored case; email shape/length and no surrounding whitespace.
- Allowed values for user status, organisation status, membership role and membership status.
- Membership references existing user and organisation; unique membership per `(organisation_id, user_id)`; composite unique anchor `(organisation_id, id)`.
- UUIDv7 primary key generation for all three tables.
- Timestamp ordering checks (`email_verified_at >= created_at`, `updated_at >= created_at`) and `pending_verification` requiring `email_verified_at IS NULL`.
- At least one active owner per organisation at commit (including concurrent last-owner demotion serialisation).
- Restrictive foreign keys with no cascading deletes; composite foreign key rejects cross-organisation references (verified with a probe table).
- Rollback of `000002` removes only its own objects and leaves the baseline version intact; reapply succeeds.

**Known limitations / deferred to later checkpoints:**

- No authentication, password hashing, sessions, refresh tokens, email verification delivery, OAuth, invitations, organisation creation/switch APIs or permission engine. `password_hash` is unpopulated by this checkpoint.
- No Go domain types, repositories, services, validation or error mapping; database constraints are authoritative. Future Go constants (roles/statuses) should be kept aligned with and tested against these SQL checks rather than duplicating validation silently.
- `updated_at` is not auto-updated; future writes must set it.
- Status/role transitions are not audited or history-tracked; no audit table, soft delete or archival.
- No RLS policies, least-privilege roles or tenant-scoped repositories; tenant isolation is **not complete** beyond the constraints/anchor above.
- Ownership invariant has the trigger/privilege/`TRUNCATE` limitations listed in [7.7](#77-ownership-invariant); it does not check user account status.
- Organisation deletion/membership cleanup is intentionally transactionally explicit; no cascading deletes by design.
- PostgreSQL 18+ is required for `uuidv7()`; no compatibility fallback for older versions.
- No production operations: backups/PITR, encryption at rest, TLS requirements, monitoring, CI or deployment automation. Local Compose credentials are development-only.
- Email canonicalisation is limited to case-insensitive uniqueness/shape checks; slug reserved words are not blocked yet.

---

## 8. Tests

### Unit tests

```sh
go test ./...
```

Unit tests cover environment parsing, defaults and overrides, invalid/missing configuration, credential redaction, pool configuration, pool failure handling without a database, migrator validation and CLI argument parsing. Integration tests are excluded by default via the `integration` build tag.

### Integration tests

Integration tests live in `internal/platform/database/database_integration_test.go` and `internal/platform/database/schema_integration_test.go` and are opt-in. They require a disposable PostgreSQL 18 database whose name ends in `_test`:

```sh
psql "postgres://setu:replace-with-local-password@localhost:5432/setu?sslmode=disable" -c "CREATE DATABASE setu_test;"

SETU_TEST_DATABASE_URL='postgres://setu:replace-with-local-password@localhost:5432/setu_test?sslmode=disable' \
  go test -tags=integration -count=1 ./...
```

Safety properties:

- If `SETU_TEST_DATABASE_URL` is unset, integration tests skip; they never read `SETU_DATABASE_URL`.
- If the URL's database name does not end in `_test`, the tests fail immediately without connecting.
- Tests reset and drop only the objects created by the tests (the three core tables, their indexes/triggers/function, `schema_migrations` and temporary probe tables `setu_migration_probe`, `setu_rollback_canary`, `setu_tenant_probe`). They do not drop unrelated objects.
- Use only disposable local test databases and throwaway credentials. Never point `SETU_TEST_DATABASE_URL` at a shared, staging or production database.

Coverage:

- **Pool and migrations:** pool construction/settings/ping/close, failure on missing database without password leakage, migration discovery/execution/rollback using the real `migrations/` directory and a temporary probe migration.
- **Schema catalog (`000002`):** migration applies at version 2; all three tables, required columns, primary/unique/check/foreign-key constraints, restrictive delete action, indexes (including the `lower(email)` unique index and partial active-owners index), trigger function and deferred triggers exist. Rolling back `000002` removes those objects, leaves `schema_migrations` at version 1, and reapplying restores them; full rollback/reapply also succeeds.
- **User integrity:** duplicate email rejected (exact and case variations), email case preserved, email shape/length/whitespace checks, display name/password hash/status/timestamp/verification-state checks, UUIDv7 IDs.
- **Organisation integrity:** duplicate slug rejected, slug format checks, non-unique names, status/timestamp checks, organisation without an active owner rejected at commit.
- **Membership integrity:** duplicate membership rejected, nonexistent user/organisation rejected, invalid role/status rejected, required explicit role/status rejected, timestamp check, rejection of demoting/suspending/deleting the last active owner.
- **Delete behaviour:** membership deletion, restrictive user and organisation deletion (SQLSTATE `23001`), deleting a user after memberships are removed, and deleting an organisation with all memberships in one transaction while preserving the global user.
- **Multi-organisation:** one user in multiple organisations, multiple users in one organisation, different roles per organisation, same role across organisations, membership updates/removals isolated per organisation.
- **Ownership invariant:** invited/suspended owners and active non-owners do not count; ownership transfer succeeds; concurrent last-owner demotion lets exactly one transaction commit and leaves one active owner.
- **Tenant composite FK:** a temporary representative tenant-owned table using `(organisation_id, membership_id) REFERENCES organisation_memberships (organisation_id, id)` accepts same-organisation references and rejects cross-organisation references (SQLSTATE `23503`) and referenced membership deletion (RESTRICT, SQLSTATE `23001`).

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
| `violates RESTRICT setting of foreign key constraint ...` (SQLSTATE `23001`) | Deleting a user or organisation that still has memberships. Remove memberships first (for an organisation, delete memberships and the organisation in the same transaction); do not expect cascading deletes. |
| `violates foreign key constraint ...` on membership insert/tenant reference (SQLSTATE `23503`) | Referenced user/organisation does not exist, or a composite `(organisation_id, parent_id)` pair belongs to another organisation. Use IDs from the same organisation. |
| `violates unique constraint "organisation_memberships_organisation_id_user_id_key"` | The user is already a member of that organisation (including any role/status). Update the existing membership instead of inserting a duplicate. |
| `violates unique constraint "users_email_lower_key"` | Another account already uses that email ignoring case. |
| `violates unique constraint "organisations_slug_key"` | Slug already taken; choose another canonical lowercase slug. |
| `Dirty database version N. Fix and force version.` | A migration failed partway. Fix the database/cause, then `go run ./cmd/migrate force <last-good-version>` (use `-1` to clear if nothing was applied). |
| `migrate down: ... limit N short` | Requested rollback of more migrations than are applied. |
| Integration tests show as skipped | Run with `-tags=integration` and set `SETU_TEST_DATABASE_URL`; the package summary looks the same as passing when all tests skip, so add `-v` to confirm. |
| `SETU_TEST_DATABASE_URL must target a database whose name ends in _test` | The safety guard rejected the database name. Create and use a dedicated `*_test` database. |

---

## 10. Related

- [README.md](../README.md) — project overview and development setup.
- [ARCHITECTURE.md](ARCHITECTURE.md) — target architecture, multi-tenancy, ownership invariant, RLS direction and planned schema.
- [PRODUCT.md](PRODUCT.md) — product brief and discovery hypotheses.
