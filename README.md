# Setu

**Connect. Automate. Grow.**

Setu is an India-first Integration Platform as a Service (iPaaS) for small and medium-sized manufacturing businesses. It connects the business applications manufacturers already use and automates the repetitive operational workflows between them — without replacing existing software or requiring custom integration development.

> **Project status: initial scaffolding and product discovery.**
> Setu is **not** yet a production-ready integration platform. The implemented software in this repository is a minimal Go API process with a health endpoint, PostgreSQL connection-pool and migration tooling that is not yet wired into the API, and the initial identity/organisation database schema (users, organisations and memberships) in migration `000002_identity_and_organisations`. Authentication, session management, tenant-scoped repositories, Row Level Security, connectors, workflow execution and every other planned capability described in this document are **not implemented**.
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

- Minimal Go HTTP API (`cmd/api`) using Chi. The API starts without any database configuration and does not connect to PostgreSQL.
- `GET /health` endpoint returning `{"status":"ok"}`.
- Environment-based configuration for the HTTP listen address.
- Structured JSON logging using `log/slog`.
- Graceful shutdown on `SIGINT` and `SIGTERM`.
- PostgreSQL connection-pool configuration and construction (`internal/platform/database`, using `pgx/v5`): environment-driven settings, validation, defaults, ping on connect and clean pool closure. It is **not wired into the API lifecycle** yet.
- Explicit versioned SQL migration runner (`cmd/migrate`, using `golang-migrate` v4) with `up`, `down`, `version` and `force` commands. Migrations never run on API startup.
- Initial baseline migration (`migrations/000001_baseline`), intentionally creating no business tables.
- Core identity and organisation schema (`migrations/000002_identity_and_organisations`): global `users`, `organisations` and organisation-scoped `organisation_memberships` with check constraints, indexes, restrictive foreign keys, composite tenant-key anchors and a deferred trigger that requires at least one active owner per organisation. There are no authentication endpoints, tenant repositories or API database wiring yet.
- Local PostgreSQL development container (`compose.yaml`) and `.env.example` placeholder variables.
- Unit tests for configuration, HTTP routing, database configuration and the migration CLI, plus opt-in integration tests against a disposable PostgreSQL test database (including schema, constraint, ownership-invariant and tenant-composite-key checks).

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
| Authentication and sessions | Registration, login, password hashing, email verification and session management. | Planned — not implemented |
| Organisation and user management | Organisation creation, invitations, organisation switching, role management and complete tenant isolation. | Schema foundation in migration `000002`; APIs, authentication and full isolation planned |

---

## Technology stack

