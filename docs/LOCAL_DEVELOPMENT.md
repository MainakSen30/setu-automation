# Setu — Local Development Guide (Docker Compose)

This guide covers the **local development** setup for Setu. `compose.yaml`, `.env.example`, the bootstrap SQL and the `Makefile` targets are development aids only. They are not production deployment automation, a production secret-management solution or hardened production orchestration. There is no Kubernetes, CI/CD deployment, TLS termination, reverse proxy or production credential provisioning here.

The stack is designed for Docker Compose v2 with Colima on macOS (Docker Desktop and OrbStack work the same way by selecting their Docker context). It uses local-only port bindings, named volumes, non-root containers, read-only filesystems and dropped Linux capabilities for the Setu processes.

## Services

| Service | Image | Purpose | Host port | Persistence |
| --- | --- | --- | --- | --- |
| `postgres` | `postgres:18-alpine` | Local PostgreSQL 18 database | `127.0.0.1:${SETU_POSTGRES_PORT:-5432}` | Named volume `setu_postgres_data` at `/var/lib/postgresql` |
| `bootstrap` | `postgres:18-alpine` | One-shot, idempotent local role/bootstrap SQL | none | none (SQL file mounted read-only) |
| `migrate` | `setu-backend:local` | One-shot, **explicit** migration command | none | none |
| `api` | `setu-backend:local` | Setu HTTP API (runtime role only) | `127.0.0.1:${SETU_API_PORT:-8090}` | Named volume `setu_dev_email_data` at `/var/lib/setu/email` (development email outbox) |

`bootstrap` and `migrate` are one-shot tools under the Compose `tools` profile. They are normally invoked explicitly with `docker compose run --rm <service>` (or the Make targets below), which also works without enabling the profile manually. `docker compose up -d` with no service name starts `postgres` **and** `api`; use the targeted commands below so the API starts only after bootstrap and migrations have been applied.

The `api` container runs as UID/GID `10001` with a read-only root filesystem, `cap_drop: ALL`, `no-new-privileges`, and no Docker socket mount or privileged mode. `migrate` and `bootstrap` use the same restrictions. Both host ports bind to `127.0.0.1` only. The image contains the statically built `setu-api` and `setu-migrate` binaries (CGO disabled), CA certificates, and the `migrations/` SQL directory; no compiler, shell toolchain, source tree or secrets are baked into the final stage.

## Prerequisites

- **Go 1.26.1 or newer** for host-side Go commands and tests.
- **Docker CLI with Compose v2** and a running Docker-compatible runtime. On macOS with Colima:

  ```sh
  colima start          # first start may take a few minutes
  colima status         # or: colima list
  docker context show   # must show the active Docker context (usually "colima")
  docker version        # confirms the client and server are reachable
  ```

  If `docker context show` does not indicate Colima, select it with `docker context use colima`. If the Docker daemon is unreachable, confirm Colima is running with `colima start` / `colima status`.

- `make` and `curl` are optional conveniences.

## Local configuration and credentials

Copy the template and restrict the file permissions. `.env` is ignored by Git (`.gitignore` ignores `.env` and `.env.*` except `.env.example`); never commit real credentials.

```sh
cp .env.example .env
chmod 600 .env
```

Edit `.env` and replace every placeholder. Use **local-only, URL-safe passwords** (for example `openssl rand -hex 24`: letters, digits, `-`, `_`) because Compose interpolates them into local PostgreSQL URLs. Never reuse real, shared, staging or production credentials.

The variables have distinct roles:

