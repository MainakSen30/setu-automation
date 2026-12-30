# Setu — Architecture Proposal

**Status:** Proposal for the initial engineering foundation. Only the implemented slice described in [Current state](#2-current-state-implemented) exists today: a Go API backed by PostgreSQL, the identity/organisation schema, P1.1c email/password authentication with opaque sessions and email verification tokens, P1.1d organisation creation/listing plus request-scoped membership resolution, and P1.1e transaction-scoped context, Row Level Security on the existing tenant tables and separate migration/runtime database roles. Tenant-scoped repositories for business tables, workflow execution and the rest of the design below are proposed, not implemented.

**Related documents:** [README.md](../README.md) · [docs/PRODUCT.md](PRODUCT.md)

---

## 1. Context and goals

Setu is an India-first integration and workflow automation platform for small and medium-sized manufacturers. It connects existing business applications (initially candidate connectors for Microsoft Excel, TallyPrime and Zoho Inventory) and automates data movement between them.

The architecture aims to support:

- **Clean modular boundaries** so the system can evolve without a rewrite.
- **Strict multi-tenant isolation** of application data and credentials.
- **Reliable, idempotent workflow execution** with visible failures and safe recovery.
- **Extensible connectors**, including cloud APIs and customer-local software.
- **Security-first operation**, particularly around credentials and customer networks.
- **Operability**: structured logs, metrics, traces and health signals from the start.

Guiding constraint: **modular monolith before microservices**. One Go module, one repository, clear internal packages, and separate process roles (API and workers) only where runtime characteristics require it. No unnecessary abstractions.

---

## 2. Current state (implemented)

The repository currently contains a minimal, runnable Go API:

| Component | Location | Responsibility today |
| --- | --- | --- |
| API entry point | `cmd/api/main.go` | Loads HTTP, auth and runtime database configuration, opens and pings the runtime PostgreSQL pool, verifies the restricted runtime role, selects the email sender, wires the auth and organisation services and HTTP server, listens for `SIGINT`/`SIGTERM`, runs graceful shutdown and closes the pool. |
| Configuration | `internal/config`, `internal/auth`, `internal/organisation` | Loads and validates `SETU_HTTP_ADDR` (default `:8090`), the `SETU_ENV` / `SETU_AUTH_*` authentication settings and `SETU_INVITATION_TTL`. |
| HTTP server | `internal/httpserver` | Chi router, request ID, structured request logging, panic recovery, JSON error responses, `GET /health`, auth and organisation endpoints, authentication/CSRF/organisation-context middleware, in-process rate limiters, server timeouts, graceful shutdown. |
| Authentication | `internal/auth` | Argon2id password hashing, 256-bit opaque token generation, registration/verification/login/session/revocation service, cookie/CSRF config and email sender boundary. |
| Organisations | `internal/organisation` | Organisation validation/creation/listing/context, membership lifecycle (role change, suspend/reactivate/remove, ownership transfer), invitations (create/list/revoke/accept), token/email helpers, AES-256-GCM outbox encryption/keyring, invitation delivery boundary, in-process outbox worker and context carrier. |
| Platform | `internal/platform` | Structured JSON logger built on `log/slog`. |
| Database foundation | `internal/platform/database` | Environment-driven runtime/migration PostgreSQL config and validation (`SETU_DATABASE_URL` runtime pool; `SETU_MIGRATION_DATABASE_URL` migration CLI only; credentials redacted from errors), `pgxpool` construction with ping-on-connect and clean `Close`, migrator wiring, transaction-scoped user/organisation context helpers, and runtime-role verification. |
| Migration CLI | `cmd/migrate` | Explicit `up [N]`, `down N`, `version` and `force VERSION` commands using golang-migrate with the schema-owning migration URL. Never run on API startup. |
| Migrations | `migrations/` | Versioned `.up.sql` / `.down.sql` files. `000001_baseline` creates no objects; `000002_identity_and_organisations` creates `users`, `organisations`, `organisation_memberships`; `000003_authentication` creates `user_sessions` and `email_verification_tokens`; `000004_tenant_isolation_rls` adds RLS policies, context/SECURITY DEFINER functions and runtime grants; `000005_membership_lifecycle_and_invitations` adds `organisation_invitations` (RLS, composite tenant FK, pending-per-email index) and membership/invitation `SECURITY DEFINER` functions; `000006_invitation_timestamp_concurrency` replaces transaction-start `now()` with lock-aware `clock_timestamp()` in the three invitation mutation functions. |
| Container image | `Dockerfile`, `.dockerignore` | Multi-stage static build (`CGO_ENABLED=0`) with Go `1.26.12` (`golang:1.26.12-alpine3.24` build stage — official Go `1.26.12` images publish Alpine `3.24`/`3.25` variants only, no `alpine3.22` tag) of `cmd/api` and `cmd/migrate` with `go mod download && go mod verify`; minimal Alpine `3.22` runtime (`alpine:3.22`, minor unchanged) with `apk upgrade --no-cache` for Alpine 3.22 OS security revisions, CA certificates, migrations and non-root UID/GID `10001`, no build tooling or source tree. Local/dev image, not a production deployment claim. |
| Local development stack | `compose.yaml`, `scripts/bootstrap-local-db.sql`, `scripts/create-test-db.sql`, `Makefile`, `.env.example`, `docs/LOCAL_DEVELOPMENT.md` | PostgreSQL 18 container with named volumes and health check; idempotent one-shot role bootstrap (dedicated schema-owning `setu_migration` + restricted `setu_runtime`); explicit one-shot migration service; API service with health check, non-root/read-only/cap-drop/no-new-privileges hardening and local-only port binding. API receives only runtime credentials; migration command only migration credentials. Development only, Colima-compatible; volume names can be overridden for isolated runs. |
| Continuous integration | `.github/workflows/ci.yml`, `scripts/verify-compose-config.sh`, `scripts/verify-legacy-bootstrap.sh` | GitHub Actions (`ubuntu-latest`, Go `1.26.12`, read-only `contents: read` token, SHA-pinned actions, `persist-credentials: false`) on PRs targeting `main` or `setu-backend`, pushes to `main` and manual dispatch (`setu-backend` is the protected working branch; push CI and future CD belong on `main`): gofmt/vet/unit/race/build gates; disposable PostgreSQL 18 integration + race integration tests with separate `setu_migration`/`setu_runtime` roles and no skipped tests; legacy ownership fixture; Docker build/non-root/migrations/`/health` smoke test + **blocking** Trivy scan (`HIGH,CRITICAL`, fixed and unfixed); isolated Compose/Makefile target verification with per-run credentials, ports and volumes; pinned **blocking** `govulncheck` (exit `0` required, clean on Go `1.26.12`) and PR-only dependency review. Branch protection on `setu-backend` requires PRs and all six checks from non-admins. No image publishing, deployment or frontend CI. |

Explicitly **not present**: production email delivery, general-purpose workflow outbox / background job queue (the dedicated encrypted invitation outbox worker runs in-process), organisation switching/deletion endpoints, verification-resend and password-reset endpoints, tenant-scoped repositories for business data, business-domain tables (connections, credentials, workflows, triggers, executions, audit) and RLS policies for future business tables, Redis, general-purpose queues, connectors, workflow engine, general-purpose background workers, telemetry exporters, local agent, frontend, production deployment automation, orchestrators (Kubernetes), CI/CD deployment pipelines, production secret management and production-hardened container operations. Organisation context is resolved per request in application middleware and applied as a transaction-local PostgreSQL setting; it is never stored in sessions. RLS protects the three existing tenant tables (`organisations`, `organisation_memberships`, `organisation_invitations`); database-enforced isolation for future business tables and complete production hardening are not implemented.

The current request path is:

```text
client → httpserver (middleware) → GET /health → {"status":"ok"}
client → httpserver → POST /api/v1/auth/{register,verify-email,login,logout}
client → httpserver (requireAuth [+ requireCSRF on logout]) → GET /api/v1/auth/me
```

Additional current request paths (P1.1f):

```text
session + X-Organisation-ID [- + CSRF on mutations] → /api/v1/organisations/current/{members,invitations,ownership-transfer}
session + CSRF → POST /api/v1/invitations/accept (no organisation header)
```

The database paths are:

```text
cmd/api → internal/platform/database (config + pool) → PostgreSQL
cmd/migrate → internal/platform/database (config + migrator) → PostgreSQL
```

**Authentication and session management (implemented in P1.1c; see [DATABASE.md](DATABASE.md) for SQL details):**

| Endpoint | Auth / CSRF | Behaviour |
| --- | --- | --- |
| `POST /api/v1/auth/register` | Public | Accepts `email`, `display_name` and `password`; creates a `pending_verification` user with an Argon2id hash and a verification token, then returns `202 {"status":"verification_pending"}`. Duplicate case-insensitive email returns the same `202` without changing the account or sending a token. Validation `400`, email unavailable `503`, hashing capacity busy `503`. |
| `POST /api/v1/auth/verify-email` | Public | Accepts `token`; atomically consumes a valid unexpired token and activates the user (`204`). Invalid, expired, consumed or superseded tokens return `400` with one generic message. |
| `POST /api/v1/auth/login` | Public | Accepts `email` and `password`; invalid credentials return `401` with one generic message (unknown email and wrong password do comparable Argon2id work). Valid credentials for a pending/suspended/disabled account return `403 {"error":"account is not active"}` only after password verification. Success returns `200 {"user":{...}}` and sets session + CSRF cookies; raw tokens never appear in JSON. |
| `POST /api/v1/auth/logout` | Session + CSRF | Revokes the current session, clears both cookies and returns `204`. Missing/invalid session `401`; CSRF failure `403`. |
| `GET /api/v1/auth/me` | Session | Returns `{id, email, display_name, status, email_verified}` for a live session of an active, verified user, or generic `401`. |

- **Password hashing:** Argon2id via `golang.org/x/crypto/argon2` with fixed default parameters `m=65536` KiB (64 MiB), `t=3`, `p=2`, 16-byte random salt and 32-byte key, encoded as PHC `$argon2id$v=19$m=65536,t=3,p=2$salt$hash`. Hash decoding validates bounded parameter ranges and compares in constant time; logs never contain passwords, hashes or tokens. Concurrent derivations are capped at 4 (roughly 256 MiB peak hashing memory), returning `ErrPasswordHashingBusy` → HTTP `503`.
- **Registration input rules:** email is trimmed, case preserved and shape/length checked (maximum 254 characters); display name is trimmed (non-empty, maximum 200 characters); new passwords are 12–128 characters (and at most 512 bytes), not whitespace-only. Registration returns `503` if no email sender is available, rather than creating an unreachable account.
- **Verification token lifecycle:** 32 random bytes encoded as 43-character base64url; only its SHA-256 hash and 32-byte length are stored. Default TTL 24h. Verification locks the user row and consumes the token and activates the user atomically, so concurrent verification attempts yield exactly one success. Only an unexpired, unconsumed token works. Reissuing via internal `IssueEmailVerificationToken` deletes all prior unconsumed tokens for that user in the same transaction (enforced by a partial unique index allowing at most one unconsumed token per user); there is no HTTP resend endpoint yet. Failed attempts do not consume valid tokens.
- **Opaque sessions:** login generates 32 random bytes as base64url (43 characters) for the session token and a separate token for CSRF, storing only their SHA-256 hashes (32 bytes) in `user_sessions`. Session lifetime is absolute (default 24h via `SETU_AUTH_SESSION_TTL`), not sliding. Each request checks the hash, expiry, revocation and user status/verification; `last_used_at` is refreshed at most once per 5 minutes using database time. Logout marks one session revoked; internal `RevokeAllSessions` revokes all active sessions for a user. Sessions belong to the global user only; there is no organisation or role context yet.
- **Cookies and CSRF:** session cookie is `HttpOnly`, `SameSite=Lax`, `Path=/`, `Secure` by default and mandatory in production, optional `Domain`, with explicit `Expires`/`Max-Age` matching session expiry. The CSRF cookie (`<session cookie name>_csrf`) is intentionally readable by the browser (not `HttpOnly`) and shares the same attributes. State-changing authenticated requests require the double-submit pair plus server-side validation: `X-CSRF-Token` header must equal the CSRF cookie and match the hash bound to the active, unrevoked, unexpired session of an active user. Auth routes send `Cache-Control: no-store`.
- **Rate limits:** fixed-window, in-memory, per process: login 20/IP and 10/email per 15 minutes; registration 10/IP per hour; verification 30/IP per 15 minutes. Exceeding a limit returns `429` with `Retry-After`. Client IP is derived from `RemoteAddr` only (proxy headers are not trusted) and limits reset on restart or differ across replicas.
- **Email delivery boundary:** `EmailSender` with `Available()` and `SendVerification(ctx, msg)`. Default `UnavailableSender` fails registration with `503`. `FileSender` (development only, rejected in production) writes mode-`0600` JSON files containing the verification token into the configured directory (created with mode `0700` if missing; existing directories are left as-is) for manual inspection. **No production provider is implemented; selecting one requires approval.**
- **Trust boundaries and limitations:** JSON bodies are limited to 16 KiB, require `application/json`, reject unknown fields and trailing data; all SQL uses parameters. Error responses are generic; internal errors are logged with operation/error without request bodies or secrets. No password reset, resend endpoint, email change, MFA or OAuth exist yet.

**Organisation lifecycle and tenant context (implemented in P1.1d, extended with database context/RLS in P1.1e; see [DATABASE.md](DATABASE.md) for SQL details):**

| Endpoint | Auth / CSRF | Behaviour |
| --- | --- | --- |
| `POST /api/v1/organisations` | Session + CSRF | Accepts `name` and `slug`; trims/validates the name and canonicalises the slug, then creates the organisation and its initial active `owner` membership atomically through `public.setu_create_organisation(text, text)` inside a transaction-scoped user context. Returns `201 {"organisation":{id,name,slug,status},"membership":{id,role,status}}`. Validation `400`; duplicate canonical slug `409 {"error":"organisation slug already exists"}`. |
| `GET /api/v1/organisations` | Session | Runs under transaction-local user context (`setu.user_id`, no organisation setting) and returns only active organisations in which the caller has an active membership, ordered by `created_at, id`, using one joined query (no N+1). Empty result is `{"organisations":[]}`. Other users' and inaccessible organisations are excluded by RLS and the query. |
| `GET /api/v1/organisations/current` | Session + `X-Organisation-ID` | Organisation-context middleware requires a syntactically valid organisation UUID, validates active membership in an active organisation under user context on every request, and only then sets transaction-local organisation context to resolve the organisation and the caller's membership (ID, role, status). Returns the resolved organisation and membership. Missing header `400`; malformed ID `400`; unknown/inaccessible/suspended-membership/inactive-organisation all return the same `403 {"error":"organisation access denied"}`. |

- **Creation and ownership invariant:** organisation creation calls the `SECURITY DEFINER` function `setu_create_organisation` under a transaction-local user context (organisation context cleared); it inserts both rows as the schema owner because `setu_runtime` has no direct tenant write privileges. The deferred active-owner constraint trigger (also `SECURITY DEFINER`, fixed empty `search_path`, runtime-only execute) runs at commit, so an organisation without an owner cannot commit. Failure during membership insertion or commit rolls everything back. Slug uniqueness is enforced by `organisations_slug_key`; races and canonical collisions map to the same `409` without exposing SQL details.
- **Validation and canonicalisation:** names are trimmed, require valid UTF-8 with no control characters/NUL and at most 200 characters. Slugs trim surrounding whitespace, lowercase ASCII, collapse runs of whitespace/underscores/hyphens to one hyphen, trim edge hyphens, reject non-ASCII or other symbols, and require 3–63 characters matching the database format. The canonical slug is stored and returned.
- **Organisation context middleware:** separate from authentication middleware. Authentication still resolves only a global user; `requireOrganisationContext` reads `X-Organisation-ID`, validates UUID syntax before querying, performs a parameterised membership lookup under transaction-local user context, and sets transaction-local organisation context only after an active membership in an active organisation is confirmed. RLS policies enforce the same active-membership rule for every tenant query under `setu_runtime`. It attaches user ID, organisation, membership ID, role and status (`owner`/`admin`/`member`) to the request context only; nothing is stored on the session, so a client cannot pin or mutate an active organisation server-side. Client-supplied roles/statuses are never trusted.
- **Role helper:** `organisation.Role` constants and `Context.HasAnyRole(roles...)` provide focused authorisation checks; P1.1f uses them for membership and invitation management (see the P1.1f section below).
- **Database-enforced tenant isolation foundation (P1.1e, extended in P1.1f):** migration `000004_tenant_isolation_rls` enables RLS (without `FORCE`, so the trusted schema owner retains migration/helper access while the non-owner runtime role is always subject to policies) on `organisations` and `organisation_memberships`, adds `SELECT` policies scoped by transaction-local `setu.user_id`/`setu.organisation_id`, and gives `setu_runtime` no direct tenant writes. Migration `000005_membership_lifecycle_and_invitations` adds `organisation_invitations` with RLS (manager-only SELECT), a composite tenant FK to memberships, a pending-per-email partial unique index and narrow `SECURITY DEFINER` membership/invitation functions (empty `search_path`, fully qualified objects, revoked `PUBLIC`, runtime-only grants, identity derived from transaction context). Global auth tables have no RLS and receive only required DML grants. Context is set with parameterised transaction-local `set_config(..., true)` and clears at commit/rollback; tests verify cross-tenant denial, pool isolation, concurrency and runtime-role HTTP/CSRF flows. **Limitations:** only these three tenant tables are covered; future tenant-owned tables need their own RLS policies and scoped repositories, auth tables remain global and enforced by application logic and grants, and production role/secret operations are not automated.

**Core identity and organisation schema (implemented in migration `000002_identity_and_organisations`):**

- **Global identity — `users`.** A user account is global and is not tied to a single organisation. Emails are stored as supplied (case preserved) with a case-insensitive unique index on `lower(email)`, alongside basic shape/length checks. `password_hash` is nullable for compatibility with the earlier schema but registration always writes an Argon2id hash; login rejects accounts that have no password hash with generic invalid credentials.
- **Tenant boundary — `organisations`.** Each organisation is a business/customer account. Names are not required to be unique; slugs are unique and restricted to canonical lowercase hyphenated form. Statuses are `active`, `suspended` and `disabled`.
- **Organisation-scoped access — `organisation_memberships`.** Links a global user to an organisation with an organisation-specific `role` (`owner`, `admin`, `member`) and `status` (`active`, `invited`, `suspended`). `UNIQUE (organisation_id, user_id)` guarantees one membership per organisation/user pair while allowing one user to belong to many organisations with different roles.
- **Ownership invariant.** Deferred constraint triggers require every organisation to have at least one membership with `role = 'owner'` and `status = 'active'` at transaction commit. Organisation creation and its first active owner must be in the same transaction; concurrent removal of the last owners is serialised by locking the organisation row.
- **Tenant isolation anchor.** `organisation_memberships` has `UNIQUE (organisation_id, id)` so future tenant-owned tables can reference a parent row with composite foreign keys such as `(organisation_id, membership_id) REFERENCES organisation_memberships (organisation_id, id)`.
- **Delete behaviour.** Foreign keys use `ON DELETE RESTRICT`; deleting a global user or an organisation never cascades, including auth records. P1.1d adds organisation creation/listing and request-scoped membership resolution against these tables; P1.1e adds RLS on `organisations`/`organisation_memberships`, transaction-scoped context and separate migration/runtime roles. P1.1f adds the membership lifecycle, invitations and ownership transfer APIs and schema (see the next subsection). No tenant-scoped repositories for business tables, organisation deletion APIs, tenant-owned business tables or production security operations exist yet. See [DATABASE.md](DATABASE.md) for the full schema, guarantees and limitations.

**Membership lifecycle, permissions and invitations (implemented in P1.1f; see [DATABASE.md](DATABASE.md) for SQL details):**

| Endpoint | Auth / CSRF | Minimum role | Behaviour |
| --- | --- | --- | --- |
| `GET /api/v1/organisations/current/members` | Session + org header | any active member | Lists all organisation memberships (`id`, `user_id`, `email`, `display_name`, `role`, `status`, timestamps). |
| `PATCH .../members/{membershipID}/role` | Session + org header + CSRF | owner/admin | Changes an active `admin`/`member` to `admin`/`member` (`200` member summary). `owner` is rejected (`400`); self-change and admin-managing-owner/self are `403`; non-active target `409`. |
| `POST .../members/{membershipID}/suspend` | Session + org header + CSRF | owner/admin | Active → suspended (`200`). Handles the last active owner through the commit-time invariant (`409`). |
| `POST .../members/{membershipID}/reactivate` | Session + org header + CSRF | owner/admin | Suspended → active (`200`); other states `409`. |
| `DELETE .../members/{membershipID}` | Session + org header + CSRF | owner/admin | Removes a non-owner membership (`204`); owner target/self and admin self are `403`; `409` if it would remove the last active owner. |
| `POST .../ownership-transfer` | Session + org header + CSRF | active owner | Body `{membership_id}`; atomically promotes one active non-self `admin`/`member` to `owner` and demotes the caller to `admin` (`200` with both summaries). Self-transfer and admin/non-owner callers `403`; suspended target `409`; unknown/cross-org target `404`. |
| `GET .../invitations` | Session + org header | owner/admin | Lists invitations newest-first with status timestamps; never returns tokens or hashes. |
| `POST .../invitations` | Session + org header + CSRF | owner/admin | Body `{email, role}`; role must be `admin` or `member`; revokes any prior pending invitation for the same organisation/email, then atomically inserts the invitation and an encrypted `invitation_outbox` row (`201`); an in-process worker delivers asynchronously via `InvitationSender`. Encryption/keyring or transaction failure returns `503`/`500` with rollback; delivery failure is retried by the worker. |
| `DELETE .../invitations/{invitationID}` | Session + org header + CSRF | owner/admin | Revokes a pending invitation (`204`); already accepted/revoked `409`; unknown/cross-org `404`. |
| `POST /api/v1/invitations/accept` | Session + CSRF (no org header) | authenticated verified user | Body `{token}`; atomically consumes a valid pending unexpired invitation whose email matches the user's verified account and creates an active membership (`200` organisation + membership). Invalid/expired/revoked/consumed/mismatched/unverified all return generic `400`; already-member and conflict return `409`. |

- **Permission matrix (enforced in application and revalidated in database functions):** owners can view members/invitations, invite, manage non-owner members, manage co-owners' roles/status (except their own role/status and removal of the last active owner), and transfer ownership; admins can view members/invitations, invite, and manage active non-owner members (not owners, not themselves, and cannot promote to owner); members can only view the member roster; suspended memberships and non-members are denied organisation context (`403`). Cross-organisation membership or invitation IDs are indistinguishable from unknown IDs (`404` generic not-found), and permission failures are generic `403`. `UpdateMemberRole` never assigns `owner`; ownership changes only through atomic transfer, which locks the organisation row and revalidates caller role. The deferred active-owner trigger remains the backstop under concurrency.
- **Invitation rules:** invitation email is trimmed and lowercased for matching/storage; at most one pending invitation per organisation+email (`organisation_invitations_one_pending_per_email_idx`); reissue revokes the old pending row and issues a fresh token; accepted/revoked/expired rows are retained for audit. Invitations require an organisation, a `SECURITY DEFINER` function derives inviter and tenant solely from transaction context, and invitations cannot assign `owner`. Acceptance refuses organisation-scoped context, requires an active, email-verified user with matching lowercased email, locks the invitation and organisation rows, rejects unknown/expired/revoked/accepted tokens with one generic error, and creates no membership until a successful atomic acceptance. Concurrent acceptances yield exactly one active membership.
- **Token handling and TTL:** 32 random bytes encoded as 43-character unpadded base64url; only the 32-byte SHA-256 hash is stored in `organisation_invitations.token_hash` (unique). Raw tokens are never returned in API responses or list types and never logged; only the delivery boundary receives the token. Default TTL 7 days (`SETU_INVITATION_TTL`, Go duration, >0 and ≤30 days); database functions also reject TTL > 2,592,000 seconds. Expired/revoked tokens are rejected by acceptance and never reissued.
- **Invitation delivery boundary and encrypted outbox:** `organisation.InvitationSender` (`Available()` + `SendInvitation(ctx, InvitationEmail)`) decouples the worker from a provider. Default `UnavailableInvitationSender` fails closed (the worker retries later; no email is produced). The development-only `FileInvitationSender` reuses `SETU_AUTH_DEV_EMAIL_DIR` and writes mode-`0600` idempotent JSON files containing the token (directory mode `0700` if created; rejected in production configuration). Creation and outbox enqueue happen in one transaction; the versioned AES-256-GCM keyring encrypts the exact 43-character token (71-byte `12-byte nonce || token || 16-byte tag`) under canonical length-prefixed AAD binding key version, outbox/invitation/organisation IDs, token hash, email, role and timestamps. An in-process worker using the restricted `setu_worker` role claims due rows with `FOR UPDATE SKIP LOCKED`, decrypts, validates that the invitation is still live, delivers, and records success or classifies failures with exponential backoff up to 8 attempts; cancelled/revoked/expired/permanently-failed rows are crypto-shredded (`encrypted_payload = NULL`, `payload_purged_at` set). No production email provider exists.
- **API errors:** validation `400`; unauthenticated `401`; CSRF/membership/permission/org-context denial `403`; unknown/cross-org membership or invitation `404`; conflicts (already-member, non-pending invitation, invalid membership state, last owner, existing pending invitation) `409`; encryption/keyring unavailable `503`; internal errors generic `500`. Accept responses are `Cache-Control: no-store`; errors never echo tokens, hashes, SQL or internal details.

---

## 3. Target architecture (proposed)

```text
                    ┌───────────────────────────────────────────────┐
  Browser / API ───▶│ API layer                                      │
  client            │ HTTP · authN/authZ · validation · org context  │
                    └───────────────────────┬───────────────────────┘
                                            │ in-process calls
                    ┌───────────────────────▼───────────────────────┐
                    │ Business logic (modular monolith)              │
                    │ organisations · connections · workflows        │
                    │ integration registry · execution orchestration │
                    └───────┬───────────────────────┬───────────────┘
                            │                       │
                 ┌──────────▼─────────┐   ┌─────────▼─────────────┐
                 │ PostgreSQL          │   │ Redis                  │
                 │ system of record:   │   │ job queues · leases ·  │
                 │ tenants, workflows, │   │ cache · rate limits    │
                 │ executions, outbox  │   └─────────┬─────────────┘
                 └──────────▲─────────┘             │
                            │                       │
                    ┌───────┴───────────────────────▼───────────────┐
                    │ Background workers                             │
                    │ execution engine · retries · dead-letter       │
                    └───────┬───────────────────────────┬───────────┘
                            │                           │
              ┌─────────────▼─────────────┐   ┌─────────▼──────────────┐
              │ Cloud connectors          │   │ Local connector service │
              │ Excel · Zoho Inventory    │   │ (agent gateway, mTLS)   │
              └─────────────┬─────────────┘   └─────────▲──────────────┘
                            │ HTTPS                     │ outbound only
                   External cloud APIs                  │ (HTTPS/WSS)
                                                ┌───────┴──────────────┐
                                                │ Local connector agent │
                                                │ (customer network)    │
                                                └───────┬──────────────┘
                                                        │ local
                                                ┌───────▼──────────────┐
                                                │ TallyPrime (LAN)      │
                                                └──────────────────────┘
```

The API and worker processes come from the same Go module and share domain packages. They can start as a single process if operationally simpler, then split into separate deployments when load or isolation requires it.

### Proposed module layout

Package names are indicative; they will be introduced only as each capability is built.

```text
cmd/
  api/            API process
  worker/         Background worker process (later)
internal/
  config/         Configuration loading and validation
  httpserver/     HTTP transport for the API
  platform/       Logging, telemetry, shared process concerns (database/ holds PostgreSQL pool config, construction and migrator)
  tenancy/        Organisations, users, memberships, roles
  auth/           Authentication and session/token handling (implemented: hashing, tokens, service, config, email boundary)
  connections/    Per-organisation connections and integration registry
  credentials/    Secret storage, envelope encryption, OAuth token lifecycle
  connectors/     Connector contract and per-application adapters
  workflows/      Workflow definitions, validation, versioning, mapping
  triggers/       Trigger registration, webhooks, polling, schedules
  execution/      Execution engine, retries, failure handling
  queue/          Job enqueue/consume contract and Redis implementation
  store/          Domain repositories and queries over PostgreSQL (later; foundation lives in platform/database)
```

---

## 4. Component responsibilities

### 4.1 API layer

- Terminates HTTP, decodes and validates requests, and encodes responses (JSON, consistent error shape).
- Authenticates the caller and resolves the organisation context and role. Authorises every operation against that context.
- Maps domain errors to HTTP status codes; never leaks internal error details or secrets to clients.
- Exposes health, readiness and (later) metrics endpoints.
- Contains **no business logic**; handlers call domain services.

**Today:** `internal/httpserver` with `GET /health`, the five `/api/v1/auth` endpoints, the three `/api/v1/organisations` endpoints, authentication/CSRF/organisation-context middleware, in-process auth rate limiting, request IDs, logging, panic recovery, and 404/405 JSON responses. The authenticated principal carries only minimal global user identity; organisation context is resolved separately per request by middleware and attached to the request context for protected handlers.

### 4.2 Configuration management

- Process configuration comes from environment variables (with optional secret injection via the deployment platform), validated at startup; invalid configuration fails fast.
- Non-secret, environment-specific settings validated in one place (`internal/config`).
- Secrets (database credentials, encryption keys, OAuth client secrets, signing keys) are never committed, never logged and are loaded from a secret manager or environment injection in production.
- Configuration is passed explicitly into components; no hidden global config.

**Today:** the API reads `SETU_HTTP_ADDR` plus the auth settings (`SETU_ENV`, `SETU_AUTH_COOKIE_NAME`, `SETU_AUTH_COOKIE_DOMAIN`, `SETU_AUTH_COOKIE_SECURE`, `SETU_AUTH_SESSION_TTL`, `SETU_AUTH_VERIFICATION_TTL`, `SETU_AUTH_DEV_EMAIL_DIR`), runtime database settings (`SETU_DATABASE_URL` for the restricted `setu_runtime` role, `SETU_DATABASE_MAX_CONNS`, `SETU_DATABASE_MIN_CONNS`, `SETU_DATABASE_MAX_CONN_LIFETIME`) and invitation outbox settings (`SETU_OUTBOX_KEYRING_FILE`, `SETU_OUTBOX_KEY_VERSION`, `SETU_WORKER_DATABASE_URL` for the `setu_worker` role, `SETU_WORKER_POLL_INTERVAL`, `SETU_WORKER_LEASE_SECONDS`, `SETU_WORKER_BATCH_SIZE`, `SETU_WORKER_CONCURRENCY`, `SETU_WORKER_ID`). `cmd/migrate` reads only `SETU_MIGRATION_DATABASE_URL` for the schema-owning migration role; there is no fallback between the URLs. Defaults are production-safe (`SETU_ENV=production`, secure cookies); production rejects insecure cookies and the development email outbox. Database errors redact URLs and passwords. Future additions: production email provider credentials, secret-managed role provisioning/rotation, Redis address, encryption key references, OAuth client credentials, telemetry exporters, public base URL.

### 4.3 Business logic

- Domain services own business rules, invariants and transaction boundaries.
- Depend on explicit interfaces for storage, queueing and external connectors, defined by the consumer where practical.
- Operate on an explicit organisation context; never rely on HTTP request state.
- Return typed, wrapped errors so callers can classify outcomes without string matching.

### 4.4 Organisation and tenancy management

- An **organisation** is the tenant boundary. Users are global identities that belong to one or more organisations through memberships with organisation-scoped roles.
- Organisation context begins with a client-selected identifier (`X-Organisation-ID` in the current API) but is only valid after the server verifies an active membership for the authenticated user against PostgreSQL on every request; a client-supplied ID is never trusted on its own.
- Membership and role checks happen before any domain operation.
- Tenant lifecycle (creation, suspension, deletion) and data export/deletion are explicit operations.

**Today (schema foundation implemented in migration `000002_identity_and_organisations`; organisation lifecycle in P1.1d):**

- `users` holds global identities; there is no single `organisation_id` on a user.
- `organisations` holds tenants. `name` is not globally unique; `slug` is unique and validated as lowercase ASCII with single hyphens.
- `organisation_memberships` connects users to organisations with `role` in `owner`, `admin`, `member` and `status` in `active`, `invited`, `suspended`. `UNIQUE (organisation_id, user_id)` enforces one membership per user per organisation; one user can hold different roles in different organisations. `organisation_invitations` stores pending/accepted/revoked invitations (lowercased email, `admin`/`member` role, inviter, sole SHA-256 token hash, expiry, accepted/revoked timestamps) with a composite `(organisation_id, accepted_membership_id)` foreign key.
- A deferred constraint trigger enforces at least one active owner per organisation at transaction commit, with row locking to serialise concurrent last-owner changes. Tests verify creation, transfer, rejection and concurrent demotion cases.
- `UNIQUE (organisation_id, id)` provides a composite tenant anchor for future tenant-owned tables; foreign keys use `ON DELETE RESTRICT`.
- Organisation creation (with initial active owner), active-membership listing and per-request `X-Organisation-ID` context resolution are implemented in P1.1d (`internal/organisation`, `internal/httpserver`); P1.1e moves creation to `setu_create_organisation` under transaction-scoped context and enforces tenant visibility with RLS on `organisations`/`organisation_memberships` for the non-owner runtime role. P1.1f implements the membership lifecycle, invitations, role changes and ownership transfer with database-enforced permissions and RLS on `organisation_invitations`; a fuller general-purpose permissions engine, organisation switching/deletion, tenant-scoped repositories for future business tables and RLS policies for those tables are **not implemented**. Global email/password authentication and global-user sessions are implemented in P1.1c.

### 4.5 Integration registry

- A catalog of supported applications and connector versions, describing metadata, available triggers, actions, fields and auth type.
- The registry powers the future UI and validates workflow definitions against what each connector offers.
- Distinct from a **connection**: the registry describes "Zoho Inventory"; a connection is one organisation's authorised Zoho Inventory account.
- Connectors are versioned so field mappings and workflows remain reproducible.

### 4.6 Credential management

- Stores per-organisation, per-connection credentials (OAuth tokens, API keys, agent credentials) separately from general application data.
- **Envelope encryption at rest**: a key management service (or, at minimum, a dedicated master key held outside the database) wraps per-record data encryption keys. Plaintext credentials never reach PostgreSQL, logs, traces or error messages.
- OAuth tokens are refreshed proactively, stored with expiry and scope metadata, and revoked on disconnection. Minimum required scopes only.
- Credentials are decrypted only inside the execution context that needs them, held in memory briefly, and never returned through the API.
- Every credential use and change is auditable. Rotation and revocation procedures are documented and tested.

### 4.7 Connector architecture

Connectors are isolated adapters that translate between Setu's internal model and an external application. Proposed contract:

- **Metadata:** identity, version, auth type, supported triggers, actions and field schemas.
- **Auth:** connect, callback/exchange, refresh, revoke, test connection.
- **Triggers:** register/deregister webhooks or subscriptions; poll changes from a cursor; verify inbound webhook signatures; normalise events.
- **Actions:** execute an action with validated, mapped inputs; return normalised results.
- **Errors:** classify failures (transient, rate-limited, authentication, validation, permanent) so the execution engine can decide whether to retry.

Cloud connectors wrap external HTTP APIs with explicit timeouts, bounded retries for safe requests, rate-limit awareness and per-organisation throttling. Each connector lives in its own package with tests against recorded fixtures and, where feasible, sandbox accounts. Connector code must not know about HTTP handlers or persistence; the execution engine calls it with explicit inputs and context.

### 4.8 Workflow definitions

- A workflow belongs to one organisation and consists of a trigger, one or more actions/steps, field mappings, and execution settings (for example retry policy).
- Definitions are validated on save: referenced connections, registry versions, required fields and mapping types must be valid.
- **Versioned and immutable once published.** Editing creates a new version; an execution always references the exact version it ran, so history and retries are reproducible.
- Stored in PostgreSQL (structured JSONB for the definition graph, with indexed columns for identity and status). Secrets are never embedded; steps reference credentials by connection ID.
- Field mapping supports direct references from trigger/step data to action inputs, with explicit data conversion; complex expressions are deferred until validated need.

### 4.9 Trigger management

- Trigger types: **webhook** (push from external app), **polling** (connector checks for changes since a cursor), **schedule** (time-based), and **manual** (user-initiated).
- Responsibilities: register and maintain external subscriptions (webhook endpoints or scheduled checks), verify and authenticate inbound events, resolve the target organisation and workflow, and enqueue an event for execution.
- **Webhook endpoints** are public by necessity, so each is validated: signature verification where the provider supports it, timestamp/replay checks, payload size limits, rate limiting, and workflow lookup only from verified identifiers. Webhook secrets are per-connection and rotatable.
- **Polling** stores per-trigger cursors/watermarks and deduplicates events. Duplicate deliveries (common with webhooks and at-least-once polling) are deduplicated before creating executions.
- Trigger lifecycle follows connection and workflow state: disabling a workflow or disconnecting an application stops new events and removes external subscriptions where supported.

### 4.10 Workflow execution engine

The execution engine turns a trigger event into durable, observable, idempotent steps. Planned behaviour:

1. **Create execution.** A trigger event creates a uniquely identified execution (UUIDv7-style sortable ID) referencing the organisation, workflow version and an idempotency key derived from the trigger event. Duplicate events return the existing execution.
2. **Persist before work.** Execution and step state are written to PostgreSQL and a job is enqueued transactionally (outbox pattern) so accepted work is never lost.
3. **Run steps.** A worker claims the job with a lease, loads the workflow version, resolves connections, executes steps in order with timeouts, maps outputs into later steps, and records each step attempt.
4. **Classify failures.** Each error is classified (transient, rate-limited, authentication, validation, permanent, unknown) and the retry policy is applied per step.
5. **Retry or finish.** Transient failures are retried with backoff; exhausted or non-retryable runs are marked failed and moved to dead-letter state with full context. Success records outputs and completion time.
6. **Manual recovery.** An operator or authorised user can retry a failed run from the failed step, or replay a dead-lettered execution, once the underlying cause is fixed. Recovery actions are audited and remain idempotent.

Execution concurrency is bounded per organisation and per connector so one tenant cannot exhaust shared capacity. Execution history records timings, attempt counts, sanitised inputs/outputs and error classifications, without storing credentials.

### 4.11 Background processing

- Long-running and externally triggered work runs outside HTTP request lifetimes.
- A queue (Redis-backed, library and data structure chosen in P3) coordinates jobs; PostgreSQL remains the source of truth for execution state.
- Workers use **visibility timeouts / leases with heartbeats**, so a crashed worker's job is reclaimed; handlers are idempotent and safe to redeliver.
- Scheduled jobs (polling triggers, cleanup, retries) use the same worker infrastructure.
- Workers shut down gracefully: stop claiming new work, finish or release in-flight leases.
- Job payloads carry identifiers, not secrets or large payloads; workers reload authoritative state from PostgreSQL.

### 4.12 PostgreSQL

- **System of record:** core identity and organisation tables (`users`, `organisations`, `organisation_memberships`) are implemented in migration `000002_identity_and_organisations`; authentication/session tables (`user_sessions`, `email_verification_tokens`) are implemented in migration `000003_authentication`; RLS policies, transaction-context functions and runtime grants are implemented in migration `000004_tenant_isolation_rls`. Migration `000005_membership_lifecycle_and_invitations` adds `organisation_invitations`; `000006_invitation_timestamp_concurrency` fixes lock-aware timestamps; `000007_invitation_outbox` adds `invitation_outbox` with state/transition/cap constraints, AES-encrypted nullable payloads and narrow `SECURITY DEFINER` functions for `setu_worker`. Still planned: connections (metadata), credentials, workflow definitions and versions, triggers, executions, step runs, dead-letter records, audit events and general-purpose outbox entries.
- **Driver and pooling:** accessed with `pgx` (`pgx/v5`) using parameterised queries; no ORM.
  - **Implemented foundation (`internal/platform/database`):** environment-driven config with validation and defaults (`SETU_DATABASE_URL` runtime role; `SETU_DATABASE_MAX_CONNS` default 10; `SETU_DATABASE_MIN_CONNS` default 0, not greater than max; `SETU_DATABASE_MAX_CONN_LIFETIME` default 1h, greater than zero; `SETU_MIGRATION_DATABASE_URL` migration role, no fallback). `database.New(ctx, cfg)` validates configuration, builds a `pgxpool` with the configured limits, applies a 5-second default connect timeout when the URL does not specify one, pings to verify connectivity, and closes the pool if construction or ping fails. The caller owns the pool and closes it with `Close()`. Errors returned from configuration, construction and the migration CLI redact the URL and any embedded password.
  - **Connection lifecycle (implemented in P1.1c, extended in P1.1d/P1.1e):** `cmd/api` loads runtime database config at startup, opens and pings the pool with `database.New`, calls `database.VerifyRuntimeRole` to reject superuser/owner/`BYPASSRLS`/under-privileged roles, shares the pool with the auth and organisation services, and closes it during graceful shutdown. API startup fails (with redacted errors) if `SETU_DATABASE_URL` is missing/invalid, the role check fails or PostgreSQL is unreachable. `cmd/migrate` uses only `SETU_MIGRATION_DATABASE_URL`. Migrations still run only via `cmd/migrate`. A dedicated readiness endpoint/check remains planned.
- **Migrations (implemented):**
  - Versioned SQL files live in `migrations/` as `NNNNNN_name.up.sql` and `NNNNNN_name.down.sql`, applied with `github.com/golang-migrate/migrate/v4` (file source, `pgx/v5` database driver) through `cmd/migrate`. golang-migrate records the version and dirty flag in the `schema_migrations` table in the target database.
  - Commands: `up [N]`, `down N`, `version`, `force VERSION` (recovery only), with `-path DIR` defaulting to `migrations`. Migration credentials come from `SETU_MIGRATION_DATABASE_URL` only (schema-owning migration role, distinct from the runtime role).
  - Migrations are **explicit**: neither the API nor any other process applies migrations automatically at startup. Every migration must have a working down migration. A failed migration leaves the version marked dirty; fix the cause, then use `force` to restore the last good version.
  - `000001_baseline` intentionally creates no schema objects, so the pipeline is exercised without committing to premature tables.
  - `000002_identity_and_organisations` creates `users`, `organisations` and `organisation_memberships` using PostgreSQL 18 native `uuidv7()` primary keys (no extension or Go UUID package). It adds check constraints for allowed status/role values, non-blank names, canonical slugs, email shape and timestamp consistency; a unique index on `lower(email)` for case-insensitive email uniqueness while preserving the stored email; organisation slug uniqueness; membership uniqueness on `(organisation_id, user_id)`; composite uniqueness on `(organisation_id, id)`; indexes for user membership lookups and active-owner checks; `ON DELETE RESTRICT` foreign keys; and deferred constraint triggers enforcing at least one active owner per organisation. The down migration drops only the objects introduced by `000002` (tables without `CASCADE`, then the trigger function).
  - `000003_authentication` creates `user_sessions` and `email_verification_tokens` with `uuidv7()` primary keys, 32-byte SHA-256 token-hash columns, unique hash constraints, expiry/revocation/consumption checks, restrictive foreign keys to `users`, lookup/partial indexes (at most one unconsumed verification token per user) and no extensions. Authentication/session logic lives in `internal/auth`; plaintext passwords and raw tokens are never stored. The down migration drops only those two tables without `CASCADE`.
  - `000004_tenant_isolation_rls` enables RLS on `organisations` and `organisation_memberships` (not forced; owner is trusted migration role), adds `SELECT`-only policies for `setu_runtime` driven by transaction-local `setu.user_id`/`setu.organisation_id` set via `set_config(..., true)`, adds `SECURITY DEFINER` helpers with fixed empty `search_path` and runtime-only execute (`setu_has_active_membership`, `setu_create_organisation`, hardened ownership trigger), and grants `setu_runtime` only required DML/execute privileges. Rollback restores the invoker-mode trigger function and removes only `000004` objects.
- **Tenant isolation (P1.1d application flows + P1.1e database-enforced foundation):** `users` is global; access is scoped through `organisation_memberships` with organisation-scoped roles and statuses. P1.1d adds transactional organisation creation, active-membership listing and per-request membership resolution for `X-Organisation-ID`. P1.1e adds transaction-scoped PostgreSQL context, RLS on `organisations`/`organisation_memberships` and a non-owner runtime role; organisation creation goes through `setu_create_organisation` under user context, and the ownership trigger runs hardened as `SECURITY DEFINER`. Every future tenant-owned table must include `organisation_id uuid NOT NULL REFERENCES organisations (id)`, choose delete behaviour deliberately (`RESTRICT` or `NO ACTION` unless a documented decision says otherwise), enforce cross-tenant references with composite foreign keys against parent `UNIQUE (organisation_id, id)` anchors, and add its own RLS policies and scoped repository. The first anchor, `organisation_memberships_organisation_id_id_key`, is verified by an integration test using a representative tenant-owned probe table. No tenant-owned business tables or tenant-scoped repositories exist yet, so tenant isolation is **foundation-level, not complete**.
- **Row Level Security (implemented in P1.1e):** RLS is enabled in `000004_tenant_isolation_rls` on `organisations` and `organisation_memberships`; global auth tables have no RLS because login/session/verification lookups are cross-user and pre-org. Context comes from validated transaction-local settings (`setu.user_id`, `setu.organisation_id`) set via parameterised `set_config(..., true)`, not from request headers or connection state. Policies use `USING` predicates with active-membership checks through a safe `SECURITY DEFINER` helper (no recursive policy evaluation) and have no tenant write policies; the runtime role has `SELECT` only on tenant tables and creates organisations through `setu_create_organisation`. `FORCE ROW LEVEL SECURITY` is intentionally not enabled: the table owner is the trusted migration role and needs owner bypass for migrations/helpers, while the non-owner runtime role is always subject to RLS and is verified at API startup. Future tenant-owned tables must add matching policies (including `WITH CHECK` for any future granted writes) and scoped repositories, and production role/secret provisioning still needs automation.
- **Transactions (implemented for invitations, planned for workflows):** invitation creation plus encrypted outbox insert are atomic in one transaction; workflow state + general outbox insert remain planned.
- **Operational requirements (planned for production):** automated backups with point-in-time recovery, encryption at rest, least-privilege database roles per process (application, worker, migration), connection pooling, and tested restore procedures. The local Compose container and placeholder credentials are for development only.

### 4.13 Redis

- **Not a system of record.** Used for job queues, short-lived leases/locks, caching and rate limiting.
- Data loss is tolerable: durable state lives in PostgreSQL and can be rebuilt or recovered; jobs can be re-enqueued from stored state.
- Keys are namespaced by environment and, where tenant-specific, by organisation.
- Not exposed publicly; authenticated, encrypted in transit, with memory and eviction policies configured for queue safety.

### 4.14 Local connector agent

See [section 8](#8-local-connector-architecture-proposed). In summary: an outbound-only Go agent installed in the customer's network, enrolled to a specific organisation and connection, executing local connector operations against TallyPrime on behalf of the cloud execution engine.

### 4.15 Observability

- **Logs:** structured JSON via `log/slog` (already in place for the API). Requests, executions and connector calls carry correlation identifiers: `request_id`, `organisation_id`, `execution_id`, `connection_id`. Logs never include credentials, tokens or full sensitive payloads.
- **Traces:** OpenTelemetry tracing across API requests, queue processing, execution steps and outbound connector calls, propagated through job metadata.
- **Metrics:** Prometheus metrics for HTTP latency/error rate, queue depth and job age, execution throughput and success/failure by error class, connector latency and rate-limit events, retry and dead-letter counts.
- **Health:** liveness (`/health`, process is running) and readiness (dependencies reachable) separated when dependencies are added. Today `/health` is process-only and does not check PostgreSQL, although API startup itself pings PostgreSQL before serving.
- **Alerting:** queue backlog, elevated failure or dead-letter rates, credential refresh failures, webhook verification failures and agent disconnections.

---

## 5. Multi-tenancy

**Requirement:** every organisation's application data and credentials must be strictly isolated from every other organisation's.

Proposed controls, applied together (defence in depth):

1. **Tenant-scoped identity (schema foundation, global authentication, request-scoped context and RLS foundation implemented).** Global `users`, organisation-scoped `organisation_memberships` and database-backed user sessions exist; sessions resolve to a global user only. P1.1d middleware resolves an explicit organisation context and membership role per request from `X-Organisation-ID` and PostgreSQL, attaching it to the Go request context; P1.1e also applies validated context as transaction-local PostgreSQL settings (`setu.user_id`, `setu.organisation_id`) and enforces RLS on the existing tenant tables for the non-owner runtime role. Every future tenant query must still be scoped by the validated organisation context in application code and future tenant tables need their own policies.
2. **Data model (foundation implemented; child tables planned).** Implemented: global `users`, tenant `organisations`, and `organisation_memberships` with `UNIQUE (organisation_id, user_id)`, composite unique anchor `(organisation_id, id)`, `ON DELETE RESTRICT` foreign keys and the active-owner constraint trigger. Planned: every future tenant-owned table carries `organisation_id NOT NULL`, references to other tenant rows use composite foreign keys against parent `(organisation_id, id)` anchors or equivalent, and global tables (connector registry, reference data) are explicitly allow-listed.
3. **Data access layer (foundation implemented; business repositories planned).** Repositories will require an organisation-scoped handle; there is no unscoped query path for tenant data in application code. PostgreSQL RLS is enabled on `organisations`, `organisation_memberships` and `organisation_invitations` with transaction-local user/organisation context and a least-privilege runtime role; future business-domain tenant tables and their repositories must add RLS policies and scoped access, using RLS as defence in depth rather than the only control.
4. **Authorisation (partially implemented).** P1.1d validates active membership and exposes a small `owner`/`admin`/`member` role helper on the resolved context, and returns one generic denial for inaccessible or inactive organisations; P1.1e reinforces tenant visibility at the database with RLS and a restricted runtime role. P1.1f adds role-restricted membership/invitation services revalidated in `SECURITY DEFINER` database functions with generic errors and no cross-tenant leakage; policies for future business tables and a general permissions engine remain planned; RLS is defence in depth, not a replacement for application authorisation.
5. **Background work.** Jobs carry `organisation_id` and re-verify ownership of every referenced connection, credential and workflow before acting.
6. **Credentials.** Encryption keys and records are scoped per tenant; decryption requests are authorised against organisation and connection.
7. **Caches, queues and logs.** Cache keys and rate-limit buckets include the organisation; logs and traces tag `organisation_id`; metrics avoid high-cardinality tenant labels.
8. **Testing.** Automated tests explicitly attempt cross-tenant reads and writes for each resource and must fail closed.

---

## 6. Execution reliability

Workflow execution involves external systems that fail, slow down, rate-limit and occasionally duplicate requests. The engine is designed around at-least-once delivery with idempotent effects.

### Required behaviours (target state — not yet implemented)

- **Unique execution identifiers.** Every trigger event and execution gets a unique, sortable identifier. Executions reference the workflow version, organisation, trigger and correlation IDs.
- **Idempotency.**
  - *Trigger level:* duplicate webhook deliveries or overlapping polls map to one execution via a deduplication key.
  - *Step level:* every step has an idempotency key. Steps that create external records check for an existing result before creating, or use connector-native idempotency mechanisms where available.
  - *Recovery level:* manual retries reuse the same step idempotency key, so a retry after an ambiguous failure does not duplicate records.
- **Retry policies.**
  - Per-error-class decisions: retry transient network errors, timeouts, 5xx responses and rate limits (honouring `Retry-After`); do not retry validation or permission errors.
  - Exponential backoff with jitter and a maximum attempt count and deadline per step and per execution, configurable per workflow with safe defaults.
  - Authentication failures pause the run and mark the connection as needing reconnection rather than burning retries.
- **Failure classification.** Every failure is recorded with a class — transient, rate-limited, authentication, validation, permanent, unknown — plus a safe error message and provider details. Classification drives retry, user messaging and alerting.
- **Dead-letter handling.** Executions that exhaust retries or hit non-retryable failures are parked in a dead-letter state with complete step context. Dead-lettered runs do not disappear; they are visible to users and operators and count toward alerting.
- **Execution history.** Immutable, append-only records of each execution and step attempt: status, timestamps, attempt number, duration, classified error and sanitised input/output summary. Retained per a documented retention policy; never contains raw credentials.
- **Manual recovery.** Authorised users or operators can retry a failed execution from the failed step, or replay a dead-lettered run, after fixing the cause (for example reconnecting an app or correcting a mapping). Recovery is explicit, audited, idempotent and creates new attempt records without erasing history.

### Delivery semantics

- Trigger delivery and queue processing are **at least once**.
- Connector actions are designed to be **idempotent**, giving effectively-once outcomes wherever the external application allows detection of duplicates.
- The system never silently drops a failed execution: every run ends in a terminal state (succeeded, failed/dead-lettered, cancelled) that is visible and recoverable.

---

## 7. Security

Security is a design constraint, not a later hardening phase.

### Authentication and session security (implemented in P1.1c)

- **Passwords:** Argon2id (`m=65536`, `t=3`, `p=2`, 16-byte random salt, 32-byte key) via `golang.org/x/crypto/argon2`; parameters are encoded in the PHC hash and decoded with strict bounds. Passwords are 12–128 characters on registration and never logged or stored in plaintext. Concurrent Argon2id operations are capped at 4, returning `503` when saturated.
- **Enumeration and timing:** registration returns the same `202` for new and existing addresses and does no duplicate token delivery; login returns the same `401` for unknown email and wrong password and performs a dummy Argon2id verification for unknown/no-password accounts. Account-state `403` is returned only after a valid password.
- **Sessions:** opaque 256-bit random tokens, stored only as 32-byte SHA-256 hashes, delivered in `HttpOnly`, `SameSite=Lax`, `Secure` (mandatory in production) cookies. Sessions have absolute expiry (default 24h), are validated against expiry/revocation/user status on every request, refresh `last_used_at` at most every 5 minutes, and are individually revoked on logout or all at once via internal `RevokeAllSessions`. No tokens are returned in JSON or logged.
- **CSRF:** double-submit CSRF cookie plus `X-CSRF-Token` header, validated against a server-side hash bound to the active session. Logout requires both session and valid CSRF. `SameSite=Lax` is defence in depth, not the only CSRF control.
- **Email verification:** 256-bit random tokens stored only as SHA-256 hashes; default 24h TTL; atomic single-use consumption under a user-row lock; reissuing invalidates prior unconsumed tokens. Verification delivery is behind an `EmailSender` interface. The only available non-production sender is a file outbox (`0600` files in a directory created `0700` if missing), rejected in production; **no production email provider exists yet**, so production registration fails safely with `503`; invitation delivery is retried from the encrypted outbox.
- **Rate limiting:** in-process fixed-window limits (login 20/IP and 10/email per 15m; register 10/IP per hour; verify 30/IP per 15m) with `Retry-After`. They are per process and do not protect a multi-replica deployment; a shared store (for example Redis) is needed before horizontal scaling.
- **Input handling and errors:** JSON auth bodies are limited to 16 KiB, require `application/json`, and reject unknown fields/trailing content. All SQL is parameterised. Internal errors return a generic `500` and are logged without request bodies, passwords, hashes, cookies or tokens; auth responses carry `Cache-Control: no-store`.
- **Deployment requirements still missing:** TLS termination/reverse proxy with correct client-IP handling (rate limits currently use `RemoteAddr` only and do not trust forwarded headers), production email provider, persistent/shared rate limiting, secret management for DB credentials and invitation-token keyring rotation, audit logging, account recovery/verification resend, and security headers/CORS policy for browser clients.
- **Local container setup (P1.2):** the `Dockerfile` produces a minimal non-root static runtime image used by the local Compose stack; `compose.yaml` runs PostgreSQL, idempotent one-shot role bootstrap, explicit one-shot migrations and the API with health checks, named volumes and `127.0.0.1` port bindings. API/migration containers use read-only filesystems, dropped capabilities and `no-new-privileges`. Credential separation mirrors the database roles: bootstrap/admin credentials are never given to the API container, the API container receives only the runtime URL, and the migration container receives only the migration URL. These are **local development controls only**; no production secret management, TLS ingress, orchestration, backup or deployment automation is provided.

### Invitation tokens and delivery (implemented in P1.1f)

- Invitation tokens are 256-bit random base64url strings (43 characters). Only their SHA-256 hash is stored (`organisation_invitations.token_hash`); the raw token exists only in the delivery message/development file and never in API responses, list types, logs or errors.
- Invitations expire (default 7 days, configurable via `SETU_INVITATION_TTL`, max 30 days), are single-use and can be revoked/reissued; reissuing revokes the prior pending invitation. Acceptance is atomic and bound to the authenticated, active, email-verified account whose email matches the invitation; the invitation cannot grant `owner`.
- Delivery is through `InvitationSender` invoked by an in-process background worker; the default fails closed and a development-only file sender is rejected in production. Creation atomically enqueues an encrypted outbox row in the same transaction, so no email is sent before commit and delivery failures are retried with backoff (max 8 attempts) instead of failing creation. `setu_worker` has zero direct table privileges and only five narrow `SECURITY DEFINER` functions; cancelled/revoked/expired/permanently-failed rows are crypto-shredded. No production email provider exists yet.

### Credential protection

- **Encrypt external application credentials at rest** using envelope encryption (per-record data keys wrapped by a KMS-held master key). The database never stores plaintext tokens or keys.
- Separate encryption context per organisation/connection; key rotation and re-encryption supported without downtime.
- Credentials are excluded from logs, traces, metrics, error messages, API responses and database backups in plaintext.

### OAuth token handling

- Authorisation Code flow with PKCE and unpredictable `state` values; exact redirect URI allow-listing.
- Request the minimum scopes required for the connector's declared capabilities.
- Store access and refresh tokens encrypted, with expiry metadata. Refresh in a controlled path; handle refresh failure by flagging the connection for reconnection.
- Revoke tokens on disconnect or organisation offboarding where the provider supports it.
- Never place tokens in URLs, browser storage, logs or analytics.

### Webhook security

- Verify webhook signatures using the provider's scheme (HMAC or asymmetric) before processing; reject invalid or unsigned requests.
- Validate timestamps and reject stale deliveries to limit replay; rely on deduplication for repeated valid events.
- Enforce payload size limits, timeouts and per-source rate limits on public endpoints.
- Support secret rotation per connection. Return minimal acknowledgements that do not leak whether a workflow exists.

### Organisation lifecycle and tenant boundary enforcement

See [Multi-tenancy](#5-multi-tenancy). P1.1d adds authenticated, CSRF-protected organisation creation with an initial active owner in one transaction, active-membership listing, and per-request `X-Organisation-ID` validation through middleware that queries PostgreSQL for an active membership in an active organisation and attaches organisation/membership/role to the request context only. P1.1e adds transaction-local user/organisation context (`set_config(..., true)`), RLS policies on `organisations` and `organisation_memberships`, and separate migration/runtime roles; the runtime role is verified at API startup and has no direct tenant writes. P1.1f adds `organisation_invitations` with manager-only RLS, composite tenant FK, restricted runtime `SELECT`-only privileges and narrow `SECURITY DEFINER` functions with empty `search_path`; membership/invitation permissions are enforced in the database functions and revalidated against transaction context, concurrent acceptance/transfer/last-owner invariants are covered by integration tests, and cross-org IDs return generic not-found responses. Unknown, other-user, suspended-membership and inactive-organisation cases share one generic `403` response; names/slugs are validated and SQL is parameterised. Sessions still carry only a global user identity; organisation switching/deletion, tenant-scoped repositories for business tables, RLS policies on future tenant-owned business tables and production role/secret operations do not exist, so tenant isolation is **not complete beyond the existing tables and foundation**.

### Least privilege

- Application, worker and migration database roles have only the privileges each needs. Locally, `scripts/bootstrap-local-db.sql` creates the dedicated non-superuser schema-owning `setu_migration` role and the restricted `setu_runtime` role (not a member of the migration role, owns no tables); migrations run explicitly with the former and the API verifies it is using the latter at startup. Local bootstrap credentials are not exposed to the API. Production role provisioning and credential management are not automated by the local bootstrap.
- Internal services and cloud resources use scoped identities; no shared root credentials; human production access is restricted, audited and requires strong authentication.
- Connectors request only the scopes needed for their actions; local agents run with minimal local permissions.
- Outbound network egress restricted to required destinations where practical.

### Local accounting software exposure

- **Never expose local accounting software directly to the public internet.** No port-forwarding, no public tunnels into TallyPrime, no inbound connections to the customer's network.
- All communication is initiated outbound by the local agent to Setu, over mutually authenticated encrypted channels with short-lived, revocable credentials.

### Additional baseline practices

- TLS everywhere (external and internal service connections); secure headers and strict input validation at the API edge.
- Secret scanning and secret scanning push protection are enabled on the GitHub repository, and `sha_pinning_required` is enforced for Actions. CI runs dependency review on pull requests (fails on new `high`/`critical` runtime vulnerabilities; license gating disabled until a license policy exists) and runs pinned `govulncheck` and Trivy image scans under a **blocking** policy on the patched Go `1.26.12` toolchain (P1.3.1: govulncheck requires exit `0`; Trivy blocks `HIGH,CRITICAL` fixed or unfixed with `ignore-unfixed` removed). Branch protection is enabled on `setu-backend` (PRs and six required checks enforced for non-admins; `enforce_admins: false` keeps admin bypass so the administrator is not locked out); `main` is not branch-protected. Workflow tokens are read-only (`contents: read`) and checkout does not persist credentials. These automated checks reduce risk but do not guarantee security.
- Audit logging of authentication events, connection changes, credential use and workflow modifications.
- Data protection aligned with applicable Indian requirements (including the Digital Personal Data Protection Act, 2023) and customer contracts; data residency and retention choices reviewed before commercial launch.

---

## 8. Local connector architecture (proposed)

> **This section is an architectural proposal only. No agent or local connector code exists.**

### Problem

TallyPrime is typically installed on a Windows machine inside the customer's office or factory network, often behind NAT with no public IP. It may be switched off when unused, and exposing it to the internet would create unacceptable security risk. Yet TallyPrime is the accounting and stock system of record for many target customers.

### Proposed approach

- A lightweight **Go agent** is installed by the customer on a Windows machine that can reach the TallyPrime instance on the local network.
- The agent only makes **outbound connections** to Setu's cloud infrastructure. It never listens for inbound connections from the internet, and the customer never opens firewall ports.
- **Enrolment:** an organisation admin creates a connection in Setu and generates a short-lived, single-use enrolment token. The agent is installed, enrolled with that token (bound to the organisation and connection), and receives its own credentials — ideally a client certificate for mutual TLS plus revocable agent identity.
- **Channel:** the agent maintains an outbound mutually authenticated connection (HTTPS long-polling initially; a persistent secure WebSocket or gRPC stream may be evaluated) to a cloud **local connector service**. The channel is used to deliver assigned work items and return results. The agent does not receive credentials for other connections or organisations.
- **Work execution:** the cloud execution engine enqueues a connector operation (for example "create sales voucher" or "read stock summary") addressed to a specific connection/agent. The local connector service dispatches it over the agent's channel. The agent validates the request, performs the local TallyPrime integration (Tally XML/HTTP gateway, ODBC or TDL-based interface — selected during P4 feasibility work), and returns a structured result or classified error.
- **Reliability:** work items carry execution and idempotency identifiers. If the connection drops, the cloud keeps the work pending until the agent reconnects or the step times out. The agent de-duplicates re-delivered operations where the local interface permits it, and reports deterministic errors when Tally is unavailable.
- **Versioning:** the agent and cloud protocol are versioned; the cloud advertises supported protocol versions and the agent reports its version and capabilities on connect.
- **Credentials and revocation:** agent credentials are stored hashed/certificate-based server-side, rotated on schedule, and revocable from the Setu UI. Disconnecting a connection immediately invalidates its agent credentials.
- **Tally credentials:** any Tally-specific secrets stay on the customer machine in OS-protected storage; Setu cloud does not need direct access to the customer's local network.
- **Updates:** signed agent builds with a controlled update mechanism; update availability is surfaced in the UI. Automated updates are a later enhancement.
- **Observability:** the cloud tracks agent online/offline status, last seen time, protocol version, job latency and failure classes. The agent writes local logs for support diagnostics; a diagnostic bundle can be shared by the customer.

### Why this design

- Preserves the security boundary of the customer's network.
- Supports customers without static IPs or public endpoints.
- Keeps the cloud execution model uniform: local operations are still connector actions with the same retries, history and failure classification.

### Open questions for P4

- Best TallyPrime integration interface per release/edition and its performance and licensing constraints.
- Long-polling versus persistent streaming channel; behaviour behind restrictive proxies.
- Local queueing while offline; limits on buffered work.
- Windows service packaging, installer experience and update mechanism.
- Multi-company and multi-user Tally setups on a single machine.

---

## 9. Core data model direction

The core identity/organisation entities are implemented in migration `000002_identity_and_organisations`; all other entities are planned and must follow the tenant-scoping conventions in [section 4.12](#412-postgresql).

| Entity | Purpose | Tenant-scoped | Status |
| --- | --- | --- | --- |
| User | Global user identity; one account can belong to multiple organisations. | No (global) | **Implemented** — `users` (Argon2id `password_hash`, status/verification fields) |
| User session | Opaque, revocable login session bound to a global user; stores hashes of session and CSRF tokens. | No (global) | **Implemented** — `user_sessions` |
| Email verification token | Single-use, expiring token (stored as hash) to activate a pending account. | No (global) | **Implemented** — `email_verification_tokens` |
| Organisation | Tenant boundary and subscription owner. | — | **Implemented** — `organisations` |
| Organisation membership | Link between a user and an organisation with organisation-scoped role and status; ownership invariant enforced at commit; lifecycle services in `internal/organisation`. | Yes (the membership itself) | **Implemented** — `organisation_memberships`; P1.1d creation/listing/context; P1.1f role change, suspend/reactivate/remove, ownership transfer, roster |
| Organisation invitation | Single-use, expiring, hashed-token invitation for an email and `admin`/`member` role; revocable/reissuable; manager-only visibility. | Yes | **Implemented** — `organisation_invitations` (P1.1f) and encrypted retryable `invitation_outbox` (P1.4b); no production delivery provider |
| Connection | An organisation's authorised link to an external application (metadata and status; secrets stored separately). | Yes | Planned |
| Credential | Encrypted credential material for a connection or agent. | Yes | Planned |
| Connector definition / version | Integration registry entries and capabilities. | No (global) | Planned |
| Workflow / Workflow version | Org-owned workflow and immutable published versions. | Yes | Planned |
| Trigger | Registered trigger configuration and cursor/secret state for a workflow version. | Yes | Planned |
| Execution | One run of a workflow version, with status and idempotency key. | Yes | Planned |
| Step run / attempt | Per-step state, attempt history, classified errors. | Yes | Planned |
| Dead-letter record | Failed execution parked for manual recovery. | Yes | Planned |
| Invitation outbox | Durable transactional hand-off of encrypted invitation tokens to an in-process worker. | Yes | **Implemented** (P1.4b) — `invitation_outbox`, `setu_worker`, AES-256-GCM keyring |
| General outbox / job | Reliable hand-off of workflow/connector work from database transactions to background processing. | Yes | Planned |
| Audit event | Who changed or accessed what, and when. | Yes | Planned |

---

## 10. Architecture decisions pending

These will be recorded as short decision records when resolved in the relevant phase:

- **P1.1a (resolved):** PostgreSQL foundation and migration tooling — `golang-migrate` v4 with the `pgx/v5` database driver and file source, wrapped by `cmd/migrate`; SQL migrations live in `migrations/`; local PostgreSQL 18 via Compose.
- **P1.1b (resolved):** identity and tenancy schema foundation — global `users`; `organisations`; organisation-scoped `organisation_memberships` with roles `owner`/`admin`/`member` and statuses `active`/`invited`/`suspended`; PostgreSQL 18 native `uuidv7()` primary keys (no extension or Go UUID package); case-preserved email with case-insensitive uniqueness on `lower(email)`; canonical lowercase unique organisation slugs; composite unique anchor `(organisation_id, id)` on memberships for future tenant-scoped foreign keys; `ON DELETE RESTRICT` foreign keys; deferred constraint triggers enforcing at least one active owner per organisation. RLS was deliberately deferred until an authentication/tenant context exists. At P1.1b, authentication, tenant-scoped repositories, RLS policies and full multi-tenancy were not implemented; P1.1c (below) adds global authentication and sessions, while tenant-scoped repositories, RLS policies and full multi-tenancy remain **not implemented**.
- **P1.1e (resolved):** database-enforced tenant isolation foundation — separate schema-owning migration role (`SETU_MIGRATION_DATABASE_URL`, no fallback) and restricted runtime role `setu_runtime` (`SETU_DATABASE_URL`, startup `VerifyRuntimeRole`); RLS enabled (not forced) on `organisations` and `organisation_memberships` with `SELECT`-only policies for the runtime role; no RLS on global auth tables; transaction-local `setu.user_id`/`setu.organisation_id` context set via parameterised `set_config(..., true)` with UUID validation and no session/connection leakage; `SECURITY DEFINER` helpers (`setu_has_active_membership`, `setu_create_organisation`, hardened ownership trigger) with fixed empty `search_path`, qualified objects, `PUBLIC` revoke and runtime-only execute; organisation creation through `setu_create_organisation` under user context; integration tests under real PostgreSQL/runtime role cover RLS denial, ownership invariant, slug uniqueness, pool commit/rollback isolation, concurrency, HTTP auth/org/CSRF flows and runtime privilege restrictions. Future tenant-owned tables, repositories, production role/secret automation and operational hardening remain planned.
- **P1.1c (resolved):** authentication and session management — email/password registration with Argon2id (`m=65536,t=3,p=2`, 16-byte salt, 32-byte key) stored in PHC format; 256-bit opaque session, CSRF and verification tokens stored only as SHA-256 hashes (PostgreSQL tables `user_sessions` and `email_verification_tokens`, migration `000003`); `HttpOnly`/`Secure` (production)/`SameSite=Lax` session cookie plus non-`HttpOnly` CSRF cookie and `X-CSRF-Token` header validated against a session-bound hash; absolute session TTL (default 24h) with 5-minute throttled `last_used_at`; single-use verification tokens (default 24h TTL) with atomic consumption and reissue invalidating prior unconsumed tokens; fixed-window in-process rate limits; `EmailSender` boundary with development-only file outbox and no production provider. The API now opens the PostgreSQL pool at startup.
- **P1.1f (resolved):** membership lifecycle and invitations — `organisation_invitations` with lowercased email, `admin`/`member` role constraint, unique SHA-256 token hash, TTL (default 7d, max 30d), accepted/revoked timestamps, composite tenant FK to memberships, partial unique pending-per-organisation/email index and manager-only RLS (runtime `SELECT` only); narrow `SECURITY DEFINER` membership/invitation functions with fixed empty `search_path`, qualified objects, revoked `PUBLIC` and context-derived identity; permission matrix with owner/admin/member rules, no self-promotion, owner never invitable, ≥1 active owner invariant and atomic ownership transfer under the organisation-row lock; transactional encrypted `invitation_outbox` (versioned AES-256-GCM keyring, canonical AAD, 71-byte ciphertext for the 43-char token, nullable crypto-shredded payload with `payload_purged_at`, state-transition and 100-row active cap triggers) delivered by an in-process `setu_worker` via `InvitationSender` with `FOR UPDATE SKIP LOCKED` leasing, exponential backoff (max 8 attempts), lease fencing and graceful shutdown release; acceptance/revocation immediately cancels and shreds queued rows; no production email provider is implemented.
- **P1.2 (resolved):** local containerised development stack — multi-stage non-root `Dockerfile` (UID/GID `10001`, static binaries + migrations only); `compose.yaml` with PostgreSQL 18 (`127.0.0.1` binding), one-shot `bootstrap` and `migrate` services under `tools` profile and a hardened `api` service (`read_only`, `tmpfs`, `cap_drop: ALL`, `no-new-privileges`); separate admin/bootstrap, schema-owning `setu_migration` and restricted `setu_runtime` credentials with API receiving only `SETU_DATABASE_URL` and `migrate` receiving only `SETU_MIGRATION_DATABASE_URL`; explicit migrations; named volumes retained by `stop`/`down` and volume-name overrides for isolated runs.
- **P1.3 (resolved):** GitHub Actions CI and quality gates — single workflow `.github/workflows/ci.yml` on `pull_request` and `push` targeting `main` plus `workflow_dispatch` (branch model: `setu-backend` is the working branch; CI and any future CD target `main`); jobs separated by concern (Go quality, PostgreSQL integration, Docker build/smoke, Compose/Makefile verification, `govulncheck`, PR-only dependency review); per-run random passwords masked via `::add-mask::` and stored in `GITHUB_ENV`, ephemeral Docker containers on dynamic loopback ports with health checks, `_test` database suffix guards, explicit migrations as `setu_migration`, tests and APIs as `setu_runtime`, no skipped integration tests and `if: always()` cleanup; isolated Compose projects/volumes/ports so default developer volumes are never touched; SHA-pinned actions (enforced by `sha_pinning_required` on the repository), `persist-credentials: false`, read-only `contents: read` token and concurrency cancellation for superseded PR runs only. In P1.3, security scans (`govulncheck` exit 3, Trivy `exit-code: 0`) were report-only under the Go `1.26.1` stdlib/Alpine baseline and branch protection was not enabled. No frontend CI (`web/` placeholder), no image publishing and no deployment.
- **P1.3.1 (resolved):** Go toolchain patch upgrade to `1.26.12` synchronised across `go.mod` (`go 1.26.12`), `Dockerfile` build stage (`golang:1.26.12-alpine3.24`) and CI `GO_VERSION: '1.26.12'`, with no unrelated dependency changes (`go.sum` unchanged) and Go minor still `1.26`. Runtime stays on Alpine `3.22` with `apk upgrade --no-cache` so OS packages receive Alpine 3.22 security fixes (busybox `1.37.0-r24`, `libssl3`/`libcrypto3` `3.5.10-r0`, `zlib` `1.4-r0`); non-root UID/GID `10001`, CA certificates, read-only filesystem compatibility, both static binaries and migrations are preserved. Security scans are now **blocking**: `govulncheck` passes only on exit `0` (measured exit `0` on Go `1.26.12`, resolving all 24 reachable stdlib advisories from Go `1.26.1`; 0 third-party advisories) and Trivy fails on any `HIGH,CRITICAL` vulnerability fixed or unfixed (`exit-code: '1'`, `ignore-unfixed` removed, no `.trivyignore`; 0 findings across all severities locally). `setu-backend` branch protection enabled via GitHub API and verified: required PR (`required_approving_review_count: 0` to avoid solo self-review deadlock), `strict: true` up-to-date requirement, all six exact CI job check names (`app_id: 15368`), force-push and deletion blocked, `restrictions: null`, `enforce_admins: false` (ordinary non-admin contributors cannot bypass; repository admin retains push/merge ability). Because branch-filtered PR workflows stay `Pending` forever on GitHub protected branches, `pull_request.branches` now includes both `main` and `setu-backend` so PRs into `setu-backend` execute all required checks including `Dependency review` (job-conditional skips report `Success` and satisfy required checks). `main` branch protection remains **not enabled** (out of P1.3.1 scope). Remaining accepted risks and a pre-existing invitation-creation timestamp flake (`organisation_invitations_revoked_check`, deferred because migrations/schemas were frozen in P1.3.1) are documented in `docs/LOCAL_DEVELOPMENT.md`.
- **P1.3.2 (resolved):** invitation timestamp concurrency fix — migration `000006_invitation_timestamp_concurrency` `CREATE OR REPLACE`s `setu_create_invitation`, `setu_revoke_invitation` and `setu_accept_invitation` to stamp `revoked_at`/`accepted_at`/`updated_at`/`created_at`/`expires_at` with `pg_catalog.clock_timestamp()` captured only after the relevant row locks are held, eliminating the intermittent `organisation_invitations_revoked_check` (SQLSTATE `23514`) failure where a transaction-start `now()` predating a concurrently committed invitation's `created_at` produced `revoked_at < created_at`. Signatures, `SECURITY DEFINER`, empty `search_path`, ownership, ACLs, RLS and all constraints are unchanged; the down migration restores the exact `000005` bodies losslessly. Regression coverage lives in `internal/platform/database/invitation_timestamp_concurrency_integration_test.go` (deterministic lock-wait barriers via `pg_blocking_pids`, no arbitrary sleeps) and the pre-existing flake note in `docs/LOCAL_DEVELOPMENT.md` is resolved.
- **P1.4b (resolved):** durable transactional invitation outbox with AES-256-GCM versioned keyring, dedicated `setu_worker` role (five `SECURITY DEFINER` functions, no direct table privileges), in-process worker, cancellation/crypto-shred on acceptance/revocation, retry/backoff/lease fencing and local Compose/CI wiring; see [docs/INVITATION_OUTBOX_DESIGN.md](INVITATION_OUTBOX_DESIGN.md).
- **P1 (pending):** production email provider and delivery configuration; shared rate-limit store and trusted-proxy/client-IP policy; readiness check; RLS policies and scoped repositories for future tenant-owned business tables; production role/secret provisioning automation; credential encryption key management choice (cloud KMS vs. self-managed key); password reset and verification-resend flows.
- **P2:** connector contract shape; OAuth callback and token lifecycle implementation; handling of arbitrary versus templated Excel workbook structures.
- **P3:** queue library and Redis data structures; workflow definition schema and mapping expression model; concurrency and rate-limit policy defaults.
- **P4:** agent transport protocol and enrolment mechanism; TallyPrime interface; Windows packaging.
- **Cross-cutting:** OpenTelemetry exporter backend and metrics stack; deployment target and environment topology; backup and disaster-recovery targets.
