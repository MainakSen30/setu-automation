# Setu

**Connect. Automate. Grow.**

Setu is an India-first Integration Platform as a Service (iPaaS) for small and medium-sized manufacturing businesses. It connects the business applications manufacturers already use and automates the repetitive operational workflows between them — without replacing existing software or requiring custom integration development.

> **Project status: initial scaffolding and product discovery.**
> Setu is **not** yet a production-ready integration platform. The only implemented software in this repository is a minimal Go API process with a health endpoint. Application connectors, workflow execution and every other planned capability described in this document are **not implemented**.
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

### Implemented in this scaffold

- Minimal Go HTTP API (`cmd/api`) using Chi.
- `GET /health` endpoint returning `{"status":"ok"}`.
- Environment-based configuration for the HTTP listen address.
- Structured JSON logging using `log/slog`.
- Graceful shutdown on `SIGINT` and `SIGTERM`.
- Unit tests for configuration loading and HTTP routing.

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
| Organisation and user management | Organisations, users, memberships and roles, with strict tenant isolation. | Planned — not implemented |

---

## Technology stack

| Layer | Technology | Status |
| --- | --- | --- |
| Backend language | Go (module targets Go 1.26.1) | **In use** |
| HTTP router | [Chi](https://github.com/go-chi/chi) v5 (`github.com/go-chi/chi/v5`) | **In use** |
| Logging | Standard library `log/slog` (JSON handler) | **In use** |
| Testing | Standard library `testing` and `net/http/httptest` | **In use** |
| Database | PostgreSQL | Selected direction — not integrated yet |
| Database driver | `pgx` | Selected direction — dependency not added yet |
| Job coordination and caching | Redis | Planned |
| Background workers | Go workers (same module) | Planned |
| Observability | OpenTelemetry, Prometheus | Planned |
| Frontend | Next.js, React, TypeScript, Tailwind CSS | Planned — `web/` is a placeholder only |

No database driver, Redis client, telemetry SDK or frontend tooling is installed. The only third-party Go dependency is Chi.

---

## Architecture overview

Setu is intended to be a **modular monolith**: a single Go codebase and deployable unit organised into modules with clear responsibilities, rather than a set of microservices. This keeps early development and operations simple while preserving boundaries that allow independent evolution later.

Proposed separation of responsibilities:

- **API layer** — HTTP transport, request validation, authentication and authorisation, organisation context, response formatting. No business logic.
- **Business logic** — organisations, users, connections, workflow definitions, trigger registration and execution orchestration. Owns domain rules and transaction boundaries.
- **Connectors** — isolated adapters per external application (Excel, TallyPrime, Zoho Inventory, …) implementing a common connector contract behind a registry. Cloud connectors call external APIs; the local connector communicates through a customer-installed agent.
- **Background execution** — workers that pick up trigger events and workflow runs from a queue, execute steps through connectors, persist execution state, apply retries and record results.
- **Platform** — configuration, structured logging, observability and shared process concerns.

Today only a thin slice exists: a single API process with a health endpoint, configuration and structured logging. Database, Redis, connectors, workers and tenancy are not implemented. The full proposal, including multi-tenancy, execution reliability, security and the local connector agent, is documented in [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

---

## Repository structure

```text
setu/
├── cmd/
│   └── api/
│       └── main.go              # API process entry point: config, signals, graceful shutdown
├── internal/
│   ├── config/                  # Environment-based configuration loading and validation
│   ├── httpserver/              # HTTP routes, middleware, handlers and server lifecycle
│   └── platform/                # Shared process-level building blocks (structured logging)
├── docs/
│   ├── PRODUCT.md               # Product brief: problem, market, hypotheses, MVP scope, discovery questions
│   └── ARCHITECTURE.md          # Technical architecture proposal
├── web/
│   └── README.md                # Frontend placeholder — Next.js app not initialised yet
├── .editorconfig                # Editor formatting conventions
├── .gitignore                   # Ignored build artefacts, local secrets and tooling files
├── go.mod                       # Go module definition (`example.com/setu`)
├── go.sum                       # Go dependency checksums
└── README.md                    # This document
```

- `cmd/` holds executable entry points. Only `cmd/api` exists today.
- `internal/` holds code private to this module. It is split by responsibility, not by layer-specific frameworks.
- `docs/` holds product and engineering documentation.
- `web/` is reserved for the future Next.js application. It contains no application code.

The Go module path `example.com/setu` is a temporary placeholder until the canonical repository location is established.

---

## Development setup

### Requirements

- **Go 1.26.1 or newer** (required by the `go` directive in `go.mod`).
- `curl` (optional, for checking the health endpoint).

No database, Redis, Node.js or other runtime is required. There are no environment files to create.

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

Configuration is read from environment variables at startup. Invalid values fail fast with a clear error.

| Variable | Required | Default | Description |
| --- | --- | --- | --- |
| `SETU_HTTP_ADDR` | No | `:8090` | TCP address the API listens on, in `host:port` form (for example `127.0.0.1:9000` or `:8090`). Must include a port. |

There are no other environment variables yet. Configuration for databases, Redis, secrets and telemetry will be added alongside those features and documented here.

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
| **P1** | **Go backend foundation.** Repository scaffold, configuration, HTTP server, logging and graceful shutdown (this repository). Next: PostgreSQL connectivity and migrations, organisation/user/membership model, authentication, credential encryption foundation, CI. | In progress (scaffold complete) |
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
- No database, Redis, authentication, multi-tenancy or frontend exist.
- The market segments, ideal customer profile, workflows, MVP scope and connector choices in `docs/PRODUCT.md` are hypotheses awaiting validation.
- The architecture in `docs/ARCHITECTURE.md` is a proposal; only the minimal API foundation is implemented.

---

## Documentation

- [docs/PRODUCT.md](docs/PRODUCT.md) — product brief, customer hypotheses, MVP scope and discovery questions.
- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) — proposed technical architecture, multi-tenancy, execution reliability, security and local connector design.
- [web/README.md](web/README.md) — frontend placeholder and planned scope.