| Variable | Who uses it | Notes |
| --- | --- | --- |
| `POSTGRES_USER`, `POSTGRES_PASSWORD`, `POSTGRES_DB` | `postgres` container, `bootstrap` one-shot | `POSTGRES_USER` is the local cluster/bootstrap superuser created by the official image (default `setu`). It is **not** the API runtime or migration role and is never passed to the API container. `POSTGRES_PASSWORD` is required by Compose. |
| `SETU_POSTGRES_PORT` | Compose host port mapping | Default `5432`; bind is always `127.0.0.1`. Change it if another local PostgreSQL uses `5432` (for example `55432`). |
| `SETU_API_PORT` | Compose host port mapping for `api` | Default `8090`; bind is always `127.0.0.1`. |
| `SETU_MIGRATION_DB_PASSWORD` | `bootstrap` (provisions the role), `migrate` (builds the migration URL) | Password for the dedicated local schema-owning role `setu_migration`. Never present in the API container. |
| `SETU_RUNTIME_DB_PASSWORD` | `bootstrap` (provisions the role), `api` (builds the runtime URL) | Password for the restricted local runtime role `setu_runtime`. Never present in the migration container. |
| `SETU_MIGRATION_DATABASE_URL` | Host-side `go run ./cmd/migrate` only | Keep it in sync with the migration role password and `SETU_POSTGRES_PORT`. Compose builds its own in-container URL with hostname `postgres`. |
| `SETU_DATABASE_URL` | Host-side `go run ./cmd/api` only | Keep it in sync with the runtime role password and `SETU_POSTGRES_PORT`. Compose builds its own in-container URL with hostname `postgres`. |

Container credentials come from the local `.env` through Compose interpolation. No credentials are passed as Docker build arguments or stored in image layers. As with any local Compose setup, container environment variables (including these local passwords) are visible to your local Docker daemon via inspection; they are local development secrets only.

### Role separation in the local database

- **Bootstrap/admin role** — `POSTGRES_USER`, created and owned by the local `postgres` container. Used only to run `scripts/bootstrap-local-db.sql` (and ad-hoc local administration). It is not used by the API or by migrations.
- **Migration role** — `setu_migration`, created by the bootstrap script with `LOGIN`, `NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS`. It owns the local database, the `public` schema and the schema objects created by migrations, and is the only role used by `cmd/migrate` in the local stack. Its password is never given to the API container.
- **Runtime role** — `setu_runtime`, created by the bootstrap script with the same restricted attributes and explicitly not a member of `setu_migration`. It owns no tables, cannot create objects in `public`, and receives only the narrow grants made by migrations (including `SELECT` on the tenant tables and `EXECUTE` on the `SECURITY DEFINER` functions). It is the only database role given to the API container.

## Local workflow

Run the commands from the repository root. Make targets wrap the equivalent `docker compose` commands shown alongside them.

1. **Start Colima and verify the Docker context** (once per session):

   ```sh
   colima start
   docker context show   # expect: colima
   docker version
   ```

2. **Build the Setu image**:

   ```sh
   make build
   # equivalent: docker compose build
   ```

   The multi-stage `Dockerfile` compiles `cmd/api` and `cmd/migrate` statically from the pinned Go toolchain after verifying module checksums, then copies only the binaries, migrations and CA certificates into a minimal Alpine runtime stage as non-root UID `10001`.

3. **Start PostgreSQL and wait for its health check**:

   ```sh
   make db-up
   # equivalent: docker compose up -d postgres
   docker compose ps   # status should reach (healthy)
   ```

4. **Provision local database roles (idempotent)**:

   ```sh
   make bootstrap
   # equivalent: docker compose run --rm bootstrap
   ```

   `bootstrap` waits for PostgreSQL to be healthy, then runs `scripts/bootstrap-local-db.sql` once. It is safe to re-run: it creates the roles if missing or updates their passwords/attributes, ensures `setu_runtime` is not a member of `setu_migration`, and transfers ownership of the local database, `public` schema and any pre-existing public objects owned by the bootstrap role to `setu_migration`. Passwords are read from environment variables by `psql` and quoted with SQL literal formatting rather than interpolated by a shell. Re-run it after changing `SETU_MIGRATION_DB_PASSWORD` or `SETU_RUNTIME_DB_PASSWORD` in `.env`. It never runs migrations and never provisions production roles.

5. **Run migrations explicitly** (never on API startup):

   ```sh
   make migrate ARGS="up"
   # equivalent: docker compose run --rm migrate up

   make migrate ARGS="version"
   make migrate ARGS="down 1"   # deliberate rollback; can remove data
   ```

   The `migrate` service receives only `SETU_MIGRATION_DATABASE_URL` (built from the in-network hostname `postgres` and the `setu_migration` credentials). `000004_tenant_isolation_rls` needs `setu_runtime` to exist before it runs, so always run bootstrap first. Migrations are explicit one-shot commands; the API never applies them.

