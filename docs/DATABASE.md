# Setu — PostgreSQL Foundation

**Status:** The PostgreSQL connection-pool foundation, versioned migration tooling and local development container are implemented. The API process does **not** connect to PostgreSQL yet and starts without any database configuration. No application tables, authentication or multi-tenancy exist.

This document covers local setup, configuration, pool usage, migrations, tests and troubleshooting. For product and system design see [ARCHITECTURE.md](ARCHITECTURE.md); for general development setup see [../README.md](../README.md).

---

## 1. Scope

### Implemented

- Environment-driven database configuration with validation and defaults (`internal/platform/database`).
- `pgxpool` construction with ping-on-connect, clean failure handling and pool closure.
- Credential redaction in configuration and migration error messages.
- Explicit versioned SQL migrations (`migrations/`) applied with `golang-migrate` v4 through `cmd/migrate`.
- Baseline migration `000001_baseline` that intentionally creates no schema objects.
- Local PostgreSQL 18 container with a named volume (`compose.yaml`) and placeholder variables (`.env.example`).
- Unit tests and opt-in integration tests against a disposable `_test` database.

### Not implemented

- Database wiring in `cmd/api` (the API does not import `internal/platform/database` or read database variables).
- Application schema: organisations, users, memberships, credentials, workflows, executions, outbox or audit tables.
- Authentication, authorisation, tenant isolation, row-level security or repositories.
- Production database operations, backups, migrations orchestration in deployments, or telemetry.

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

A local PostgreSQL 18 server works too; create a development role and database and point `SETU_DATABASE_URL` at them. Do not reuse credentials from any other application or environment.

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
└── 000001_baseline.down.sql
```

- File names use `<sequence>_<description>.up.sql` and `.down.sql`.
- golang-migrate applies migrations in version order and records the version (and dirty flag) in the `schema_migrations` table in the target database.
- Migrations are **explicit** and never run on API startup or automatically from any process.
- Every `.up.sql` needs a working `.down.sql`.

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

### Why the baseline creates no tables

`000001_baseline` intentionally defines no schema objects. Identity, organisation and tenancy design is not settled yet, and creating premature business tables (users, organisations, memberships, credentials, workflows) would lock in decisions outside this checkpoint. The baseline still exercises migration discovery, ordering, up/down execution and version tracking end to end. Application tables arrive in later migrations with their own up/down files.

### Down migrations and data loss

`down` runs the matching `.down.sql` files. On a database with real data this can destroy data; use it deliberately and never point `SETU_DATABASE_URL` at a shared or production database when rolling back.

---

## 7. Tests

### Unit tests

```sh
go test ./...
```

Unit tests cover environment parsing, defaults and overrides, invalid/missing configuration, credential redaction, pool configuration, pool failure handling without a database, migrator validation and CLI argument parsing. Integration tests are excluded by default via the `integration` build tag.

### Integration tests

Integration tests live in `internal/platform/database/database_integration_test.go` and are opt-in. They require a disposable PostgreSQL database whose name ends in `_test`:

```sh
psql "postgres://setu:replace-with-local-password@localhost:5432/setu?sslmode=disable" -c "CREATE DATABASE setu_test;"

SETU_TEST_DATABASE_URL='postgres://setu:replace-with-local-password@localhost:5432/setu_test?sslmode=disable' \
  go test -tags=integration -count=1 ./...
```

Safety properties:

- If `SETU_TEST_DATABASE_URL` is unset, integration tests skip; they never read `SETU_DATABASE_URL`.
- If the URL's database name does not end in `_test`, the tests fail immediately without connecting.
- Tests create and drop only their own objects (`schema_migrations` and `setu_migration_probe` in the `_test` database) and clean up after themselves.
- They verify pool construction and settings, connectivity, clean closure, failure on a missing database without password leakage, and migration discovery/execution/rollback against both the real `migrations/` directory and a temporary probe migration.
- Use only disposable local test databases and throwaway credentials. Never point `SETU_TEST_DATABASE_URL` at a shared, staging or production database.

Drop the test database when finished (or remove the local Compose volume with `docker compose down -v`):

```sh
psql "postgres://setu:replace-with-local-password@localhost:5432/setu?sslmode=disable" -c "DROP DATABASE setu_test;"
```

---

## 8. Troubleshooting

| Symptom | Likely cause and fix |
| --- | --- |
| `SETU_DATABASE_URL is required` | Export the variable in the current shell; Go binaries do not load `.env`. |
| `docker compose` error about `POSTGRES_PASSWORD` | Copy `.env.example` to `.env` and set a local-only password. |
| `SETU_DATABASE_URL: ... URL scheme must be postgres or postgresql` | Use a `postgres://` or `postgresql://` URL including host and database name. |
| `ping database: ... connection refused` | PostgreSQL is not running or the port is wrong. Check `docker compose ps`, wait for `healthy`, and verify the port in `SETU_DATABASE_URL`. With Colima, run `colima start`. |
| `password authentication failed` | Password in `SETU_DATABASE_URL` does not match the role. Changing `POSTGRES_PASSWORD` after the volume was initialised has no effect on the existing role; reset disposable data with `docker compose down -v` or alter the role. |
| Port `5432` already allocated | Another PostgreSQL is listening. Set `SETU_POSTGRES_PORT` (for example `55432`) in `.env` and update the port in `SETU_DATABASE_URL`. Check with `lsof -nP -iTCP:5432 -sTCP:LISTEN`. |
| `migrations directory: stat ... no such file` | Run from the repository root or pass `-path` pointing at your migrations directory. |
| `Dirty database version N. Fix and force version.` | A migration failed partway. Fix the database/cause, then `go run ./cmd/migrate force <last-good-version>` (use `-1` to clear if nothing was applied). |
| `migrate down: ... limit N short` | Requested rollback of more migrations than are applied. |
| Integration tests show as skipped | Run with `-tags=integration` and set `SETU_TEST_DATABASE_URL`; the package summary looks the same as passing when all tests skip, so add `-v` to confirm. |
| `SETU_TEST_DATABASE_URL must target a database whose name ends in _test` | The safety guard rejected the database name. Create and use a dedicated `*_test` database. |

---

## 9. Related

- [README.md](../README.md) — project overview and development setup.
- [ARCHITECTURE.md](ARCHITECTURE.md) — target architecture, multi-tenancy and planned PostgreSQL schema.
- [PRODUCT.md](PRODUCT.md) — product brief and discovery hypotheses.
