# Setu — Local Development Guide (Docker Compose)

This guide covers the **local development** setup for Setu. `compose.yaml`, `.env.example`, the bootstrap SQL and the `Makefile` targets are development aids only. They are not production deployment automation, a production secret-management solution or hardened production orchestration. GitHub Actions CI runs automated quality gates (see [Continuous integration (GitHub Actions)](#continuous-integration-github-actions)), but there is no CI/CD deployment, Kubernetes, TLS termination, reverse proxy or production credential provisioning here.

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
| `SETU_POSTGRES_VOLUME`, `SETU_DEV_EMAIL_VOLUME` | Compose named-volume `name:` fields | Default `setu_postgres_data` and `setu_dev_email_data`. Because Compose `volumes.<key>.name` is an explicit name (which ignores `-p`), isolated runs/CI must override these too — see [Isolated verification](#isolated-verification-separate-projects-volumes-and-ports). |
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
- `make test-integration` sources `$(ENV_FILE)` (which is `$(COMPOSE_ENV_FILE)` when `COMPOSE_ENV_FILE` is set, otherwise `.env`), sets `SETU_TEST_DATABASE_URL` (the `setu_migration` role) and `SETU_TEST_RUNTIME_DATABASE_URL` (the `setu_runtime` role) to `127.0.0.1:${SETU_POSTGRES_PORT:-5432}/setu_test`, and runs `go test -tags integration -count=1 ./...`. Both URLs must point at the same `_test` database; the tests enforce this. Note `test-integration` itself does not fail on skips if URLs were overridden externally — CI runs `go test -tags integration -count=1 -v` explicitly and fails on any `--- SKIP` line.
- Only `internal/platform/database` currently contains `integration`-tagged files, and those tests reset shared schema objects in `setu_test`. Never run two integration suites concurrently against the same `setu_test` database.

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

## Isolated verification (separate projects, volumes and ports)

By default the Makefile uses `docker compose` against project `setu` (from `compose.yaml` `name: setu`) and `.env`. Three optional Makefile variables (all empty/unset by default) let CI or a developer run the **exact same Make targets** against a completely separate stack:

| Makefile variable | Effect | Default |
| --- | --- | --- |
| `COMPOSE_PROJECT` | Passed as `-p "<name>"` to `docker compose` in every Make target | Compose file `name: setu` |
| `COMPOSE_ENV_FILE` | Passed as `--env-file "<path>"` to `docker compose` for interpolation and used as `ENV_FILE` by `test-integration` | `.env` |
| `ENV_FILE` | File sourced by `test-integration` for role passwords and `SETU_POSTGRES_PORT` | `$(COMPOSE_ENV_FILE)` if set, else `.env` |

Together with the two Compose volume-name variables (`SETU_POSTGRES_VOLUME`, `SETU_DEV_EMAIL_VOLUME`), a fully isolated run uses its own project name, its own mode-`0600` env file, its own host ports on `127.0.0.1` and its own volume names:

```sh
umask 077
iso_env="$(mktemp -t setu-iso-env)"
cat > "$iso_env" <<EOF_ENV
POSTGRES_USER=setu_iso_admin
POSTGRES_PASSWORD=$(openssl rand -hex 24)
POSTGRES_DB=setu
SETU_MIGRATION_DB_PASSWORD=$(openssl rand -hex 24)
SETU_RUNTIME_DB_PASSWORD=$(openssl rand -hex 24)
SETU_POSTGRES_PORT=55441
SETU_API_PORT=58091
SETU_POSTGRES_VOLUME=setu_iso_postgres_data
SETU_DEV_EMAIL_VOLUME=setu_iso_email_data
EOF_ENV

# Render and check the configuration without starting anything:
docker compose -p setu-iso-check --env-file "$iso_env" --profile tools -f compose.yaml config --format json > /tmp/setu-iso-compose.json
./scripts/verify-compose-config.sh /tmp/setu-iso-compose.json

# Exercise the real Makefile targets against ONLY the isolated stack:
m() { make "$@" COMPOSE_PROJECT=setu-iso-check COMPOSE_ENV_FILE="$iso_env"; }
m build db-up
m bootstrap
m bootstrap
m migrate ARGS="up"
m api-up
curl -fsS http://127.0.0.1:58091/health   # expect {"status":"ok"}
m test-db test-integration

# Normal teardown keeps the isolated volumes (same behaviour as local down):
m stop
m down

# Full teardown of ONLY the disposable isolated project and its uniquely named volumes:
docker compose -p setu-iso-check --env-file "$iso_env" -f compose.yaml down -v --remove-orphans
docker volume rm setu_iso_postgres_data setu_iso_email_data
rm -f "$iso_env" /tmp/setu-iso-compose.json
```

Rules for safe isolation:
- **Never** omit `SETU_POSTGRES_VOLUME` / `SETU_DEV_EMAIL_VOLUME` when combining `down -v` with a custom `COMPOSE_PROJECT`: an explicit `name:` in `compose.yaml` overrides project-name prefixing and would target `setu_postgres_data` / `setu_dev_email_data`.
- **Never** point `COMPOSE_PROJECT` at `setu` for automated verification. CI asserts the default render keeps `setu_postgres_data`/`setu_dev_email_data`/`5432`/`8090` and separately asserts its isolated render does not use them.
- Choose free host ports before starting. CI picks ephemeral ports by binding `127.0.0.1:0` via `python3`; there is a tiny time-of-check/time-of-use window, mitigated by unique per-run project names and fresh volumes.

## Legacy ownership upgrade verification

Local volumes created before P1.2 may contain `public` tables, sequences, views or functions owned by the bootstrap/admin role (`POSTGRES_USER`) instead of `setu_migration`. `scripts/bootstrap-local-db.sql` upgrades those objects in place:
- Database and `public` schema ownership move to `setu_migration`; `PUBLIC` `CREATE` on `public` is revoked.
- Tables/partitioned tables, views and materialized views owned by the role running bootstrap move to `setu_migration` with `ALTER ... OWNER TO`.
- **Linked sequences** (`serial` / `GENERATED ... AS IDENTITY`, dependency types `a`/`i` in `pg_depend`) cannot be altered directly with `ALTER SEQUENCE ... OWNER TO` in PostgreSQL (`cannot change owner of sequence ... Sequence ... is linked to table ...`); their owner changes automatically with `ALTER TABLE ... OWNER TO`. Bootstrap therefore alters **only standalone sequences** (`NOT EXISTS` auto/internal dependency) directly with `ALTER SEQUENCE`.
- Functions owned by the bootstrap role move to `setu_migration`, and `setu_runtime` is revoked of membership in `setu_migration` and stripped of forbidden role attributes. Data rows and sequence values are untouched, and bootstrap never executes migrations or creates `schema_migrations`.

`scripts/verify-legacy-bootstrap.sh` proves this on a **throwaway** `postgres:18-alpine` container (never against an existing Compose project, volume or developer DB):
1. Starts its own uniquely named container with random `openssl rand -hex 24` passwords and loopback health checking (no host port published), and registers an `EXIT` trap that always runs `docker rm -fv` on that container.
2. Creates `setu_legacy_fixture` containing admin-owned `legacy_items` (with a linked `serial` sequence and a row `'preserved-row'`), `legacy_identity` (an `IDENTITY` sequence and row `'identity-row'`), a standalone sequence (`legacy_standalone_seq` at `42`), a view (`legacy_items_view`) and a function (`legacy_note()`).
3. Runs `scripts/bootstrap-local-db.sql` **twice** (idempotency check).
4. Asserts via `DO` blocks that: both `setu_migration` and `setu_runtime` have no superuser/createdb/createrole/inherit/replication/bypassrls flags; `setu_runtime` is not a member of `setu_migration`; database, `public` schema, tables, linked serial/identity sequences, standalone sequence, view and function are all owned by `setu_migration`; all data rows and sequence values are preserved; and `public.schema_migrations` does **not** exist (bootstrap ran no migrations).

Run it any time with Docker available:

```sh
./scripts/verify-legacy-bootstrap.sh
```

This replaces the need to experiment on a developer's existing `setu_postgres_data` volume (which remains untested by design — never run upgrade experiments on a developer volume without an explicit backup and consent).

## Continuous integration (GitHub Actions)

The CI workflow is `.github/workflows/ci.yml` and runs on GitHub-hosted `ubuntu-latest` runners (Docker preinstalled; does not use Colima). The remote repository is `MainakSen30/setu-automation` (public).

**Branch model:**
- **`setu-backend` — working branch.** Day-to-day commits and pushes go here. Pushes to `setu-backend` do **not** trigger CI automatically; run local gates (`go test`, isolated `make` targets, etc.) and/or a manual `workflow_dispatch` run (`gh workflow run ci.yml --ref setu-backend`) before merging when you want early feedback.
- **`main` — main/integration branch and GitHub default branch.** Receives merges/pull requests from `setu-backend`. **All CI runs on `main`** (pushes to `main` and pull requests targeting `main`), and any future CD / image publishing / deployment workflow must be scoped to `main` as well. No CD/deployment exists yet.

### Triggers, concurrency and token hygiene

- **Triggers:** `pull_request` targeting `branches: [main]`, `push` to `branches: [main]`, and `workflow_dispatch` (manual, can be run against `main` or `setu-backend`). `dependency-review` additionally has `if: github.event_name == 'pull_request'` so it runs only on PRs (its API compares PR base/head dependency snapshots).
- **Concurrency:** group `ci-${{ github.workflow }}-${{ github.event.pull_request.number || github.ref }}` with `cancel-in-progress: ${{ github.event_name == 'pull_request' }}` — superseded PR runs cancel to save runner time, while direct pushes to `main` are **never cancelled** mid-flight.
- **Timeouts:** every job sets `timeout-minutes` between `10` and `20`.
- **Permissions:** workflow-level `permissions: contents: read`; no job elevates write permissions. `dependency-review` writes no PR comments (`comment-summary-in-pr` defaults to `never`), so it also needs only `contents: read` and inherits the workflow permission block.
- **Checkout and pinning:** every `actions/checkout` uses `persist-credentials: false`. All actions are pinned to full 40-character commit SHAs reviewed against their release tags (`actions/checkout` `3d3c42e5aac5ba805825da76410c181273ba90b1` = v7.0.1; `actions/setup-go` `d8cbb8045d7f43706b9177cceb36c1f91a6644d5` = v7.1.0; `aquasecurity/trivy-action` `ed142fd0673e97e23eac54620cfb913e5ce36c25` = v0.36.0, with scanner binary pinned via `version: v0.70.0`; `actions/dependency-review-action` `bbc44d14a204704ccc493733616cd1e93a0321ec` = v5.0.1). `govulncheck` is installed pinned at `golang.org/x/vuln/cmd/govulncheck@v1.11.0`. The repository setting `sha_pinning_required` is **enabled** (verified via API), and `allowed_actions` remains `all`.
- **Toolchain and caching:** workflow-level `GO_VERSION: '1.26.1'` matches `go.mod` (`go 1.26.1`) and `Dockerfile` (`golang:1.26.1-alpine`). `actions/setup-go` uses `cache: true` (standard module/build caching keyed on `go.sum`; only public dependency checksums/build outputs are cached, no `.env` or secrets). All Go tests use `-count=1` to bypass Go's test result cache.
- **Frontend:** `web/` contains only a placeholder README, so no Node/frontend CI job is defined. There is **no image registry push, deployment, Kubernetes or infrastructure provisioning** in CI.

### Jobs and what fails a build

| Job id | Check name (`jobs.<id>.name`) | Fails on |
| --- | --- | --- |
| `go-quality` | `Go quality gates` | `go mod verify` mismatch, non-empty `gofmt -l .`, any unit or `-race` unit test failure, `go vet` (default and `-tags integration`) failure, `cmd/api` or `cmd/migrate` build failure. |
| `integration` | `PostgreSQL integration tests` | PostgreSQL container not healthy within timeout; bootstrap SQL error (run twice for idempotency) or `create-test-db.sql` error; SQL assertion failure on role attributes/membership/`setu_test` ownership; migration `up`/`version` failure as `setu_migration`; any integration test failure (uncached `-v`) or **any `--- SKIP` line** in either normal or `-race` database integration output; legacy ownership fixture failure. Container cleanup runs under `if: always()` and does not mask an earlier failure. |
| `docker` | `Docker build and smoke test` | `docker build` failure; non-`10001:10001` user/UID/GID; missing `setu-api`/`setu-migrate`; presence of `/src`, `go` or `gcc`; image `/app/migrations` listing differing from repo `migrations/`; PostgreSQL unhealthy; `setu-migrate up` failure; API container running as non-`10001`; API container exit or `/health` not returning `{"status":"ok"}` within timeout. Trivy scan is report-only (see below); cleanup runs under `if: always()`. |
| `compose-make` | `Compose and Makefile verification` | `scripts/verify-compose-config.sh` assertion failure on either isolated or default render; default name/volume/port regression (`.name == "setu"`, `setu_postgres_data`, `setu_dev_email_data`, `5432`, `8090`) or isolated render reusing default volume names; failure of any exercised Make target (`help`, `build`, `db-up`, `bootstrap` ×2, `migrate ARGS=up`, `migrate ARGS=version`, `api-up`, `ps`, `test-db`, `test-integration`, `stop`, `down`); `/health` smoke failure; running containers left after `stop` or containers left after `down`. Cleanup `if: always()` refuses non-`setu-ci-*` project names and non-`setu_ci_*` volume names before removing anything. |
| `govulncheck` | `Go vulnerability check` | **Fails only on govulncheck execution errors** (exit codes other than `0` or `3` — e.g. build failure, package load failure, vulnerability DB/network error). Exit `3` (advisories found) emits `::warning::` and writes advisory summaries to `$GITHUB_STEP_SUMMARY` without failing (report-only policy below). |
| `dependency-review` | `Dependency review` | On PRs only: any **newly introduced** dependency vulnerability of severity `high` or `critical` (default `fail-on-severity` lowered from `low` to `high`, default `fail-on-scopes` = `runtime` which is where Go modules appear in the Dependency Graph). |

### Integration environment and role separation in CI

CI does not use `services:` for PostgreSQL because GitHub Actions service containers require static credentials in job env before step-level masking and share a fixed port mapping. Instead, `integration` runs `docker run` itself so every credential is generated per run:

1. **Per-run passwords and masking:** `POSTGRES_PASSWORD` (admin `setu_ci_admin`), `SETU_MIGRATION_DB_PASSWORD` and `SETU_RUNTIME_DB_PASSWORD` are generated with `openssl rand -hex 24`, registered with GitHub log masking via `::add-mask::<value>` (and the constructed URLs masked as well), and written to `$GITHUB_ENV` so later steps inherit them without appearing in command lines or diffs. No repository secrets are configured or required.
2. **Disposable PostgreSQL 18:** `postgres:18-alpine` runs with `-p 127.0.0.1::5432` (ephemeral loopback port assigned by Docker, discovered via `docker port`), container name including `${{ github.run_id }}-${{ github.run_attempt }}`, `pg_isready` health check and a dedicated healthy-status wait loop (printing container logs to stderr only on failure — Postgres startup logs do not print passwords). `if: always()` removes it with `docker rm -fv`, deleting its anonymous volume on success, failure or cancellation.
3. **Explicit provisioning and migration:** `scripts/bootstrap-local-db.sql` runs twice via `psql -v ON_ERROR_STOP=1` inside the container using the admin role; `scripts/create-test-db.sql` creates `setu_test` owned by `setu_migration`. A `DO` block asserts restricted role flags, `setu_runtime` non-membership in `setu_migration`, and `setu_test` ownership by `setu_migration`. `SETU_MIGRATION_DATABASE_URL="$SETU_TEST_DATABASE_URL" go run ./cmd/migrate up` applies migrations explicitly.
4. **No superuser tests, no skipped tests:** `SETU_TEST_DATABASE_URL` uses `setu_migration` and `SETU_TEST_RUNTIME_DATABASE_URL` uses `setu_runtime` on the **same** `setu_test` database (satisfying the tests' `_test` suffix and same-database guards in `database_integration_test.go`). The API is never involved in these tests, and its role checks are exercised inside the integration suite itself (`TestRuntimeRolePrivilegesIntegration`, HTTP runtime tests, etc.).

### Docker, Compose and Makefile verification

- **Docker smoke test** runs on a dedicated per-run bridge network (`setu-ci-docker-net-<run>-<attempt>`). PostgreSQL has no host port published (only reachable inside the isolated Docker network via alias `postgres`); `setu-migrate up` runs as a one-shot container from the built image with only `SETU_MIGRATION_DATABASE_URL`; `setu-api` runs with only `SETU_DATABASE_URL` (`setu_runtime`), `SETU_ENV=development`, `SETU_AUTH_COOKIE_SECURE=false`, `SETU_AUTH_DEV_EMAIL_DIR=/var/lib/setu/email` (directory is pre-chowned to `setu` in the image), plus `--read-only --tmpfs /tmp --cap-drop ALL --security-opt no-new-privileges:true` and a random loopback port. `/health` is polled with `curl -fsS` and checked for exact body `{"status":"ok"}`.
- **Compose config verification** (`scripts/verify-compose-config.sh <json-file>`) parses `docker compose --profile tools -f compose.yaml config --format json` with `jq` (GitHub `ubuntu-latest` includes `jq`; macOS users can `brew install jq` or run the check via a container). It asserts:
  - `postgres`, `bootstrap`, `migrate`, `api` all exist;
  - `migrate.environment` has **only** `SETU_MIGRATION_DATABASE_URL` starting with `postgres://setu_migration:`; `migrate.entrypoint == ["/usr/local/bin/setu-migrate"]` and `restart == "no"`;
  - `api` has `SETU_DATABASE_URL` for `setu_runtime` and **no** `SETU_MIGRATION_DATABASE_URL`, `SETU_MIGRATION_DB_PASSWORD`, `POSTGRES_PASSWORD`, `PGPASSWORD` or any env value containing `setu_migration:`; API `entrypoint` is unset and `restart == "unless-stopped"`; `bootstrap` has `restart == "no"`;
  - `postgres` and `api` each publish exactly one port bound to `127.0.0.1`; `migrate` and `bootstrap` publish none; no service uses `network_mode: host`;
  - no service is `privileged`, nothing mounts or references `docker.sock` (checks whole rendered JSON text), and `api` build args are empty;
  - non-Postgres services are `read_only: true`, drop `ALL` capabilities, set `no-new-privileges` and depend on `postgres` `condition: service_healthy`; `postgres` and `api` healthchecks exist.
  The `compose-make` job also runs negative-style separation checks implicitly by asserting both a minimal-passwords render (proving Compose defaults remain `setu`, `setu_postgres_data`, `setu_dev_email_data`, `5432`, `8090`) and an overridden render (proving project/volume/port overrides apply). (Local negative mutation tests with `jq` were also run during P1.3 development and confirmed the script rejects injected API migration credentials, extra `migrate` passwords, `0.0.0.0` host bindings, `privileged: true` and Docker socket mounts.)
- **Makefile execution in CI** passes `COMPOSE_PROJECT` and `COMPOSE_ENV_FILE` to every `make` invocation, uses `set -a; . "$COMPOSE_ENV_FILE"; set +a` before curling the host port for `/health`, checks `docker ps` label filters for `com.docker.compose.project=$COMPOSE_PROJECT` after `stop` and `down`, and performs cleanup scoped to the `setu-ci-*` project and `setu_ci_*` volumes only.

### Security checks, thresholds and triage

Automated vulnerability scanning is **risk reduction, never a guarantee of security**. Version matching finds known published advisories only — it cannot detect unknown zero-days, application logic flaws, broken RLS design or future production infrastructure weaknesses.

**What is enabled on the GitHub repository (P1.3 verified):**
- Secret scanning: **enabled**; secret scanning push protection: **enabled** (pre-existing, kept).
- Dependency Graph: **enabled** (P1.3 enabled Dependabot vulnerability alerts via `PUT /repos/MainakSen30/setu-automation/vulnerability-alerts`, which enables the Dependency Graph; verified the authenticated SPDX SBOM endpoint returns all `go.mod` packages). `dependency-review` requires this graph on PRs.
- Dependabot vulnerability alerts: **enabled** (`0` open alerts at time of check). Dependabot **automated security-update PRs remain disabled** (`enabled: false`, pre-existing state preserved — enable `automated-security-fixes` separately if maintainers want automatic fix PRs).
- Actions settings: `enabled: true`, `sha_pinning_required: true` (enforced by P1.3), `allowed_actions: all` (unchanged).
- Branch protection on `main` and `setu-backend`: **not configured / not enabled** (verified via GitHub API).

**Tool policies:**

| Check | Pin | Thresholds / flags | Policy |
| --- | --- | --- | --- |
| `govulncheck` | `golang.org/x/vuln/cmd/govulncheck@v1.11.0` | Source mode `govulncheck ./...` (reachable symbols only) | Exit `0` → pass. Exit `3` → **report-only** (`::warning::` + summary of advisory IDs, `Found in`, `Fixed in`, URLs). Any other exit code → **fail** (scanner/build/DB error is never silently swallowed). |
| Trivy image scan | `aquasecurity/trivy-action@v0.36.0` (SHA `ed142fd…`), Trivy `v0.70.0` | `scanners: vuln`, `severity: HIGH,CRITICAL`, `ignore-unfixed: true`, `exit-code: '0'`, `hide-progress: 'true'`, table to `trivy-image.txt` | **Report-only**: scan itself runs and writes a report appended to `$GITHUB_STEP_SUMMARY`; `exit-code: '0'` means findings do not fail the job. Note: `ignore-unfixed: true` intentionally omits vulnerabilities with no vendor fix available (a known blind spot, accepted for local runtime base hygiene signal). Also runs after smoke-test steps, with summary written under `if: always()`. |
| `dependency-review` | `actions/dependency-review-action` `v5.0.1` (SHA `bbc44d1…`) | `fail-on-severity: high`, default `fail-on-scopes: runtime`, `license-check: 'false'`, `show-openssf-scorecard: 'false'`, `comment-summary-in-pr` default `never` | **Blocking on PRs** for newly added `high`/`critical` runtime dependency advisories. `high` blocks high/critical newly introduced runtime advisories while moderate/low advisories are left to Dependabot alerts and review so PRs are not blocked on moderate transitive findings. Tighten `fail-on-severity` to `moderate` or `low` when maintainers prefer stricter gating. |

Why `license-check: 'false'` is set explicitly: dependency-review's default is `license-check: true` with built-in license rules, but Setu has **not defined a dependency license policy**. Current SBOM data includes non-trivial license expressions (for example `golang.org/x/crypto` carries `BSD-3-Clause AND LicenseRef-scancode-google-patent-license-golang`). Enabling blocking license checks without an explicit allow/deny decision would create arbitrary failures. Define a license policy before turning `license-check` on. `show-openssf-scorecard: 'false'` avoids an extra external OpenSSF API dependency during PR review.

**Current baseline findings and triage procedure (measured locally on Go `1.26.1` during P1.3):**
- `govulncheck@v1.11.0` with DB updated `2026-12-16` reported **exit code `3` with 24 advisories, all in the Go standard library** (`net/http`, `crypto/tls`, `crypto/x509`, `mime/multipart`, `net/textproto`, `encoding/asn1`, `encoding/xml`, `net`). None are in third-party modules (`chi`, `pgx`, `golang-migrate`, `x/crypto` are clean). Fixes are available in Go patch releases from `go1.26.2` through `go1.26.12` (highest fix required: `go1.26.12` for `net/http` GO-2026-7052 / GO-2026-7037 and `mime/multipart` GO-2026-7039).
- Trivy `0.70.0` on the locally built `setu-backend:ci` image reported **0 CRITICAL**, **13 HIGH** in Alpine `3.22.8` OS packages, and **28 HIGH** in each Go binary (`usr/local/bin/setu-api`, `usr/local/bin/setu-migrate`, `gobinary` target — Go `1.26.1` stdlib plus `golang.org/x/net` compiled into stdlib HTTP stacks), with `ignore-unfixed: true` applied. Findings are consistent with the same unpatch-bumped Go `1.26.1` + Alpine package baseline.

**Why report-only now (deliberate policy, not an unexplained failing threshold):** failing builds today on pre-existing Go `1.26.1` stdlib patch advisories would turn `govulncheck` permanently red on every branch regardless of PR content — training contributors to ignore red CI — or would force an unreviewed toolchain version bump into an unrelated CI phase. Conversely, failing on exit codes other than `0`/`3` catches broken scanning immediately. This is a **temporary baseline exception**, not a permanent acceptance of vulnerable runtimes.

**Triage rules for contributors and maintainers:**
1. On every PR/push where `govulncheck` warns or Trivy summary lists findings, compare against the baseline above. **Any new third-party Go module advisory** (anything outside `*.go` stdlib packages / `Found in:` lines not ending in `@go1.26.1` or Go stdlib paths) must be triaged before merging: upgrade the affected module in `go.mod` to the `Fixed in:` version and re-run tests. Never dismiss an advisory by raising `fail-on-severity`, adding broad `ignore` lists or `exit-code` suppressions without a written justification and review date.
2. **Toolchain remediation (recommended next security checkpoint):** open a dedicated reviewed change bumping Go patch together in all three places: `go.mod` (`go 1.26.12` or current latest `1.26.x` patch), `Dockerfile` (`golang:1.26.12-alpine` or matching patch tag) and `.github/workflows/ci.yml` (`GO_VERSION`), verifying `docker build` and all tests. Once `govulncheck` returns `0` on `main`, update the `govulncheck` job to treat exit `3` as failure (`exit "$rc"`) and remove the temporary report-only branch; once Alpine base packages are patched (`apk upgrade` in runtime stage or refreshed base tag), change Trivy `exit-code` to `'1'`.
3. Dependabot alerts (enabled) remain the always-on monitor between PRs; review alerts in GitHub's Security tab. Consider enabling Dependabot security-update PRs (`PUT .../automated-security-fixes`) and configuring `github/codeql-action` in a future hardening phase if desired (CodeQL was not added in P1.3 because it was not requested and Go code scanning requires an explicit CI analysis workflow).

### Branch protection (recommended, not enabled)

Branch protection / rulesets are currently **not enabled** on `main` or `setu-backend` (GitHub API reports `Branch not protected`). Because CI runs on `main` pushes and PRs targeting `main`, GitHub will not require checks to pass before merging into `main` until an admin configures protection in **Settings → Branches** or **Settings → Rules → Rulesets**. Leave `setu-backend` unprotected (or protect only against force pushes/deletion) so it stays a flexible working branch.

Recommended ruleset for branch **`main`** (all check names have already run on GitHub):
- Require a pull request before merging (at least 1 approving review once collaborators join; allow self-review only while solo if desired).
- **Require status checks to pass** (and optionally "Require branches to be up to date before merging"), adding these exact check names (from `jobs.<id>.name`):
  - `Go quality gates`
  - `PostgreSQL integration tests`
  - `Docker build and smoke test`
  - `Compose and Makefile verification`
  - `Go vulnerability check` *(safe to mark required even while report-only: it fails on scanner errors and passes with a warning on baseline advisories)*
  - `Dependency review` *(PR-only check: runs on every PR targeting `main`, such as `setu-backend` → `main`. On direct pushes to `main` it is skipped by design.)*
- Block force pushes and branch deletion; optionally require conversation resolution.

### Reproducing CI locally

CI uses GitHub-hosted `ubuntu-latest` (Docker + `jq` + `curl` + `python3` + Go `1.26.1`). On macOS with Colima, start Colima and select its context (`colima start && docker context use colima`); `jq` is needed for the Compose verifier. Host Go version in this environment was `go1.26.1` — match that for exact toolchain parity (`go version`).

1. **`go-quality` (identical commands):**

   ```sh
   go version   # expect go1.26.1 to match CI exactly
   go mod verify
   test -z "$(gofmt -l .)" || { gofmt -l .; exit 1; }
   go test -count=1 ./...
   go test -race -count=1 ./...
   go vet ./...
   go vet -tags integration ./...
   tmpdir="$(mktemp -d)" && go build -o "$tmpdir/setu-api" ./cmd/api && go build -o "$tmpdir/setu-migrate" ./cmd/migrate && rm -rf "$tmpdir"
   ```

2. **`integration` (disposable container, no developer volumes):**

   Prefer the CI job steps or run a self-cleaning container manually (the `Makefile` path against an **isolated** project is shown in [Isolated verification](#isolated-verification-separate-projects-volumes-and-ports)):

   ```sh
   cid="setu-local-it-$$"
   trap 'docker rm -fv "$cid" >/dev/null 2>&1 || true' EXIT
   admin_pw="$(openssl rand -hex 24)"; mig_pw="$(openssl rand -hex 24)"; run_pw="$(openssl rand -hex 24)"
   export SETU_MIGRATION_DB_PASSWORD="$mig_pw" SETU_RUNTIME_DB_PASSWORD="$run_pw"
   docker run -d --name "$cid" -p 127.0.0.1::5432 \
     -e POSTGRES_USER=setu_local_admin -e POSTGRES_DB=setu -e "POSTGRES_PASSWORD=$admin_pw" \
     postgres:18-alpine
   for _ in $(seq 1 60); do [ "$(docker inspect --format '{{.State.Health.Status}}' "$cid" 2>/dev/null || true)" = healthy ] && break; sleep 1; done
   [ "$(docker inspect --format '{{.State.Health.Status}}' "$cid")" = healthy ]
   docker exec -i -e SETU_MIGRATION_DB_PASSWORD -e SETU_RUNTIME_DB_PASSWORD "$cid" \
     psql -v ON_ERROR_STOP=1 -q -U setu_local_admin -d setu < scripts/bootstrap-local-db.sql
   docker exec -i "$cid" psql -v ON_ERROR_STOP=1 -q -U setu_local_admin -d postgres < scripts/create-test-db.sql
   port="$(docker port "$cid" 5432/tcp | awk -F: 'NR==1{print $NF}')"
   export SETU_TEST_DATABASE_URL="postgres://setu_migration:${mig_pw}@127.0.0.1:${port}/setu_test?sslmode=disable"
   export SETU_TEST_RUNTIME_DATABASE_URL="postgres://setu_runtime:${run_pw}@127.0.0.1:${port}/setu_test?sslmode=disable"
   SETU_MIGRATION_DATABASE_URL="$SETU_TEST_DATABASE_URL" go run ./cmd/migrate up
   go test -tags integration -count=1 ./...
   go test -race -tags integration -count=1 ./internal/platform/database
   ./scripts/verify-legacy-bootstrap.sh
   docker rm -fv "$cid"
   trap - EXIT
   ```

3. **`compose-make` config verification:**

   ```sh
   docker compose --env-file <your-isolated-env> --profile tools -f compose.yaml config --format json > /tmp/compose.json
   ./scripts/verify-compose-config.sh /tmp/compose.json
   ```

4. **Security checks locally:**

   ```sh
   # govulncheck (exact pinned version without needing GOPATH/bin on PATH):
   go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./... ; echo "exit=$? (3 = advisories found, report-only)"

   # Trivy image scan matching CI flags (mount socket for local CLI reproduction only — never in compose):
   docker build -t setu-backend:ci .
   docker run --rm -v /var/run/docker.sock:/var/run/docker.sock aquasec/trivy:0.70.0 image \
     --scanners vuln --severity HIGH,CRITICAL --ignore-unfixed --exit-code 0 --no-progress \
     --format table setu-backend:ci
   docker rmi setu-backend:ci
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
| Integration tests skipped or connection fails | Ensure `postgres` is healthy, `make bootstrap` ran, and `make test-db` created `setu_test`. Run with `-v` to confirm tests actually run; CI fails on any `--- SKIP` line. |
| `Dirty database version` | Fix the failing migration cause, then `make migrate ARGS="force <last-good-version>"`; see [DATABASE.md](DATABASE.md). |
| Need to discard all local data | Only intentionally: `docker compose down -v` (destroys `setu_postgres_data` and `setu_dev_email_data`), then restart from step 2. |