6. **Start the API**:

   ```sh
   make api-up
   # equivalent: docker compose up -d api
   make ps
   ```

   The `api` service receives only the runtime database URL (`setu_runtime`), not the admin or migration credentials. It verifies the runtime role and RLS/grants at startup and fails fast if migrations have not been applied or if it is given a privileged/migration URL.

7. **Verify health and inspect logs**:

   ```sh
   curl -i http://127.0.0.1:8090/health   # or your SETU_API_PORT
   # HTTP/1.1 200 OK, {"status":"ok"}

   make logs
   # equivalent: docker compose logs -f api
   ```

   Local API defaults in Compose are `SETU_ENV=development`, `SETU_AUTH_COOKIE_SECURE=false`, `SETU_AUTH_DEV_EMAIL_DIR=/var/lib/setu/email` and `SETU_INVITATION_TTL=168h`. These are for plain-HTTP container development only; production defaults in the application remain secure. Verification and invitation emails are written as mode-`0600` JSON files into the `setu_dev_email_data` volume; inspect them locally with:

   ```sh
   docker compose exec api sh -c 'ls -t /var/lib/setu/email'
   docker compose exec api sh -c 'cat /var/lib/setu/email/<file>.json'
   ```

8. **Stop or reset** — see [Lifecycle and persistence](#lifecycle-and-persistence).

### Running Go commands from the host instead

Go binaries do not load `.env`; export the relevant URLs in your shell. The host URLs use `localhost` and `SETU_POSTGRES_PORT` (the Compose `api` and `migrate` services use the internal hostname `postgres` instead).

```sh
set -a; . ./.env; set +a
# Host migration command (migration role):
go run ./cmd/migrate up

# Host API (runtime role; local development settings):
SETU_ENV=development \
SETU_AUTH_COOKIE_SECURE=false \
SETU_AUTH_DEV_EMAIL_DIR=/tmp/setu-dev-email \
go run ./cmd/api
```

Use this path only after bootstrap has created the roles and `migrations/` has been applied. Never pass `SETU_MIGRATION_DATABASE_URL` to `cmd/api`, and never run `cmd/migrate` with the runtime URL: both tools fail closed on the wrong role/URL.

## Lifecycle and persistence

PostgreSQL data lives in the named volume `setu_postgres_data` (mounted at `/var/lib/postgresql`; PostgreSQL 18 stores its data under `/var/lib/postgresql/18/docker`). Development email files live in `setu_dev_email_data`.

| Command | Effect |
| --- | --- |
| `make stop` / `docker compose stop` | Stop containers; containers and both volumes remain. |
| `docker compose start` | Start the existing containers again. |
| `docker compose restart postgres api` | Restart containers; data remains. |
| `make down` / `docker compose down` | Remove containers and network; named volumes and data remain. |
| `docker compose down -v` | **Delete containers, network and named volumes** — local database data and dev emails are destroyed. |

**Never use `docker compose down -v` as normal shutdown.** Use `make down` (or `docker compose stop`) to keep data. Only run `down -v` when you intentionally want to discard the local database and start from an empty volume. Changing `POSTGRES_PASSWORD` in `.env` after the volume was initialised does not update the admin role password in PostgreSQL; either `ALTER ROLE` manually or reset the disposable volume. Re-running `make bootstrap` does update the `setu_migration` and `setu_runtime` passwords from `.env`.

## Integration tests against a disposable database

Integration tests use Go's `integration` build tag and require a disposable database named with a `_test` suffix. They reset only the six migrated tables, the migration state table, helper functions/policies and temporary probe tables; never point them at shared, staging or production data.

With the local stack running and bootstrapped:

```sh
make test-db
make test-integration
```

- `make test-db` runs `scripts/create-test-db.sql` in the `postgres` container as the local bootstrap/admin role; it creates `setu_test` (owned by `setu_migration`) if missing and leaves existing data intact.
- `make test-integration` loads `.env`, sets `SETU_TEST_DATABASE_URL` (the `setu_migration` role) and `SETU_TEST_RUNTIME_DATABASE_URL` (the `setu_runtime` role) to `127.0.0.1:${SETU_POSTGRES_PORT}/setu_test`, and runs `go test -tags integration -count=1 ./...`. Both URLs must point at the same `_test` database; the tests enforce this.

Manual equivalents:

```sh
docker compose exec -T postgres sh -c 'psql -U "$POSTGRES_USER" -d postgres -v ON_ERROR_STOP=1' < scripts/create-test-db.sql

set -a; . ./.env; set +a
SETU_TEST_DATABASE_URL="postgres://setu_migration:${SETU_MIGRATION_DB_PASSWORD}@127.0.0.1:${SETU_POSTGRES_PORT:-5432}/setu_test?sslmode=disable" \
SETU_TEST_RUNTIME_DATABASE_URL="postgres://setu_runtime:${SETU_RUNTIME_DB_PASSWORD}@127.0.0.1:${SETU_POSTGRES_PORT:-5432}/setu_test?sslmode=disable" \
  go test -tags integration -count=1 ./...
```

Other quality gates:

```sh
gofmt -l .
go test -count=1 ./...
go test -race -count=1 ./...
go vet ./...
go vet -tags integration ./...
```

## Security notes and limitations

- The stack is **local development only**. There is no production secret manager, TLS, authentication proxy, firewall, backup or monitoring configuration, and no claim of production readiness.
- Containers run without privileged mode, Docker socket mounts or host networking; ports publish only on `127.0.0.1`.
- The API container receives only `SETU_DATABASE_URL` (`setu_runtime`), never `POSTGRES_*` or migration credentials. The migration container receives only `SETU_MIGRATION_DATABASE_URL` (`setu_migration`). Bootstrap receives the admin and role bootstrap passwords.
- Credentials live only in the untracked, mode-`0600` local `.env`; `.env.example` contains placeholders. Build context is filtered by `.dockerignore` and no credentials are passed as build arguments or baked into image layers. Container environment variables are still inspectable through the local Docker daemon — do not put real credentials there.
- The local bootstrap SQL is not for shared or production databases. Production role provisioning and credential management remain manual/platform responsibilities and are intentionally not automated here.
- PostgreSQL data and development email files are retained across ordinary stops/restarts in named volumes. Deleting volumes is destructive and must be deliberate.
- The image is a minimal local runtime (Alpine + CA certificates + binaries + migrations) intended to be production-conscious, not a complete production hardening exercise.

## Troubleshooting

| Symptom | Likely cause and fix |
| --- | --- |
| `Cannot connect to the Docker daemon` | Start the runtime: `colima start`. Check `docker context show` shows `colima` (or run `docker context use colima`). |
| Compose error mentioning `POSTGRES_PASSWORD` / `SETU_*` missing | Copy `.env.example` to `.env` and replace the required local-only passwords. |
| Port already allocated (`5432` or `8090`) | Set `SETU_POSTGRES_PORT` / `SETU_API_PORT` to free ports in `.env`. Host URLs must use the same `SETU_POSTGRES_PORT`. |
| Migration fails in `000004` because `setu_runtime` does not exist | Run `make bootstrap` before migrations. |
| `verify runtime database role: ...` at API startup | Migrations are not applied, or the API was not given `setu_runtime` credentials. Run bootstrap and `make migrate ARGS="up"`; never give the API the migration URL. |
| API keeps restarting after a bare `docker compose up -d` | Bootstrap and migrations are explicit. Run `make bootstrap`, `make migrate ARGS="up"` (or recreate with `make api-up`). |
| `password authentication failed` for `setu_migration`/`setu_runtime` | Passwords in `.env` and role passwords are out of sync; re-run `make bootstrap` to update the local roles from `.env`. For `POSTGRES_PASSWORD`, update the admin role or reset the disposable volume. |
| Integration tests skipped or connection fails | Ensure `postgres` is healthy, `make bootstrap` ran, and `make test-db` created `setu_test`. Run with `-v` to confirm tests actually run. |
| `Dirty database version` | Fix the failing migration cause, then `make migrate ARGS="force <last-good-version>"`; see [DATABASE.md](DATABASE.md). |
| Need to discard all local data | Only intentionally: `docker compose down -v` (destroys `setu_postgres_data` and `setu_dev_email_data`), then restart from step 2. |