| Layer | Technology | Status |
| --- | --- | --- |
| Backend language | Go (module targets Go 1.26.1) | **In use** |
| HTTP router | [Chi](https://github.com/go-chi/chi) v5 (`github.com/go-chi/chi/v5`) | **In use** |
| Logging | Standard library `log/slog` (JSON handler) | **In use** |
| Testing | Standard library `testing` and `net/http/httptest` | **In use** |
| Database | PostgreSQL 18 (required for native `uuidv7()`; local development pinned to 18) | **Foundation in use** — core identity/organisation schema in migration `000002`; not wired into the API; no authentication yet |
| Database driver | [`pgx`](https://github.com/jackc/pgx) v5 (`github.com/jackc/pgx/v5`) | **In use** — pool foundation; API does not import it yet |
| Database migrations | [`golang-migrate`](https://github.com/golang-migrate/migrate) v4 | **In use** — via `cmd/migrate` (baseline and identity/organisation schema) |
| Job coordination and caching | Redis | Planned |
| Background workers | Go workers (same module) | Planned |
| Observability | OpenTelemetry, Prometheus | Planned |
| Frontend | Next.js, React, TypeScript, Tailwind CSS | Planned — `web/` is a placeholder only |

No ORM, Redis client, telemetry SDK or frontend tooling is installed. The direct third-party Go dependencies are Chi, pgx and golang-migrate.

---

## Architecture overview

Setu is intended to be a **modular monolith**: a single Go codebase and deployable unit organised into modules with clear responsibilities, rather than a set of microservices. This keeps early development and operations simple while preserving boundaries that allow independent evolution later.

Proposed separation of responsibilities:

- **API layer** — HTTP transport, request validation, authentication and authorisation, organisation context, response formatting. No business logic.
- **Business logic** — organisations, users, connections, workflow definitions, trigger registration and execution orchestration. Owns domain rules and transaction boundaries.
- **Connectors** — isolated adapters per external application (Excel, TallyPrime, Zoho Inventory, …) implementing a common connector contract behind a registry. Cloud connectors call external APIs; the local connector communicates through a customer-installed agent.
- **Background execution** — workers that pick up trigger events and workflow runs from a queue, execute steps through connectors, persist execution state, apply retries and record results.
- **Platform** — configuration, structured logging, observability and shared process concerns.

Today only a thin slice exists: a single API process with a health endpoint, configuration and structured logging, plus a PostgreSQL foundation (connection-pool configuration/construction, an explicit migration command and the initial identity/organisation schema) that is not yet wired into the API. The schema supports global users, organisations and organisation-scoped memberships, but authentication, tenant-scoped repositories, Row Level Security, Redis, connectors, workers and application workflows are not implemented. The full proposal, including multi-tenancy, execution reliability, security and the local connector agent, is documented in [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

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
│   ├── httpserver/              # HTTP routes, middleware, handlers and server lifecycle
│   └── platform/
│       ├── logger.go            # Structured JSON logging
│       └── database/            # PostgreSQL pool config/construction and migration wiring
├── migrations/
│   ├── 000001_baseline.up.sql   # Baseline migration (no schema objects)
│   ├── 000001_baseline.down.sql
│   ├── 000002_identity_and_organisations.up.sql   # users, organisations, memberships
│   └── 000002_identity_and_organisations.down.sql
├── docs/
│   ├── PRODUCT.md               # Product brief: problem, market, hypotheses, MVP scope, discovery questions
│   ├── ARCHITECTURE.md          # Technical architecture proposal
│   └── DATABASE.md              # PostgreSQL setup, pool usage, migrations, schema and tests
├── web/
│   └── README.md                # Frontend placeholder — Next.js app not initialised yet
├── .editorconfig                # Editor formatting conventions
├── .env.example                 # Local development variable placeholders (copy to .env)
├── .gitignore                   # Ignored build artefacts, local secrets and tooling files
├── compose.yaml                 # Local PostgreSQL container (development only)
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

- **Go 1.26.1 or newer** (required by the `go` directive in `go.mod`).
- `curl` (optional, for checking the health endpoint).
- For PostgreSQL work only (migrations and integration tests): Docker with Compose (Docker Desktop, Colima or OrbStack) or a local PostgreSQL 18 instance.

The API server requires no database, Redis, Node.js or environment file. PostgreSQL is optional for normal API development and is needed only to run migrations or integration tests.

### Run the API

During development:

```sh
go run ./cmd/api
```

Or build and run a binary (ignored by Git via `/bin/`):

```sh
go build -o bin/setu-api ./cmd/api
./bin/setu-api
```

The server listens on `:8090` by default and writes structured JSON logs to stdout.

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

To run the integration tests, create a disposable PostgreSQL database whose name ends in `_test`, for example `setu_test`, then:

```sh
SETU_TEST_DATABASE_URL='postgres://setu:replace-with-local-password@localhost:5432/setu_test?sslmode=disable' \
  go test -tags=integration ./...
```

Integration tests are safe by design: they refuse URLs whose database name does not end in `_test`, only reset and drop the objects created by the tests (the migration state table, temporary probe tables and the three migrated core tables), and skip when `SETU_TEST_DATABASE_URL` is unset. Never point them at a shared or production database. They verify pool/migration behaviour plus schema constraints, integrity, multi-organisation membership, owner-invariant enforcement and tenant composite foreign keys. See [docs/DATABASE.md](docs/DATABASE.md) for details.

### Run Go vet

```sh
go vet ./...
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

The API does not read any database variable yet.

**Database tooling (`cmd/migrate`, `internal/platform/database`):**

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `SETU_DATABASE_URL` | Yes, for migrations and database code | — | PostgreSQL connection URL (`postgres://` or `postgresql://`) with a host and database name, for example `postgres://setu:password@localhost:5432/setu?sslmode=disable`. |
| `SETU_DATABASE_MAX_CONNS` | No | `10` | Maximum number of connections in the pool (whole number, at least `1`). |
| `SETU_DATABASE_MIN_CONNS` | No | `0` | Minimum number of connections kept in the pool (whole number, at least `0`, not greater than `SETU_DATABASE_MAX_CONNS`). |
| `SETU_DATABASE_MAX_CONN_LIFETIME` | No | `1h` | Maximum lifetime of a pooled connection, as a Go duration such as `30m` or `1h`. Must be greater than zero. |

Database validation errors never include the connection URL or password. Unsupported URL schemes, missing host or database name, unknown connection parameters and invalid pool settings are rejected.

**Local PostgreSQL container (`compose.yaml`, read from `.env` by Docker Compose):**

| Variable | Default | Description |
| --- | --- | --- |
| `POSTGRES_USER` | `setu` | Database role created in the container. |
| `POSTGRES_PASSWORD` | Required (no default) | Role password. Set a local-only value in `.env`; never reuse a real credential. |
| `POSTGRES_DB` | `setu` | Database created in the container. |
| `SETU_POSTGRES_PORT` | `5432` | Host port (bound to `127.0.0.1`) mapped to PostgreSQL. Change it if `5432` is already in use. |

These settings are for local development only. Configuration for Redis, secrets and telemetry will be added alongside those features and documented here.

### PostgreSQL (local development)

The API does not connect to PostgreSQL yet; the database is used by `cmd/migrate` and the integration tests. The local container is for development only and is not suitable for production.

1. Copy the template and set a local-only password in `.env` (ignored by Git):

   ```sh
   cp .env.example .env
   # Edit POSTGRES_PASSWORD in .env and keep SETU_DATABASE_URL in sync.
   ```

2. Start PostgreSQL 18 with Docker Compose (Docker Desktop, Colima or OrbStack). With Colima, run `colima start` first:

   ```sh
   docker compose up -d
   docker compose ps
   ```

3. Export the connection URL in your shell. Go binaries do not read `.env`:

   ```sh
   set -a; . ./.env; set +a
   export SETU_DATABASE_URL="postgres://${POSTGRES_USER}:${POSTGRES_PASSWORD}@localhost:${SETU_POSTGRES_PORT}/${POSTGRES_DB}?sslmode=disable"
   ```

   If `5432` is already used by another PostgreSQL (for example a local Homebrew install), set `SETU_POSTGRES_PORT` to another port such as `55432` in `.env` before starting Compose. The container binds only to `127.0.0.1`.

4. Apply migrations explicitly (never on API startup):

   ```sh
   go run ./cmd/migrate up
   go run ./cmd/migrate version
   go run ./cmd/migrate down 1
   ```

   Applying migrations creates the core tables from migration `000002_identity_and_organisations`. The API still does not read or use them. `down` runs the matching `.down.sql` files and can remove data; use it deliberately.

Data lives in the named volume `setu_postgres_data` and survives container restarts:

- `docker compose stop` — stop the container, keep data.
- `docker compose down` — remove the container and network, keep data.
- `docker compose down -v` — remove the container and delete the local data volume (local development only).

See [docs/DATABASE.md](docs/DATABASE.md) for migration commands, pool usage, integration tests and troubleshooting.

### Frontend

**Not yet implemented.** `web/` contains only a placeholder README. Next.js is planned for phase P5; no frontend setup, install or run commands exist yet.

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
| **P1** | **Go backend foundation.** Repository scaffold, configuration, HTTP server, logging and graceful shutdown. PostgreSQL connection-pool foundation, versioned migrations and the core identity/organisation schema are in place. Next: authentication and session management, wire the pool into the API, credential encryption foundation, CI. | In progress (scaffold, PostgreSQL foundation and core identity/organisation schema complete) |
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
- PostgreSQL connection-pool and migration tooling exists, and migration `000002` creates the core `users`, `organisations` and `organisation_memberships` tables with integrity constraints and an active-owner invariant. The API is not wired to PostgreSQL; authentication, sessions, tenant-scoped repositories, Row Level Security, business-domain tables, Redis and frontend do not exist, so multi-tenancy is a schema foundation rather than complete enforcement.
- The market segments, ideal customer profile, workflows, MVP scope and connector choices in `docs/PRODUCT.md` are hypotheses awaiting validation.
- The architecture in `docs/ARCHITECTURE.md` is a proposal; only the minimal API foundation, PostgreSQL tooling and the core identity/organisation schema are implemented.

---

## Documentation

- [docs/PRODUCT.md](docs/PRODUCT.md) — product brief, customer hypotheses, MVP scope and discovery questions.
- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) — proposed technical architecture, multi-tenancy, execution reliability, security and local connector design.
- [docs/DATABASE.md](docs/DATABASE.md) — PostgreSQL local setup, configuration, pool usage, migrations, core schema, tests and troubleshooting.
- [web/README.md](web/README.md) — frontend placeholder and planned scope.
