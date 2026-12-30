# Setu

**Connect. Automate. Grow.**

Setu is an India-first Integration Platform as a Service (iPaaS) for small and medium-sized manufacturing businesses. It connects the business applications manufacturers already use and automates the repetitive operational workflows between them — without replacing existing software or requiring custom integration development.

> **Project status: early backend foundation and product discovery.**
> Setu is **not** yet a production-ready integration platform. The implemented software is a Go API backed by PostgreSQL 18 with `GET /health`, email/password authentication endpoints (registration, email verification, login, logout and current user), organisation lifecycle endpoints (create an organisation with an initial owner, list the caller's active organisations, resolve `GET /api/v1/organisations/current` from `X-Organisation-ID`), and organisation membership lifecycle and invitation endpoints (invite, list/revoke invitations, accept an invitation, list members, change role, suspend/reactivate/remove a member and transfer ownership), Argon2id password hashing, opaque database-backed sessions, CSRF protection, in-process rate limiting and development-only file outboxes. There is **no production email provider** yet: without the development outbox, registration fails safely with `503` while invitations remain queued in a durable encrypted outbox for retry. PostgreSQL Row Level Security now protects the existing tenant tables (`organisations`, `organisation_memberships` and `organisation_invitations`) using transaction-scoped identity/organisation context and separate migration/runtime database roles; this is a foundation for database-enforced isolation, not complete multi-tenancy. Reliable retryable invitation delivery uses a durable PostgreSQL outbox with AES-256-GCM encrypted invitation tokens (versioned keyring, dedicated `setu_worker` role and in-process background worker). Tenant-scoped repositories for business-domain tables, connectors, workflow execution and every other planned capability described in this document are **not implemented**.
>
> See [Project status](#project-status) for details.

---

## Project overview

### The problem

Small and medium-sized manufacturers rarely run on a single system. A typical business keeps accounts and stock in TallyPrime, tracks orders, production and dispatch in Microsoft Excel workbooks, and may use Zoho Inventory or a similar cloud application for sales and stock. Customer enquiries, purchase orders and production updates arrive through several channels.

Because these systems do not talk to each other, staff re-enter the same information across applications. The result is duplicated effort, transcription errors, delayed order processing and invoicing, poor visibility of stock and order status, and heavy dependence on a few key people. Custom integrations are expensive, slow to build and brittle to maintain, while replacing existing software with a full ERP is disruptive and often disproportionate for the size of the business.

### Target customers

Setu is built for **Indian small and medium-sized manufacturers**. The initial customer segments under research are:

- Metal fabrication and engineering
- Electrical components and equipment
- Plastic products
- Packaging manufacturers
- Job-work and batch manufacturing businesses

These segments are **research candidates, not validated customer commitments**. Segment selection, company size bands and buyer profiles will be confirmed through customer discovery (see [docs/PRODUCT.md](docs/PRODUCT.md)).

### Value proposition

Setu's proposition, to be validated with early customers, is:

- **Keep existing software.** Connect TallyPrime, spreadsheets and cloud applications instead of replacing them.
- **Automate routine data movement.** Synchronise orders, stock, production updates and master data between applications.
- **Reduce manual re-entry and errors.** Enter information once and let workflows carry it to the other systems.
- **See what happened.** Inspect execution history and understand failures instead of discovering them at month-end.
- **Built for Indian SMB realities.** India-first design, including a planned local connector for on-premise accounting software such as TallyPrime.

### Product positioning

Setu is an **integration-first** platform. It is not an ERP, accounting system, inventory management system, manufacturing execution system or GST filing platform. It is intended to become the reliable integration layer between the business applications a manufacturer already relies on.

---

## How Setu works

The intended workflow for a Setu user:

1. **Connect existing applications.** The business connects the applications it already uses — for example an Excel workbook, TallyPrime and Zoho Inventory — by authorising Setu and storing encrypted credentials for each connection.
2. **Configure a trigger.** The user chooses what starts the workflow — for example a new row appearing in an Excel table, a new sales order in Zoho Inventory, a scheduled time, a webhook, or a manual run.
3. **Select one or more actions.** The user chooses what Setu should do in the destination application(s), such as create a sales order in TallyPrime, update stock in Zoho Inventory or append a row to a workbook.
4. **Map data fields between applications.** The user maps fields from the trigger's data to the inputs of each action, so that values land in the right fields.
5. **Setu executes the workflow.** When the trigger fires, Setu runs the workflow in the background, moves the data between the applications, and retries transient failures according to policy.
6. **Inspect execution results and failures.** The user reviews execution history, sees which steps succeeded or failed, and can recover from failures without losing work.

**None of steps 1–6 are implemented yet.** This is the intended product behaviour.

---

## Planned product capabilities

### Implemented today

- Go HTTP API (`cmd/api`) using Chi, backed by a PostgreSQL connection pool (`internal/platform/database`, using `pgx/v5`). The API loads database/auth configuration at startup, connects with the restricted runtime role (`SETU_DATABASE_URL`), verifies that role cannot bypass RLS or own public tables, pings PostgreSQL and exits if configuration, role verification or connectivity fails. Migrations still never run automatically.
- `GET /health` endpoint returning `{"status":"ok"}`.
- Email/password authentication (`internal/auth`, `internal/httpserver`):
  - `POST /api/v1/auth/register` — creates a `pending_verification` account and sends/records a verification token; duplicate addresses receive the same `202` response without modifying the account.
  - `POST /api/v1/auth/verify-email` — consumes a valid, unexpired token and activates the account.
  - `POST /api/v1/auth/login` — verifies the password with Argon2id and creates an opaque, revocable database-backed session; no tokens are returned in JSON.
  - `POST /api/v1/auth/logout` — requires authentication and CSRF validation, revokes the current session and clears cookies.
  - `GET /api/v1/auth/me` — returns the minimal identity of the authenticated user.
- Organisation lifecycle (`internal/organisation`, `internal/httpserver`):
  - `POST /api/v1/organisations` — authenticates via session and validates CSRF, canonicalises the slug, and creates the organisation plus its initial active `owner` membership atomically through `public.setu_create_organisation(text, text)` inside a transaction-scoped user context (`201`); duplicate slugs return `409`. The runtime role has no direct `INSERT`/`UPDATE`/`DELETE` privilege on tenant tables.
  - `GET /api/v1/organisations` — lists only active organisations in which the caller has an active membership, in deterministic order (empty `organisations` array when none).
  - `GET /api/v1/organisations` and `GET /api/v1/organisations/current` run under a transaction-local `setu.user_id` context. Context resolution validates the active membership first and only then sets the transaction-local `setu.organisation_id`; if that succeeds, the resolved organisation, membership ID and role are attached to the request context only (no organisation on the session).
  - Supports `owner`, `admin` and `member` roles with an active-owner invariant enforced at commit, including concurrent last-owner protection.
- Membership lifecycle and invitations (`internal/organisation`, `internal/httpserver`, migration `000005`):
  - Organisation-scoped endpoints (all require session + `X-Organisation-ID`; mutations require CSRF): `GET /api/v1/organisations/current/members`, `PATCH .../members/{id}/role`, `POST .../members/{id}/suspend`, `POST .../members/{id}/reactivate`, `DELETE .../members/{id}`, `POST .../ownership-transfer`, `GET/POST .../invitations` and `DELETE .../invitations/{id}`. `POST /api/v1/invitations/accept` requires an authenticated session + CSRF and no organisation header.
  - Any active member may list the member roster. Owners and admins manage members and invitations; admins cannot invite owners, manage owners, change their own role/status or promote anyone to owner; owners cannot demote/suspend/remove themselves and ownership moves only through atomic ownership transfer to one active non-owner member. The last active owner cannot be removed, suspended or demoted.
  - Invitations target a normalised email and role `admin` or `member` (never `owner`), store only a 32-byte SHA-256 hash of a 256-bit random token, expire after a configurable TTL (default 7 days, maximum 30 days), are single-use, and reissuing revokes the prior pending invitation for that organisation/email. Acceptance requires an authenticated, active, email-verified user whose email case-insensitively matches; unregistered people must register and verify first; no membership row is created before acceptance.
  - Invitation creation atomically inserts the invitation and an encrypted `invitation_outbox` row in one transaction using a versioned AES-256-GCM keyring (`SETU_OUTBOX_KEYRING_FILE`); no email is sent before commit. An in-process background worker using the dedicated `setu_worker` role claims due rows with `FOR UPDATE SKIP LOCKED`, decrypts and delivers through `InvitationSender` (development `FileInvitationSender` writes mode-`0600` JSON files in the verification outbox directory, with idempotent filenames keyed by the outbox row). Failed deliveries retry with exponential backoff (max 8 attempts); cancelled/revoked/expired/permanently-failed rows are crypto-shredded. **No production email provider exists** — without a sender, queued invitations remain undelivered rather than failing creation.
- Argon2id password hashing with embedded parameters, per-password random salts and a bounded concurrent-hashing capacity; opaque 256-bit session, CSRF and verification tokens stored only as SHA-256 hashes.
- Session cookies are `HttpOnly` and `SameSite=Lax` (plus `Secure` in production); CSRF uses a double-submit cookie tied to the session plus the `X-CSRF-Token` header.
- Fixed-window in-memory rate limits on login, registration and email verification (per process only; no Redis).
- Small `EmailSender` boundary with an `UnavailableSender` default and a development-only file outbox (`SETU_AUTH_DEV_EMAIL_DIR`). **No production email provider exists yet.**
- Explicit versioned SQL migration runner (`cmd/migrate`, using `golang-migrate` v4) with `up`, `down`, `version` and `force` commands.
- Migrations: `000001_baseline` (no schema objects), `000002_identity_and_organisations` (`users`, `organisations`, `organisation_memberships`), `000003_authentication` (`user_sessions`, `email_verification_tokens`), `000004_tenant_isolation_rls` (context helpers, RLS policies, `SECURITY DEFINER` helpers, runtime grants), `000005_membership_lifecycle_and_invitations`, `000006_invitation_timestamp_concurrency` and `000007_invitation_outbox` (durable encrypted invitation outbox, worker role and definer functions).
- Database-enforced tenant isolation foundation: separate non-owner runtime role `setu_runtime` with RLS enabled on `organisations`, `organisation_memberships` and `organisation_invitations`; transaction-local user/organisation context (`setu.user_id`, `setu.organisation_id`) set with parameterised `set_config(..., true)`; RLS policy helpers with fixed empty `search_path`; no RLS on global auth tables; membership, invitation and ownership operations run through narrow `SECURITY DEFINER` functions with empty `search_path`, fully qualified objects, revoked `PUBLIC` execute and runtime-only grants. Invitations use a composite tenant foreign key to memberships and are visible only to active owners/admins in matching organisation context; the runtime role has `SELECT`-only privileges on all three tenant tables. Verified cross-tenant denial, pool commit/rollback isolation, concurrent isolation, runtime role privilege restrictions and runtime HTTP flows in integration tests.
- Local PostgreSQL development container (`compose.yaml`), multi-stage non-root `Dockerfile`, explicit `Makefile` Compose targets and `.env.example` placeholder variables (P1.2).
- GitHub Actions CI (`.github/workflows/ci.yml`, P1.3 / P1.3.1) on pull requests targeting `main` or `setu-backend`, pushes to `main` and manual dispatch (`setu-backend` is the protected working branch; push CI and any future CD run on `main`): Go format/vet/unit/race/build gates, PostgreSQL 18 integration and race-integration tests under separate migration/runtime roles with no skipped tests, a disposable legacy-ownership upgrade fixture, Docker image build and `/health` smoke test with a **blocking** Trivy scan (`HIGH,CRITICAL`, fixed and unfixed), isolated Compose/Makefile target verification, pinned **blocking** `govulncheck` (exit `0` on Go `1.26.12`) and PR-only dependency review. No image publishing or deployment. See [Continuous integration](#continuous-integration).
- Unit tests for configuration, HTTP routing/auth/organisation/membership handlers, password hashing, token generation, validation, slug canonicalisation, role helpers, invitation TTL/email/role/token/delivery helpers, outbox encryption/keyring/worker configuration and error classification, rate limiting, auth config and email outbox behaviour, plus opt-in integration tests against a disposable PostgreSQL test database (schema, constraints, migration rollback, auth/session lifecycle, organisation creation/listing/context resolution, membership/invitation lifecycle, encrypted outbox atomicity/roles/state transitions/worker delivery/concurrency and fencing, permission matrix, token secrecy, concurrent acceptance/transfer/owner protection, tenant security, and end-to-end HTTP auth/organisation/membership/invitation flows).

### Planned capabilities (not implemented)

Everything in the table below is **planned only**. No code for these capabilities exists in this repository yet.

| Capability | Planned scope | Status |
| --- | --- | --- |
| Application connections | Connect external applications per organisation, manage connection health and credentials. | Planned — not implemented |
| Visual workflow builder | Browser-based canvas for building and editing workflows without code. | Planned — not implemented |
| Trigger and action management | Configure triggers (webhook, polling, schedule, manual) and actions against connected applications. | Planned — not implemented |
| Field mapping | Map and transform data fields between a trigger payload and action inputs. | Planned — not implemented |
| Workflow execution | Run workflows reliably when triggers fire, with durable state and execution IDs. | Planned — not implemented |
| Background processing | Execute workflows and long-running connector work asynchronously via workers and a job queue. | Planned — not implemented |
| Retry handling | Classify failures and retry transient errors with backoff; park unrecoverable runs for manual recovery. | Planned — not implemented |
| Execution history | Per-organisation history of runs and steps with status, timing and sanitised error details. | Planned — not implemented |
| Production email delivery | Real transactional email provider for verification and invitation messages (provider selection requires approval). | Planned — not implemented; development file outbox only |
| Organisation and user management | Organisation creation, listing, request-scoped organisation context, invitations, organisation switching, role management and complete tenant isolation. | Creation/listing/context implemented (P1.1d/P1.1e); membership lifecycle, invitations, role changes and ownership transfer implemented (P1.1f, RLS on the three tenant tables); organisation switching/deletion, business tenant tables and full isolation planned |

---

## Technology stack

| Layer | Technology | Status |
| --- | --- | --- |
| Backend language | Go (module targets Go 1.26.12) | **In use** |
| HTTP router | [Chi](https://github.com/go-chi/chi) v5 (`github.com/go-chi/chi/v5`) | **In use** |
| Logging | Standard library `log/slog` (JSON handler) | **In use** |
| Testing | Standard library `testing` and `net/http/httptest` | **In use** |
| Database | PostgreSQL 18 (required for native `uuidv7()`; local development pinned to 18) | **In use** — identity/organisation schema in `000002`, auth/session tables in `000003`, RLS/roles foundation in `000004`; wired into the API |
| Database driver | [`pgx`](https://github.com/jackc/pgx) v5 (`github.com/jackc/pgx/v5`) | **In use** — API pool/queries and migration driver |
| Database migrations | [`golang-migrate`](https://github.com/golang-migrate/migrate) v4 | **In use** — via `cmd/migrate` (baseline, identity/organisation, authentication and RLS/tenant-isolation schema) |
| Password hashing | [`golang.org/x/crypto`](https://pkg.go.dev/golang.org/x/crypto/argon2) Argon2id | **In use** — 64 MiB, 3 iterations, parallelism 2 |
| Job coordination and caching | Redis | Planned |
| Background workers | Go workers (same module) | Planned |
| Observability | OpenTelemetry, Prometheus | Planned |
| Frontend | Next.js, React, TypeScript, Tailwind CSS | Planned — `web/` is a placeholder only |

No ORM, Redis client, telemetry SDK or frontend tooling is installed. The direct third-party Go dependencies are Chi, pgx, golang-migrate and `golang.org/x/crypto`.

---

## Architecture overview

Setu is intended to be a **modular monolith**: a single Go codebase and deployable unit organised into modules with clear responsibilities, rather than a set of microservices. This keeps early development and operations simple while preserving boundaries that allow independent evolution later.

Proposed separation of responsibilities:

- **API layer** — HTTP transport, request validation, authentication and authorisation, organisation context, response formatting. No business logic.
- **Business logic** — organisations, users, connections, workflow definitions, trigger registration and execution orchestration. Owns domain rules and transaction boundaries.
- **Connectors** — isolated adapters per external application (Excel, TallyPrime, Zoho Inventory, …) implementing a common connector contract behind a registry. Cloud connectors call external APIs; the local connector communicates through a customer-installed agent.
- **Background execution** — workers that pick up trigger events and workflow runs from a queue, execute steps through connectors, persist execution state, apply retries and record results.
- **Platform** — configuration, structured logging, observability and shared process concerns.

Today only a thin slice exists: a single API process with a health endpoint, email/password authentication (registration, verification, login, logout, current user), organisation lifecycle endpoints (create, list, resolve `X-Organisation-ID`) and membership lifecycle/invitation endpoints (invite/revoke/accept, member listing, role change, suspend/reactivate/remove, ownership transfer) backed by PostgreSQL, plus the explicit migration command and the identity/organisation/auth/invitation schema. The schema supports global users, organisations, organisation-scoped memberships and invitations, opaque sessions and email verification tokens. Application middleware resolves organisation context per request, and PostgreSQL RLS on `organisations`/`organisation_memberships`/`organisation_invitations` enforces transaction-scoped user/organisation context for the restricted runtime role; membership and invitation writes use narrow `SECURITY DEFINER` functions. Organisation switching/deletion, tenant-scoped repositories for business tables, production email delivery, Redis, connectors, general-purpose workflow workers and application workflows are not implemented (the dedicated invitation outbox worker runs in-process). The full proposal, including multi-tenancy, execution reliability, security and the local connector agent, is documented in [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

---

## Repository structure

```text
setu/
├── cmd/
│   ├── api/
│   │   └── main.go              # API process entry point: config, signals, graceful shutdown
│   └── migrate/
│       └── main.go              # Explicit migration CLI: up, down, version, force
├── internal/
│   ├── config/                  # Environment-based configuration loading and validation
│   ├── httpserver/              # HTTP routes, auth/organisation handlers and middleware, server lifecycle
│   ├── auth/                    # Password hashing, tokens, auth/session service, config, email boundary
│   ├── organisation/            # Organisation/membership/invitation validation, services, context and invitation sender
│   └── platform/
│       ├── logger.go            # Structured JSON logging
│       └── database/            # PostgreSQL pool config/construction and migration wiring
├── migrations/
│   ├── 000001_baseline.up.sql   # Baseline migration (no schema objects)
│   ├── 000001_baseline.down.sql
│   ├── 000002_identity_and_organisations.up.sql   # users, organisations, memberships
│   ├── 000002_identity_and_organisations.down.sql
│   ├── 000003_authentication.up.sql   # user_sessions, email_verification_tokens
│   ├── 000003_authentication.down.sql
│   ├── 000004_tenant_isolation_rls.up.sql   # RLS policies, context/SECURITY DEFINER functions, runtime grants
│   ├── 000004_tenant_isolation_rls.down.sql
│   ├── 000005_membership_lifecycle_and_invitations.up.sql   # invitation table/RLS + membership/invitation functions
│   └── 000005_membership_lifecycle_and_invitations.down.sql
├── docs/
│   ├── PRODUCT.md               # Product brief: problem, market, hypotheses, MVP scope, discovery questions
│   ├── ARCHITECTURE.md          # Technical architecture proposal
│   ├── DATABASE.md              # PostgreSQL setup, pool usage, migrations, schema and tests
│   └── LOCAL_DEVELOPMENT.md     # Docker Compose/Colima local workflow, role bootstrap, tests and CI policy
├── scripts/
│   ├── bootstrap-local-db.sql   # Idempotent local role/schema-owner bootstrap (development only)
│   ├── create-test-db.sql       # Creates the disposable setu_test database for integration tests
│   ├── verify-compose-config.sh # Asserts Compose JSON credential/role/hardening invariants
│   └── verify-legacy-bootstrap.sh # Verifies pre-P1.2 ownership upgrade on a throwaway DB container
├── .github/
│   └── workflows/
│       └── ci.yml               # GitHub Actions CI quality, integration, Docker, Compose and security gates
├── web/
│   └── README.md                # Frontend placeholder — Next.js app not initialised yet
├── .dockerignore                # Build-context excludes (secrets, git, non-image files)
├── .editorconfig                # Editor formatting conventions
├── .env.example                 # Local development variable placeholders (copy to .env)
├── .gitignore                   # Ignored build artefacts, local secrets and tooling files
├── Dockerfile                   # Multi-stage static build; minimal non-root runtime image
├── Makefile                     # Convenience targets for the local Docker Compose workflow
├── compose.yaml                 # Local PostgreSQL, bootstrap, migration and API services
├── go.mod                       # Go module definition (`example.com/setu`)
├── go.sum                       # Go dependency checksums
└── README.md                    # This document
```

- `cmd/` holds executable entry points: `cmd/api` runs the API and `cmd/migrate` applies versioned migrations.
- `internal/` holds code private to this module. It is split by responsibility, not by layer-specific frameworks.
- `migrations/` holds versioned `.up.sql` / `.down.sql` migration files.
- `docs/` holds product and engineering documentation.
- `web/` is reserved for the future Next.js application. It contains no application code.

The Go module path `example.com/setu` is a temporary placeholder until the canonical repository location is established.

---

## Development setup

### Requirements

- **Go 1.26.12 or newer** (required by the `go` directive in `go.mod`). CI and `Dockerfile` pin **exactly `1.26.12`** (`GO_VERSION` and `golang:1.26.12-alpine3.24` build stage) so builds match the tested toolchain; use `go1.26.12` locally to reproduce CI at the toolchain level. The runtime stage stays on Alpine `3.22` and runs `apk upgrade --no-cache` so Alpine 3.22 OS security revisions are applied.
- `curl` (optional, for checking the health endpoint).
- **PostgreSQL 18** for the API, migrations and database integration tests: Docker with Compose (Docker Desktop, Colima or OrbStack) or a local PostgreSQL 18 instance.
- `make` (optional; wraps the Docker Compose commands).

The API requires `SETU_DATABASE_URL` for the restricted runtime role `setu_runtime` pointing at a reachable, migrated PostgreSQL 18 database; migration commands require a separate `SETU_MIGRATION_DATABASE_URL` for the schema-owning migration role `setu_migration`. The API does not run migrations itself, and there is no fallback between the two URLs. Redis, Node.js and an environment file are not required for host-side Go binaries (they do not load `.env`). The containerised workflow reads local settings from `.env` via Docker Compose. See [docs/LOCAL_DEVELOPMENT.md](docs/LOCAL_DEVELOPMENT.md) for the complete local guide.

### Run the containerised stack (Docker Compose / Colima)

The repository includes a multi-stage `Dockerfile` producing a minimal non-root runtime image (built with `golang:1.26.12-alpine3.24`; running on `alpine:3.22` with `apk upgrade` and CA certificates) with both `setu-api` and `setu-migrate`, and a local `compose.yaml` with PostgreSQL, idempotent role bootstrap, explicit migrations and the API. This is a local development setup, not production deployment infrastructure.

```sh
# With Colima (Docker Desktop/OrbStack work via their contexts)
colima start
docker context show   # expect: colima

cp .env.example .env
chmod 600 .env
# Replace the local-only URL-safe passwords in .env (for example: openssl rand -hex 24)

make build              # docker compose build
make db-up              # docker compose up -d postgres
make bootstrap          # docker compose run --rm bootstrap (idempotent; provisions roles)
make migrate ARGS="up"  # docker compose run --rm migrate up (explicit; never on API startup)
make api-up             # docker compose up -d api
make ps
curl -i http://127.0.0.1:8090/health
make logs               # docker compose logs -f api
```

- **Roles:** `POSTGRES_USER` is the local bootstrap/admin role used only by the PostgreSQL container and bootstrap script. The bootstrap script creates or updates the dedicated schema-owning `setu_migration` role and the restricted `setu_runtime` role (no superuser/createdb/createrole/inherit/replication/bypassrls; not a member of the migration role; owns no tables). It is safe to re-run and never runs migrations.
- **Credential separation:** the `api` container receives only the runtime URL (`SETU_DATABASE_URL` for `setu_runtime`). The `migrate` container receives only `SETU_MIGRATION_DATABASE_URL` for `setu_migration`. API/migration containers never receive `POSTGRES_PASSWORD` or each other's credentials.
- **Migrations are explicit:** run them through the `migrate` service or `go run ./cmd/migrate up` as above; never automatically at API startup. The API verifies the runtime role and fails fast if migrations are missing or if it is given a privileged role.
- **Stop safely:** `make stop` / `docker compose stop` keeps data; `make down` / `docker compose down` removes containers and network but keeps the named volume `setu_postgres_data`. **`docker compose down -v` deletes the local database volume and all local data — never use it as normal shutdown.** See [docs/LOCAL_DEVELOPMENT.md](docs/LOCAL_DEVELOPMENT.md) for persistence, reset, security notes and troubleshooting.

### Run the API directly with Go

After the local roles and migrated database exist (via the container workflow above or a local PostgreSQL 18 instance — see [PostgreSQL](#postgresql-local-development)), export both database URLs and run Go commands:

```sh
set -a; . ./.env; set +a
# For a local PostgreSQL outside Compose (or a host build), use the roles created by bootstrap:
export SETU_MIGRATION_DATABASE_URL="postgres://setu_migration:${SETU_MIGRATION_DB_PASSWORD}@localhost:${SETU_POSTGRES_PORT:-5432}/${POSTGRES_DB:-setu}?sslmode=disable"
export SETU_DATABASE_URL="postgres://setu_runtime:${SETU_RUNTIME_DB_PASSWORD}@localhost:${SETU_POSTGRES_PORT:-5432}/${POSTGRES_DB:-setu}?sslmode=disable"

go run ./cmd/migrate up
```

For local HTTP development (cookies must be non-`Secure` over plain HTTP and verification tokens need the development outbox):

```sh
SETU_ENV=development \
SETU_AUTH_COOKIE_SECURE=false \
SETU_AUTH_DEV_EMAIL_DIR=/tmp/setu-dev-email \
go run ./cmd/api
```

Or build and run a binary (ignored by Git via `/bin/`):

```sh
go build -o bin/setu-api ./cmd/api
./bin/setu-api
```

The server listens on `:8090` by default and writes structured JSON logs to stdout. Defaults are production-safe (`SETU_ENV=production`, secure cookies); production rejects insecure cookies and the development email outbox. With the default `UnavailableSender`/`UnavailableInvitationSender`, registration returns `503` and invitation creation succeeds but queued invitations cannot be delivered because no production email provider exists yet. A development registration or invitation writes a mode-`0600` JSON file containing the verification or invitation token into `SETU_AUTH_DEV_EMAIL_DIR` (the app creates the directory with mode `0700` if it does not exist; existing directories are left as-is); use the verification token with `POST /api/v1/auth/verify-email` and the invitation token with `POST /api/v1/invitations/accept`.

Verify the health endpoint:

```sh
curl -i http://localhost:8090/health
```

Expected response:

```http
HTTP/1.1 200 OK
Content-Type: application/json; charset=utf-8
...

{"status":"ok"}
```

Unknown routes return `404` with `{"error":"not found"}`; unsupported methods on an existing route return `405` with `{"error":"method not allowed"}`. All error responses use the same JSON shape.

Stop the server with `Ctrl+C`. The process handles `SIGINT` and `SIGTERM`: it stops accepting new connections, then drains in-flight requests for up to 10 seconds before exiting.

### Run tests

```sh
go test ./...
```

This runs unit tests only; database integration tests are excluded by a build tag and skip unless explicitly configured.

Race-enabled unit tests:

```sh
go test -race -count=1 ./...
```

To run the integration tests against the local containerised PostgreSQL (after `make bootstrap`), create the disposable `_test` database owned by `setu_migration` and run the tests with both disposable URLs:

```sh
make test-db
make test-integration
```

The equivalent manual step creates `setu_test` in the running container and runs Go with the migration and runtime test URLs:

```sh
docker compose exec -T postgres sh -c 'psql -U "$POSTGRES_USER" -d postgres -v ON_ERROR_STOP=1' < scripts/create-test-db.sql

set -a; . ./.env; set +a
SETU_TEST_DATABASE_URL="postgres://setu_migration:${SETU_MIGRATION_DB_PASSWORD}@localhost:${SETU_POSTGRES_PORT:-5432}/setu_test?sslmode=disable" \
SETU_TEST_RUNTIME_DATABASE_URL="postgres://setu_runtime:${SETU_RUNTIME_DB_PASSWORD}@localhost:${SETU_POSTGRES_PORT:-5432}/setu_test?sslmode=disable" \
  go test -tags=integration -count=1 ./internal/platform/database
```

For an existing local PostgreSQL 18 instance, create a disposable `_test` database owned by the migration role and use the same role split.

Integration tests are safe by design: both URLs must target the same database whose name ends in `_test`; they reset only the objects created by the tests (the migration state table, temporary probe tables, functions/policies and the six migrated tables including auth and invitation tables), and skip when test URLs are unset. Never point them at a shared or production database. They verify pool/migration behaviour, schema constraints and rollback, registration/verification/session lifecycle and concurrency, membership/invitation lifecycle and permission matrix, token secrecy, concurrent acceptance/transfer/last-owner protection, RLS/transaction-context isolation (including pool reuse and concurrency), runtime role privileges and denial, runtime auth/organisation/membership/invitation/CSRF HTTP flows, and an end-to-end HTTP auth flow. Do not run integration packages in parallel against the same test database. See [docs/DATABASE.md](docs/DATABASE.md) for details.

### Run Go vet

```sh
go vet ./...
go vet -tags integration ./...
```

### Formatting

```sh
gofmt -l .
```

A clean tree prints nothing. Run `gofmt -w .` to format files.

### Configuration

Configuration is read from environment variables. Invalid values fail fast with a clear error. Go binaries do not load `.env` files automatically.

**API (`cmd/api`):**

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `SETU_HTTP_ADDR` | No | `:8090` | TCP address the API listens on, in `host:port` form (for example `127.0.0.1:9000` or `:8090`). Must include a port. |

The API also loads the database variables below (failing fast if missing/invalid or if PostgreSQL is unreachable) and the authentication variables in the next table.

**Authentication (`cmd/api`, `internal/auth`):**

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `SETU_ENV` | No | `production` | `development` or `production`. Production requires secure cookies and rejects the development email outbox. |
| `SETU_AUTH_COOKIE_NAME` | No | `setu_session` | Session cookie name (1–48 letters, digits, `_` or `-`). The CSRF cookie is `<name>_csrf`. `__Host-`/`__Secure-` prefix rules are enforced. |
| `SETU_AUTH_COOKIE_DOMAIN` | No | empty (host-only) | Optional cookie `Domain`. Must be a valid domain; required to be empty for `__Host-` names. |
| `SETU_AUTH_COOKIE_SECURE` | No | `true` | Adds `Secure` to cookies. Must be `true` in production; set `false` only for local plain-HTTP development. |
| `SETU_AUTH_SESSION_TTL` | No | `24h` | Absolute session and cookie lifetime (Go duration, greater than zero). Sessions are not sliding. |
| `SETU_AUTH_VERIFICATION_TTL` | No | `24h` | Email verification token lifetime (Go duration, greater than zero). |
| `SETU_AUTH_DEV_EMAIL_DIR` | No | empty | Development-only file outbox directory for verification and invitation messages. Rejected when `SETU_ENV=production`. Creates the directory with mode `0700` if missing and writes mode-`0600` JSON files containing tokens; existing directories are not chmod-ed. Never use for production secrets. |
| `SETU_INVITATION_TTL` | No | `168h` (7 days) | Invitation token lifetime (Go duration, greater than zero and at most `720h`/30 days). The database functions enforce the same upper bound. |
| `SETU_WORKER_DATABASE_URL` | No (required for `SETU_ENV=production`) | empty | PostgreSQL URL for the restricted `setu_worker` role used by the invitation outbox worker; never falls back to the runtime or migration URL. |
| `SETU_OUTBOX_KEYRING_FILE` | No (required for `SETU_ENV=production`) | empty | Path to a versioned JSON keyring of 256-bit AES keys (`{"current":"k1","keys":{"k1":"<base64url 32 bytes>"}}`) with owner-only permissions (`mode & 0o077 == 0`). Used by the API to encrypt and the worker to decrypt invitation tokens; generate a local dev keyring with `scripts/generate-local-keyring.sh`. |
| `SETU_OUTBOX_KEY_VERSION`, `SETU_WORKER_POLL_INTERVAL`, `SETU_WORKER_LEASE_SECONDS`, `SETU_WORKER_BATCH_SIZE`, `SETU_WORKER_CONCURRENCY`, `SETU_WORKER_ID` | No | `current`, `1s`, `60`, `10`, `4`, hostname+PID | Optional outbox encryption version override and in-process worker tuning. Idle polling is fixed at 5s. |

**Database (`cmd/api`, `internal/platform/database` runtime pool):**

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `SETU_DATABASE_URL` | Yes (for `cmd/api`) | — | PostgreSQL connection URL (`postgres://` or `postgresql://`) for the restricted runtime role `setu_runtime`, with a host and database name, for example `postgres://setu_runtime:password@localhost:5432/setu?sslmode=disable`. `cmd/api` refuses privileged runtime roles. |
| `SETU_DATABASE_MAX_CONNS` | No | `10` | Maximum number of connections in the pool (whole number, at least `1`). |
| `SETU_DATABASE_MIN_CONNS` | No | `0` | Minimum number of connections kept in the pool (whole number, at least `0`, not greater than `SETU_DATABASE_MAX_CONNS`). |
| `SETU_DATABASE_MAX_CONN_LIFETIME` | No | `1h` | Maximum lifetime of a pooled connection, as a Go duration such as `30m` or `1h`. Must be greater than zero. |

**Migrations (`cmd/migrate`, `internal/platform/database` migration loader):**

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `SETU_MIGRATION_DATABASE_URL` | Yes (for `cmd/migrate`) | — | PostgreSQL connection URL for the schema-owning migration role (the role that creates tables, policies and functions). There is no fallback to `SETU_DATABASE_URL`. |

Database validation errors never include the connection URL or password. Unsupported URL schemes, missing host or database name, unknown connection parameters and invalid pool settings are rejected. The migration loader ignores the runtime pool variables; the runtime loader never reads `SETU_MIGRATION_DATABASE_URL`.

**Local Docker Compose stack (`compose.yaml`, read from `.env` by Docker Compose):**

| Variable | Default | Description |
| --- | --- | --- |
| `POSTGRES_USER` | `setu` | Local bootstrap/admin role created in the PostgreSQL container. Used only by PostgreSQL and the one-shot `bootstrap` service; not passed to the API or migration containers. |
| `POSTGRES_PASSWORD` | Required (no default) | Local-only password for the bootstrap/admin role. Never reuse a real credential. |
| `POSTGRES_DB` | `setu` | Database created in the container. |
| `SETU_POSTGRES_PORT` | `5432` | Host port (bound to `127.0.0.1`) mapped to PostgreSQL. Change it if `5432` is already in use. |
| `SETU_API_PORT` | `8090` | Host port (bound to `127.0.0.1`) mapped to the API container's port `8090`. |
| `SETU_MIGRATION_DB_PASSWORD` | Required (no default) | Local-only password for the schema-owning `setu_migration` role, used by `bootstrap` and the one-shot `migrate` service (never passed to the API). |
| `SETU_RUNTIME_DB_PASSWORD` | Required (no default) | Local-only password for the restricted `setu_runtime` role, used by `bootstrap` and the `api` service (never passed to the migration container). |
| `SETU_ENV`, `SETU_AUTH_COOKIE_SECURE`, `SETU_INVITATION_TTL` | `development`, `false`, `168h` | Local API overrides from `.env` for plain-HTTP development only. |
| `SETU_MIGRATION_DATABASE_URL`, `SETU_DATABASE_URL` | — | Host-side Go commands only; Compose builds in-container URLs using hostname `postgres`. |
| `SETU_POSTGRES_VOLUME`, `SETU_DEV_EMAIL_VOLUME` | `setu_postgres_data`, `setu_dev_email_data` | Explicit named-volume names. Override together with a non-default Compose project name (`COMPOSE_PROJECT`) and `COMPOSE_ENV_FILE` for isolated runs/CI so default volumes are never touched. |

These settings are for local development only. Use URL-safe local passwords (letters, digits, `-`, `_`) because Compose interpolates them into database URLs. `.env` is ignored by Git; keep it mode `0600`. Container credentials are local-only and visible to the local Docker daemon. Configuration for Redis, production secrets and telemetry will be added alongside those features and documented here.

### PostgreSQL (local development)

The API connects to PostgreSQL at startup; the database is also used by `cmd/migrate` and the integration tests. The local Compose stack is for development only and is not suitable for production.

1. Copy the template, restrict permissions and set local-only passwords in `.env` (ignored by Git). `POSTGRES_PASSWORD` is the local bootstrap/admin role password; `SETU_MIGRATION_DB_PASSWORD` and `SETU_RUNTIME_DB_PASSWORD` are for the dedicated schema-owning migration role and restricted runtime role. Keep `SETU_MIGRATION_DATABASE_URL` and `SETU_DATABASE_URL` in sync for host-side Go commands, and use URL-safe local-only values:

   ```sh
   cp .env.example .env
   chmod 600 .env
   # Replace placeholders; e.g. generate local values with: openssl rand -hex 24
   ```

2. Start Colima (or make another Docker context active) and start PostgreSQL 18 with Docker Compose:

   ```sh
   colima start
   docker context show   # expect: colima
   docker compose up -d postgres
   docker compose ps     # wait for (healthy)
   ```

   The container binds only to `127.0.0.1` and waits until `pg_isready` passes its health check. If host port `5432` is already occupied by another PostgreSQL instance, set `SETU_POSTGRES_PORT` in `.env` (for example `55432`) before starting Compose and use that port in host-side URLs.

3. Provision local roles idempotently with the one-shot bootstrap service. It creates/updates the dedicated `setu_migration` role (schema/database owner, owner of migrated objects) and the restricted `setu_runtime` role (not a member of the migration role, owns no tables, no superuser/createdb/createrole/inherit/replication/bypassrls), and transfers local public schema/object ownership to `setu_migration`. Passwords are read via environment variables and SQL-quoted by `psql`; no shell interpolation is used. Re-running is safe and updates role passwords from `.env`. It never runs migrations and never creates production roles.

   ```sh
   docker compose run --rm bootstrap   # or: make bootstrap
   ```

   `setu_runtime` must exist before `000004_tenant_isolation_rls` is applied because policies and grants reference it.

4. Apply migrations explicitly with the migration role (never on API startup):

   ```sh
   docker compose run --rm migrate up       # or: make migrate ARGS="up"
   docker compose run --rm migrate version  # or: make migrate ARGS="version"
   docker compose run --rm migrate down 1   # deliberate rollback; can remove data
   ```

   The `migrate` container receives only `SETU_MIGRATION_DATABASE_URL` (built from `setu_migration` credentials); the `api` container receives only `SETU_DATABASE_URL` (built from `setu_runtime` credentials). Migrations create the identity/organisation tables (`000002`), auth/session and verification-token tables (`000003`), RLS policies/context functions/runtime grants (`000004`), and the invitation table with membership/invitation functions and runtime grants (`000005`). Start the API with the runtime URL; `cmd/api` verifies that the connected role is restricted and fails fast otherwise. `down` runs the matching `.down.sql` files and can remove data; use it deliberately.

5. Start the API container (or run the Go API directly with exported env vars as above):

   ```sh
   docker compose up -d api   # or: make api-up
   curl -i http://127.0.0.1:8090/health
   docker compose logs -f api # or: make logs
   ```

Data lives in the named volume `setu_postgres_data` and survives ordinary restarts; development emails live in `setu_dev_email_data`:

- `docker compose stop` / `make stop` — stop containers, keep data.
- `docker compose down` / `make down` — remove containers and network, keep volumes.
- `docker compose down -v` — remove containers and **delete the local data volumes**. This destroys local database data; never use it as normal shutdown.

For a local PostgreSQL 18 instance outside Compose, create a migration role/owner database and `setu_runtime` with the same restrictions, then point the URLs at them. See [docs/DATABASE.md](docs/DATABASE.md) and [docs/LOCAL_DEVELOPMENT.md](docs/LOCAL_DEVELOPMENT.md) for migration commands, pool usage, integration tests, security notes and troubleshooting.

### Frontend

**Not yet implemented.** `web/` contains only a placeholder README. Next.js is planned for phase P5; no frontend setup, install or run commands exist yet.

---

## Continuous integration

CI is defined in [`.github/workflows/ci.yml`](.github/workflows/ci.yml) for GitHub-hosted `ubuntu-latest` runners and targets Go `1.26.12` with `actions/setup-go` module caching.

**Branch model:** `setu-backend` is the **working branch** and a **protected branch** (P1.3.1). Ordinary (non-admin) contributors cannot push directly to `setu-backend` — they must open a pull request into `setu-backend` with all six required CI checks passing on an up-to-date branch. The repository administrator (`MainakSen30`) retains direct push/merge access (`enforce_admins` is off). `main` is the **main/integration and release branch** and GitHub's default branch. `push`-triggered CI runs on `main` only (not on `setu-backend`), and any future CD / deployment / release automation must also trigger from `main` only (no CD exists yet).

Typical flow for contributors: push a feature branch, open a pull request into `setu-backend` (CI runs on the PR), then merge into `main` via PR (`setu-backend` → `main`) or fast-forward/merge `setu-backend` into `main`. Because `setu-backend` is protected and requires CI checks, `.github/workflows/ci.yml` runs `pull_request` workflows for both `main` and `setu-backend` (a PR workflow skipped by branch filtering stays `Pending` forever on GitHub and would block protected-branch merges). To run CI on `setu-backend` manually, trigger `gh workflow run ci.yml --ref setu-backend` or run the local gates in [docs/LOCAL_DEVELOPMENT.md](docs/LOCAL_DEVELOPMENT.md).

It triggers on:

- **Pull requests** targeting `main` or `setu-backend` (for example `setu-backend` → `main`, or contributor branch → `setu-backend`).
- **Pushes** to `main` (the repository's default branch on GitHub, verified via the remote API).
- **Manual runs** (`workflow_dispatch`) on any selected branch, including `setu-backend`.

Jobs (permissions default to read-only `contents: read`, checkout uses `persist-credentials: false`, and every external action is pinned to a full commit SHA; the repository also enforces `sha_pinning_required`):

| Job (check name) | Runs | What it checks |
| --- | --- | --- |
| `go-quality` (**Go quality gates**) | PR, push, manual | `go mod verify`, `gofmt -l .` clean, `go test -count=1 ./...`, `go test -race -count=1 ./...`, `go vet ./...`, `go vet -tags integration ./...`, builds of `./cmd/api` and `./cmd/migrate`. |
| `integration` (**PostgreSQL integration tests**) | PR, push, manual | Disposable `postgres:18-alpine` container with per-run random masked passwords and dynamic `127.0.0.1` port; bootstrap SQL (run twice) + `create-test-db.sql`; role-attribute/ownership assertions; explicit `cmd/migrate up` as `setu_migration`; `go test -tags integration -count=1 -v ./...` and `go test -race -tags integration -count=1 -v ./internal/platform/database` with any `--- SKIP` treated as failure; `scripts/verify-legacy-bootstrap.sh`; `if: always()` container cleanup. |
| `docker` (**Docker build and smoke test**) | PR, push, manual | Builds existing `Dockerfile` locally (never pushed); verifies UID/GID `10001:10001`, both binaries, no source/compiler, matching `migrations/`; runs one-shot `setu-migrate up` and non-root hardened `setu-api` on an isolated network against disposable PostgreSQL and checks `GET /health`; runs **blocking** Trivy (`HIGH,CRITICAL`, fixed and unfixed) and appends report to job summary under `if: always()`; `if: always()` cleanup. |
| `compose-make` (**Compose and Makefile verification**) | PR, push, manual | Checks rendered `docker compose --profile tools config` via `scripts/verify-compose-config.sh` (API/migration credential separation, no privileged mode/Docker socket/host networking, `127.0.0.1` bindings, hardening); checks default port/volume defaults separately; executes real Makefile targets (`build`, `db-up`, `bootstrap` twice, `migrate`, `api-up`, `/health`, `test-db`, `test-integration`, `stop`, `down`) in a unique `COMPOSE_PROJECT` with a temporary `COMPOSE_ENV_FILE`, random ports and unique volumes, never touching default volumes; scoped `if: always()` cleanup. |
| `govulncheck` (**Go vulnerability check**) | PR, push, manual | Installs `govulncheck@v1.11.0` (pinned). **Blocking:** exit `0` passes; any non-zero exit (exit `3` known reachable advisories, or exit `1`/other scanner, build, package-load or DB errors) **fails** the job. |
| `dependency-review` (**Dependency review**) | **Pull requests only** | SHA-pinned `actions/dependency-review-action`: fails on newly introduced `high`/`critical` vulnerabilities in `runtime` scope; license gating disabled (no license policy yet). Requires GitHub Dependency Graph (enabled on the repo). |

**Security policy summary (P1.3.1):** Go is pinned to `1.26.12` across `go.mod`, CI `GO_VERSION` and `Dockerfile` builder (`golang:1.26.12-alpine3.24`), and runtime `alpine:3.22` is upgraded with `apk upgrade --no-cache`. On this baseline `govulncheck@v1.11.0` exits **`0` (no vulnerabilities found)** — down from **24 reachable stdlib advisories** on Go `1.26.1` — and Trivy `0.70.0` reports **0 HIGH/CRITICAL** (and 0 MEDIUM/LOW in a full-severity local check), down from 13 Alpine HIGH and 28 Go stdlib HIGH per binary. Both `govulncheck` and Trivy are now **blocking** (Trivy blocks `HIGH,CRITICAL` whether fixed or unfixed; no suppressions). Scans never guarantee security. See [docs/LOCAL_DEVELOPMENT.md](docs/LOCAL_DEVELOPMENT.md#security-checks-thresholds-and-triage) for before/after details, remaining accepted risks and triage rules.

**Branch protection is enabled on `setu-backend` (P1.3.1, verified via GitHub API):** pull requests required, branches up to date, all six CI job names required (`Go quality gates`, `PostgreSQL integration tests`, `Docker build and smoke test`, `Compose and Makefile verification`, `Go vulnerability check`, `Dependency review`), force pushes and branch deletion blocked, `enforce_admins` off (non-admins get full enforcement and cannot bypass; admin is not locked out). **`main` branch protection is not enabled** (not requested in P1.3.1). Exact settings and `Dependency review` skipped-check analysis are in [docs/LOCAL_DEVELOPMENT.md](docs/LOCAL_DEVELOPMENT.md#branch-protection). **`web/` is a placeholder only — there is intentionally no frontend CI.**

---

## Engineering principles

- **Modular monolith before microservices.** Keep one codebase and one deployment unit with clear internal boundaries until real operational pressure justifies splitting anything.
- **Multi-tenant data isolation.** Every organisation's application data and credentials are strictly isolated. Tenant context comes from authenticated identity, is enforced in the data access layer, and is never trusted from client-supplied payloads.
- **Secure credential management.** External application credentials and OAuth tokens are encrypted at rest, accessed only when needed for execution, never logged, and never returned to clients. Least-privilege scopes only.
- **Idempotent workflow execution.** Executions have unique identifiers and idempotency keys so retries and duplicate trigger deliveries do not create duplicate records in connected applications.
- **Reliable background processing.** Work is persisted before acknowledgement, processed with leases and heartbeats, retried according to failure class, and parked for manual recovery when it cannot proceed. External delivery is at-least-once; connectors make effects idempotent.
- **Explicit error handling.** Errors are wrapped with context, classified where decisions depend on them, and never silently discarded. Configuration and startup failures fail fast.
- **Observability.** Structured logs, traces and metrics with correlation identifiers (request, organisation, execution) so failures can be diagnosed without reproducing them.
- **Automated testing.** Unit tests for domain logic and HTTP behaviour, integration tests against real PostgreSQL and Redis, and connector contract tests. Standard library testing first; no framework unless genuinely needed.
- **Production-grade security.** Encrypted transport, verified webhook signatures, tenant boundary tests, least-privilege access, audited credential use, and no direct public exposure of customer-local accounting software.

---

## Development roadmap

| Phase | Focus | Status |
| --- | --- | --- |
| **P0** | **Product discovery and validation.** Interview manufacturers in candidate segments; validate problem severity, workflows, buying process, willingness to pay and connector feasibility. Exit with an evidence-backed initial segment, workflow set and connector list. | In progress |
| **P1** | **Go backend foundation.** Repository scaffold, configuration, HTTP server, logging and graceful shutdown. PostgreSQL foundation, versioned migrations, identity/organisation schema, email/password authentication with session management, organisation creation/listing/context resolution, membership lifecycle/invitations, and RLS/role-based tenant isolation foundation are in place. P1.2 added the local Docker/Compose stack with separated database roles; P1.3 added GitHub Actions CI and automated quality gates; P1.3.1 patched Go to `1.26.12`, made govulncheck and Trivy blocking, and enabled branch protection on `setu-backend`. Next: production email provider and credential encryption foundation. | In progress (scaffold, PostgreSQL foundation, core schema, P1.1c authentication, P1.1d organisation lifecycle, P1.1e database tenant-isolation foundation, P1.1f membership lifecycle & invitations, P1.2 local Docker/Compose stack, P1.3 CI quality gates and P1.4b encrypted invitation outbox complete) |
| **P2** | **Initial application connectors.** Connector contract and registry, first cloud connectors (Excel, Zoho Inventory) with OAuth, connection testing and initial triggers/actions. | Not started |
| **P3** | **Workflow execution engine.** Workflow definitions and versioning, trigger management, field mapping, background workers, retries, failure classification, dead-letter handling, execution history and manual recovery. | Not started |
| **P4** | **Local Tally connector.** Go local connector agent with outbound secure connection, TallyPrime integration, enrolment and revocation, and an end-to-end Tally workflow. | Not started |
| **P5** | **Next.js application and visual workflow builder.** Initialise `web/`; onboarding, connection management, visual builder, field mapping UI and execution history dashboard. | Not started |
| **P6** | **Private beta and commercial launch.** Design-partner onboarding, security review, observability and alerting, billing, support processes, pricing and production hardening. | Not started |

---

## Project status

**Setu is currently in its initial scaffolding and product discovery stage.**

**It is not yet a production-ready integration platform.**

- No application integrations exist.
- No workflow execution, background processing, retries or execution history exist.
- PostgreSQL connection-pool, migration tooling, the identity/organisation schema (`users`, `organisations`, `organisation_memberships`) and authentication/session tables (`user_sessions`, `email_verification_tokens`) exist, and the API performs email/password registration, email verification, login, logout and current-user lookup with hashed passwords, hashed opaque session tokens, CSRF protection and in-process rate limits. It also supports creating an organisation with an initial active owner, listing the caller's active organisations and resolving an organisation context from `X-Organisation-ID`.
- There is no production email provider yet (registration fails safely with `503` unless the development file outbox is configured outside production; invitation delivery waits for a sender), no durable outbox for email verification (invitations do have an encrypted retryable outbox), no verification-resend or password-reset endpoints, and rate limits are per-process only. Organisation membership lifecycle and invitations (invite/list/revoke/accept, member listing, role change, suspend/reactivate/remove, ownership transfer) are implemented with database-enforced permissions and RLS on `organisations`, `organisation_memberships` and `organisation_invitations`, but organisation switching/deletion, tenant-scoped repositories for business tables, business-domain tables, Redis and frontend do not exist, so multi-tenancy is still incomplete: future tenant-owned tables still need policies and scoped repositories, and production security hardening/operations remain incomplete.
- GitHub Actions CI (P1.3 / P1.3.1) gates code quality, integration/RLS behaviour, Docker build/smoke and Compose/Makefile invariants and now **blocks** on govulncheck (exit `0` on Go `1.26.12`) and Trivy (`HIGH,CRITICAL`, fixed and unfixed). Branch protection is enabled on `setu-backend` (not on `main`), and there is no frontend CI (`web/` is a placeholder) and no image publishing or deployment. A pre-existing invitation-creation timestamp race (`organisation_invitations_revoked_check`) can intermittently fail concurrent-invitation tests and is deferred to a future migration phase.
- The market segments, ideal customer profile, workflows, MVP scope and connector choices in `docs/PRODUCT.md` are hypotheses awaiting validation.
- The architecture in `docs/ARCHITECTURE.md` is a proposal; only the minimal API foundation, PostgreSQL tooling and the core identity/organisation schema are implemented.

---

## Documentation

- [docs/PRODUCT.md](docs/PRODUCT.md) — product brief, customer hypotheses, MVP scope and discovery questions.
- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) — current auth implementation and proposed technical architecture, multi-tenancy, execution reliability, security and local connector design.
- [docs/DATABASE.md](docs/DATABASE.md) — PostgreSQL local setup, configuration, pool usage, migrations, schema (including auth tables), tests and troubleshooting.
- [docs/LOCAL_DEVELOPMENT.md](docs/LOCAL_DEVELOPMENT.md) — Docker Compose/Colima local workflow, role bootstrap, credential separation, persistence and tests.
- [web/README.md](web/README.md) — frontend placeholder and planned scope.
