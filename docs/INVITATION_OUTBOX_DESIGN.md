# Setu P1.4a — Durable Invitation Outbox Architecture & Security Design

**Status:** Approved P1.4a design proposal (no implementation in P1.4a). P1.4b implemented the core outbox below; see **Implementation reconciliation (P1.4b)** for the deliberate deltas from this original proposal. Further phasing is in P1.4b–P1.4d below.

---

## Implementation reconciliation (P1.4b)

P1.4b implemented the design above with these deliberate refinements, which take precedence wherever the original proposal differs:

- **Token and ciphertext:** the encrypted plaintext is the exact 43-character base64url token string (not its 32 decoded bytes), so `encrypted_payload` is `12-byte nonce || 43-byte token || 16-byte GCM tag = 71 bytes`. `token_hash` remains `SHA-256` over the same base64url string.
- **AAD:** canonical length-prefixed encoding over domain separator, `key_version`, `outbox_id`, `invitation_id`, `organisation_id`, `token_hash`, `email`, `role`, `created_at` and `expires_at` (UTC microseconds). `key_version` is authoritative from the database column, not from AAD.
- **Two-phase definer enqueue:** PostgreSQL cannot `CREATE OR REPLACE` a function with a changed signature, so the old 4-argument `setu_create_invitation` is dropped and replaced by `setu_reserve_invitation(text,text,bytea,integer,uuid,uuid,text)` + `setu_insert_invitation_outbox(uuid,uuid,text,bytea)` inside one transaction. The API pre-generates both UUIDs; `setu_reserve_invitation` takes `FOR UPDATE` on the `organisations` row (consistent lock order) and returns authoritative `created_at`/`expires_at` via `clock_timestamp()` after lock acquisition, eliminating the AAD circular dependency and timestamp inversion under contention.
- **Accept/revoke cancellation:** `invitation_outbox_cancel_check` on `organisation_invitations` calls `setu_cancel_invitation_outbox` immediately when `accepted_at` or `revoked_at` is set, in addition to claim-time and pre-send invalidation.
- **Claim signature and attempt cap:** `setu_claim_invitation_outbox(integer,integer,text)` takes no caller-supplied `max_attempts`; the column default/check (`max_attempts = 8`) is the single authoritative limit. Exhausted lease reclamations transition directly to `permanent_failed` with crypto-shred.
- **Worker functions:** `setu_worker` has `EXECUTE` on five narrow definer functions (adding `setu_release_invitation_outbox(uuid,uuid)` for graceful shutdown releases); `VerifyWorkerRole` asserts this exact set, role attributes, zero direct table privileges, no role membership, `search_path=""` and no `PUBLIC EXECUTE`.
- **Keyring file mode:** `LoadKeyring` requires `mode & 0o077 == 0` (owner-only access). Local dev generates a git-ignored `0444` keyring inside a `0700` directory so the non-root Compose API user (`10001:10001`) can read the read-only bind mount on any Docker host; `scripts/api-entrypoint.sh` copies that mount into the private tmpfs at `/tmp/setu-outbox-keyring.json` with mode `0400` owned by `10001:10001` before launching `setu-api`, so `LoadKeyring` sees an owner-only file without weakening its check.
- **State constraints:** `encrypted_payload` is nullable (NULL == crypto-shredded), `payload_purged_at` records shred time, and a `SECURITY DEFINER` trigger enforces the state transition graph. Per-organisation active cap is 100 pending/processing/retryable_failed rows.
- **Scope:** P1.4b retains `InvitationSender` for development delivery (with optional `SendInvitationWithKey` idempotency), adds no production email provider, webhooks, Redis, general-purpose outbox, auth/password-reset outbox, MFA, OAuth or frontend. Worker runs in-process under `SETU_WORKER_DATABASE_URL`; `cmd/migrate` applies migrations explicitly (no startup auto-migrations). The `000007` down migration is intentionally destructive to outbox rows while restoring exact 000006 function bodies and ACLs.
---

## 1. Where invitation creation and delivery happened before P1.4b (P1.4a baseline)

Inspected: `internal/organisation/{invitation_service.go,invitation_email.go,tokens.go,types.go,service.go,config.go,errors.go,errors_map.go}`, `internal/httpserver/membership_http.go`, `internal/platform/database/{database.go,tenant_context.go,runtime_role.go,config.go}`, `migrations/000004*`, `000005*`, `000006*`, `cmd/api/main.go`, `internal/auth/email.go`, `scripts/bootstrap-local-db.sql`, `compose.yaml`, `Makefile`, `.github/workflows/ci.yml`, `docs/ARCHITECTURE.md`, `docs/DATABASE.md`, `README.md`.

| Concern | Current location | Detail |
| --- | --- | --- |
| HTTP invite / list / revoke / accept | `internal/httpserver/membership_http.go:245,270,290,306` | `POST .../invitations` → `201` with `invitationResponse` (no token); `DELETE .../invitations/{id}` → `204`; `POST /api/v1/invitations/accept` rate-limited 30/IP/15m. |
| Invitation creation + **synchronous delivery** | `internal/organisation/invitation_service.go:17–67` | Generates 32-byte base64url token (`tokens.go`), SHA-256 hashes it, opens `database.WithOrganisationContext` (one tx), calls `public.setu_create_invitation($1..$4)`, then calls `s.invitationSender.SendInvitation(...)` **inside the same tx** with `rawToken`. Any send error → `ErrInvitationDeliveryUnavailable` → `503` and rollback. |
| DB creation/reissue | `migrations/000005_membership_lifecycle_and_invitations.up.sql` (`setu_create_invitation`), rewritten in `000006` with `clock_timestamp()` | `SECURITY DEFINER`, `SET search_path = ''`, context-derived user/org, revokes prior pending invitation for `(organisation_id, email)`, inserts a new row with `uuidv7()`, `expires_at = now + ttl`, 32-byte unique `token_hash`. |
| DB revoke / accept | `setu_revoke_invitation`, `setu_accept_invitation` (000005 + 000006) | Definer functions; accept requires global user context (no org setting), locks invitation/org/membership, checks `accepted_at/revoked_at/expires_at <= clock_timestamp()`, verified matching email, single-use consumption + membership insert in one tx. |
| Delivery boundary | `internal/organisation/invitation_email.go` | `InvitationSender{Available(), SendInvitation(ctx, InvitationEmail{To, OrganisationName, Role, Token, ExpiresAt})}`. Default `UnavailableInvitationSender` fails closed; `FileInvitationSender` (dev only, `SETU_AUTH_DEV_EMAIL_DIR`) writes mode-`0600` JSON containing the **plaintext token** into a `0700` dir. |
| Wiring | `cmd/api/main.go:50–78` | `VerifyRuntimeRole`, `auth.NewEmailSender`, `organisation.NewInvitationSender(authCfg.DevEmailDir)`, `organisation.NewService(...)`. |
| Transaction helper | `internal/platform/database/tenant_context.go` | `WithUserContext` / `WithOrganisationContext` set `setu.user_id` and `setu.organisation_id` with `set_config(..., true)` (transaction-local). |
| Roles / RLS | `migrations/000004`, `000005`, `scripts/bootstrap-local-db.sql`, `runtime_role.go` | `setu_migration` owns schema/objects; `setu_runtime` is non-owner, no `BYPASSRLS`, `SELECT`-only on the three tenant tables, no direct tenant writes; all writes via narrow definer functions with `PUBLIC` execute revoked. `organisation_invitations_select_managers` restricts invitation visibility to active owners/admins in org context. |
| Config / secrets | `internal/config`, `internal/auth/config.go`, `internal/organisation/config.go`, `database/config.go` | Env-only, fail-fast validation, URL/password redaction in errors. No secret manager, no KMS, no encryption keys, no production email provider. |

**Why `InvitationSender` is unsuitable for an outbox:** it is a synchronous, in-transaction call whose only failure mode rolls back the invitation. It has no durable intent, no attempt state, no lease/idempotency key, no retry classification, and it hands the raw token to whatever is in-process during the HTTP request. It must be replaced (not extended) by an outbox enqueue at creation time and a separate provider-facing delivery path.

`auth.EmailSender` (registration verification) remains synchronous in P1.4; explicitly out of scope.

---

## 2. Transactional outbox model

### Core decision: enqueue inside the existing creation transaction

`Service.CreateInvitation` generates the raw token, encrypts the **minimum payload** (Section 3), and calls an extended `public.setu_create_invitation(p_email, p_role, p_token_hash, p_ttl_seconds, p_key_version, p_encrypted_payload)` inside `database.WithOrganisationContext`. That single definer function:

1. Revalidates context and caller role (unchanged).
2. Revokes any prior pending invitation for `(org, email)` and **cancels its undelivered outbox row(s)** in the same transaction.
3. Inserts the new `organisation_invitations` row.
4. Inserts exactly one `invitation_outbox` row referencing that invitation (`status = 'pending'`, `key_version`, `encrypted_payload`, stable `idempotency_key`), then returns the invitation plus outbox ID.

No external email call happens on this path. Properties:

- **Atomicity:** invitation + outbox share one PostgreSQL transaction; commit makes both visible, rollback removes both. No email can ever be sent before commit (only the worker reads committed outbox rows).
- **No silent loss:** a committed invitation always has an outbox row in a non-terminal state (or a cancelled one only if the invitation itself was revoked/expired/consumed). Constraint: `invitation_outbox.invitation_id` is `UNIQUE NOT NULL` with `ON DELETE RESTRICT`.
- **No duplicate invitations from retries:** workers never insert invitations; they only transition outbox rows. Reissue is still an explicit API action (revoke old + insert new), never a worker side-effect.
- **Revocation / reissue / consumption:** `setu_revoke_invitation` cancels the linked outbox row in the same transaction; a periodic `setu_expire_invitation_outbox()` cancels rows whose invitation is expired, accepted, or revoked. Cancellation also clears `encrypted_payload` immediately (crypto-shred).
- **Validity at delivery time:** the claim function joins `organisation_invitations` and `organisations` and returns a row only when `accepted_at IS NULL AND revoked_at IS NULL AND expires_at > clock_timestamp() AND organisations.status = 'active'`; invalid claimed rows are moved straight to `cancelled`. A second validity check runs immediately before the provider call to shrink the revoke/claim race.

**Clock rule:** all lease, retry, and expiry evaluations use `pg_catalog.clock_timestamp()`, never transaction-start `now()` — directly applying the lesson from migration `000006`.

### Outbox state machine

| State | Meaning | Legal outgoing transitions | Trigger / guard |
| --- | --- | --- | --- |
| `pending` | Committed, ready for first attempt (`next_retry_at <= clock_timestamp()`) | `processing`, `cancelled` | Claim by worker; or invitation revoked/expired/consumed/reissued |
| `processing` | Leased by worker `lease_owner` with fencing `claim_token`, `lease_expires_at` in future | `delivered`, `retryable_failed`, `permanent_failed`, `pending` (lease reclaim → new claim), `cancelled` | Fenced completion/failure by same `claim_token`; lease expiry; cancellation |
| `retryable_failed` | Transient failure; `next_retry_at` set by backoff | `processing`, `cancelled` | Backoff elapsed; or cancellation |
| `delivered` | Provider accepted message; `provider_message_id` recorded | *terminal* | Fenced success (or idempotency replay) |
| `permanent_failed` | Permanent provider error, poison message (`attempts >= max_attempts`), or missing/invalid decryption key | *terminal* | Fenced failure; payload cleared |
| `cancelled` | Invitation revoked, expired, consumed, superseded by reissue, or operator cancelled | *terminal* | Same tx as revoke/reissue; expiry sweep; payload cleared |

Concurrency control:

- **Single atomic claim** with `FOR UPDATE OF o SKIP LOCKED LIMIT N` on a CTE selecting `pending`/`retryable_failed` due rows **and** `processing` rows whose `lease_expires_at < clock_timestamp()` and `attempts < max_attempts`. Row locks serialise concurrent workers; `SKIP LOCKED` avoids contention.
- Each claim increments `attempts`, generates a fresh `claim_token = pg_catalog.gen_random_uuid()`, sets `lease_owner` and `lease_expires_at`, and returns the encrypted payload + AAD context. A reclaimed row's old lease is fenced: the crashed worker's later `complete`/`fail` call carries the old `claim_token` and updates **0 rows**, so it must stop and never retry on its own.
- Every completion/failure statement is `UPDATE ... WHERE id = $1 AND status = 'processing' AND claim_token = $2`, returning rowcount; `0` means "fenced or cancelled — stop".
- `max_attempts` (default 8, stored per row) bounds claims including lease reclaims. On reclaim where `attempts >= max_attempts` → `permanent_failed` (poison).
- Retry scheduling: exponential backoff with equal/full jitter, `next_retry_at = clock_timestamp() + random() * min(cap, base * 2^(attempts-1))`, base 30s, cap 30m; provider `Retry-After` clamped to `[base, cap]`. Injectable clock/jitter for deterministic tests.

---

## 3. Encryption and key management

### Alternatives evaluated

| Option | Pros | Cons | Verdict |
| --- | --- | --- | --- |
| Plaintext email/token in `outbox.payload` | Simplest | Violates requirement; DB/backup/log readers get bearer tokens | **Reject** |
| Full envelope encryption: per-row DEK wrapped by versioned KEK, no external KMS | Clean KEK rotation without re-encrypting payloads; aligns with P3 credential design | Extra wrapped-DEK column, two AEAD operations, more rotation/key-loss surface; with one local KEK wrapping all DEKs, blast radius is unchanged | Defer; schema kept envelope-ready |
| **Versioned direct KEK AEAD (AES-256-GCM) of minimum payload, keyring injected from secret file** | Stdlib crypto, no new dependency, simple audit, zero-downtime key rotation by version, bounded ciphertext lifecycle | Key compromise exposes outstanding tokens; rotation ends only after old-version rows drain/purge | **Recommend for P1.4** |
| External KMS (AWS/GCP KMS, Vault) | Hardware-backed key custody, encrypt-only API for writer, decrypt-only for worker, fine audit | New cloud/IAM/VPC dependency, cost, availability coupling, local/Colima + CI complexity; Setu has no production deployment automation yet | Defer to P3 credential encryption; revisit when unified key hierarchy is needed |

### Recommendation

**Payload:** encrypt **only the 32-byte raw invitation token**, not the whole email. The worker resolves `email`, `role`, `expires_at`, `organisation_id`, and `organisation_name` from the authoritative `organisation_invitations` and `organisations` rows at claim/send time through definer functions. This means: no stale PII copy, no organisation name or email at rest in the outbox, cancellation/expiry automatically removes valid delivery targets, and the ciphertext is a fixed ~60 bytes (`12-byte nonce || 32-byte token || 16-byte GCM tag`).

**AEAD:** AES-256-GCM (`crypto/aes` + `crypto/cipher`), fresh 96-bit `crypto/rand` nonce per encryption, stored as `encrypted_payload bytea` with `key_version text` alongside. **AAD** is a canonical length-prefixed encoding (not JSON) of `(domain separator, key_version, outbox_id, invitation_id, organisation_id, token_hash, email, expires_at_unix_ns, role)`. This cryptographically binds the ciphertext to its exact row and prevents swapping ciphertext between outbox rows or tenants if a reader ever gains table access. Decryption failure → `permanent_failed` with safe error class `payload_invalid`; never log ciphertext, nonce, AAD, or plaintext.

**Key hierarchy and injection:** a dedicated **outbox-only** 256-bit KEK (never reused for P3 connection credentials), stored in a versioned keyring JSON injected as a read-only secret file (`SETU_OUTBOX_KEYRING_FILE`, mode `0400`; `SETU_OUTBOX_KEY_VERSION` selects current version), e.g. `{"current":"k1","keys":{"k1":"<base64url 32 bytes>"}}`. Local dev generates a gitignored key file once (mode `0600`); production injects from a secret manager. Never in `compose.yaml`, `Dockerfile`, `.env.example`, Git, DB, logs, or CI output. Fail fast at startup on missing file, malformed JSON, wrong key length, or unknown current version.

**Rotation:** add `k2` to the keyring, set `current = k2`. New outbox rows use `k2`; in-flight `k1` rows still decrypt until delivered, cancelled, or purged. `SELECT DISTINCT key_version FROM invitation_outbox` tells operators when `k1` can be retired. No re-encryption of payloads is needed because outbox retention is bounded (max invitation TTL 30 days; retry horizon far shorter) and terminal rows are crypto-shredded. Zero downtime, no KMS required.

**Key loss / recovery:** if a row's `key_version` is absent from the keyring, the worker marks it `permanent_failed` (`encryption_key_unavailable`) and alerts; no plaintext fallback, no retry storm. Recovery is to reissue the invitation (revoke → new token + new outbox row under current key) or restore the key from an independent, separately access-controlled key backup. DB backups without keys yield undecryptable ciphertext by design; keys must never be backed up in the same store as the DB.

**API vs worker key access:** the API must encrypt before the DB write and the worker must decrypt to send, so both processes require the outbox-scoped KEK. Separation is achieved by (a) a key dedicated to invitation outbox only, (b) separate database roles, and (c) keeping the worker in-process in the initial modular monolith deployment, with an optional `cmd/worker` split in P1.4d. If KMS is adopted later, the same keyring interface can be backed by separate `encrypt`-only and `decrypt`-only key permissions.

---

## 4. Worker architecture

PostgreSQL-backed only — **no Redis**.

- **Claim:** `public.setu_claim_invitation_outbox(p_limit integer, p_lease_seconds integer, p_max_attempts integer, p_worker_id text)` — one transaction, `FOR UPDATE OF o SKIP LOCKED`, returns valid deliverable rows (outbox ID, `claim_token`, `key_version`, `encrypted_payload`, AAD fields, `attempts`), and cancels any invalid claims in the same transaction. Batch size 10; poll every 1s when work was found, up to 5s when idle, with small jitter.
- **Lease:** default 60s, ≥6× provider timeout (10s total: 3s connect, 10s overall). `lease_expires_at` uses `clock_timestamp()`. No heartbeats needed at this duration; a worker exceeding the lease is presumed dead and its row is reclaimed.
- **Crash recovery:** lease expiry + `claim_token` fencing handles both hard crashes and stalls. Late `complete`/`fail` from a fenced worker is a no-op (0 rows updated) and the worker stops that message without further sends.
- **Pre-send validation:** `public.setu_worker_validate_delivery(p_outbox_id uuid, p_claim_token uuid)` re-checks invitation/organisation validity and lease ownership immediately before the provider call. If false → cancel/fail without sending.
- **Retries:** `public.setu_fail_invitation_outbox(p_outbox_id, p_claim_token, p_error_class, p_retryable, p_retry_after_seconds)` implements backoff + jitter, `permanent_failed` for permanent classes or attempt exhaustion. Poison messages park in `permanent_failed` with a safe error class, emit an alert/metric, and are recovered operationally by reissuing the invitation.
- **Provider timeouts:** context-bound per send (`10s`); timeout classified as `retryable_failed` (`timeout`), never as an indeterminate `delivered`.
- **Graceful shutdown:** on `SIGINT`/`SIGTERM`, stop claiming, cancel the polling loop, let in-flight sends drain with a bounded deadline (e.g. 30s); if cancelled before the provider call, release the lease as `pending` with `next_retry_at = clock_timestamp()` rather than marking a terminal state; close DB pools last. Multiple replicas are safe via `SKIP LOCKED`.

---

## 5. Delivery guarantees

**Achievable semantics: at-least-once external delivery, with terminal parking on permanent failure.** A committed outbox row is attempted until `delivered`, `cancelled`, or `permanent_failed`; duplicates are possible.

**Why exactly-once email is impossible here:** PostgreSQL can only make *database state changes* atomic with the outbox row. Calling an external mail provider is outside the PostgreSQL transaction; there is no distributed two-phase commit between Setu's database and an SMTP/HTTP provider. Any acknowledgment can be lost, and the worker can crash after the provider accepted the message but before `setu_complete_invitation_outbox` commits. A second worker then sees an expired lease and retries — the canonical failure window:

1. Worker A claims row (attempt 1, `claim_token = t1`), decrypts token, calls provider.
2. Provider accepts and returns `202`/`250`.
3. Worker A crashes (or its completion transaction fails) before recording `delivered`.
4. Lease expires; Worker B claims the same row (attempt 2, `claim_token = t2`) and sends again.

Mitigations:

1. **Provider idempotency (preferred):** pass a stable `Idempotency-Key` derived from `outbox.id` on every attempt of that row (reissue creates a new outbox row and therefore a new key, which is a genuinely new delivery intent). Provider replays / `409` conflict with the original `provider_message_id` are mapped to `delivered`. Evaluated as a first-class provider selection criterion.
2. **Safe duplicate policy when unsupported:** duplicates are non-destructive by construction — the invitation is single-use with a unique `token_hash`, acceptance is atomic and revokes/consumption-checks under row lock, and no membership or new token is created by sending. A second email with the same valid link is harmless; a stale email after revoke/expiry contains a token acceptance rejects. Copy should state "if you have already joined, you can ignore this message". Bound duplicates with lease ≫ provider timeout, claim-token fencing, pre-send validation, per-recipient rate limits, and a bounded retry horizon (default ~24h, well inside max 30-day invitation TTL).
3. **Ciphertext retention for the duplicate window:** `encrypted_payload` is cleared immediately on `cancelled`/`permanent_failed`, but retained on `delivered` until after the provider idempotency window (e.g. 24h) and purge, so a crashed worker's duplicate can be reconciled without losing the token.
4. **Provider webhooks (optional, P1.4d):** signature-verified `message.delivered`/`bounce` events provide telemetry and bounce classification, deduplicated on event/message ID. Never the sole source of truth for outbox state, because webhooks can be lost or delayed.

---

## 6. Security and tenancy

### RLS and role boundaries

| Role | Tenant table access | Outbox access | Functions |
| --- | --- | --- | --- |
| `setu_migration` (owner, no `BYPASSRLS`) | Full ownership; bypasses RLS as owner (existing accepted design, no `FORCE`) | Owns table; cleanup/ops only | Owns all `SECURITY DEFINER` helpers |
| `setu_runtime` (API, current grants **unchanged**) | `SELECT` only, RLS-enforced (manager-only invitation policy) | **No direct privileges at all** — enqueue/cancel happen inside `setu_create_invitation` / `setu_revoke_invitation` | Existing executes only; no worker function executes |
| `setu_worker` (new, dedicated) | **Zero direct privileges** on `organisations`, `organisation_memberships`, `organisation_invitations`, `users`, `user_sessions`, `email_verification_tokens`; no tenant context needed | Zero direct table privileges; access only via narrow definer functions | `USAGE ON SCHEMA public` + `EXECUTE` only on `setu_claim_invitation_outbox`, `setu_worker_validate_delivery`, `setu_complete_invitation_outbox`, `setu_fail_invitation_outbox` |

`setu_worker` attributes: `LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOINHERIT NOREPLICATION NOBYPASSRLS`, not a member of `setu_migration` or `setu_runtime`, owns no objects. `VerifyWorkerRole` fails startup on any violation, mirroring `VerifyRuntimeRole`. Existing RLS policies and runtime grants are **not weakened**. The outbox is an internal/global table like `user_sessions` (no tenant RLS policy), protected by zero direct grants and owner-owned definer functions with `SET search_path = ''`, fully qualified names, and `REVOKE ALL ... FROM PUBLIC`.

**Recommendation: dedicated `setu_worker`, not reused `setu_runtime`.** Reusing `setu_runtime` would give a background process auth-table DML and invitation-management function executes it does not need, and would require new outbox write grants on the HTTP role. Separate roles allow independent credential rotation, revocation, and audit. Initially both pools can live in the single `cmd/api` process (modular monolith); `SETU_WORKER_DATABASE_URL` holds only the `setu_worker` credential, and `cmd/api` never passes `SETU_MIGRATION_DATABASE_URL` to the worker component. Trade-off: in-process deployment means an API compromise reaches both roles and the outbox KEK; P1.4d's optional `cmd/worker` split closes that.

### Confidentiality, logging, abuse, retention

- **Token confidentiality:** raw token exists only in API process memory (generation → encryption), inside the AEAD ciphertext, and in the worker's memory immediately before the provider call. Plaintext never appears in any ordinary column, `token_hash` stays SHA-256-only, and `FileEmailProvider` (dev) writes mode-`0600` files in a `0700` dir and is rejected in production.
- **Logs / traces / errors / metrics:** logging uses IDs (`outbox_id`, `invitation_id`, `organisation_id`), `provider_message_id`, and error class only — never token, token_hash, ciphertext, AAD, email address, or raw provider response body (which may echo request headers). Provider adapter errors are classified into a safe `FailureClass` plus a sanitised message. Capture-log tests assert absence of the raw token and its hash. Metrics carry only non-sensitive labels (`status`, `error_class`, `key_version`), never card labels.
- **Rate limits / abuse:** keep existing in-process limits; add invite-creation caps (per organisation and per inviter, e.g. 20/org/hour), a DB-enforced cap on pending outbox rows per organisation, worker global concurrency cap, per-recipient cooldown, and a provider circuit breaker on `auth`/5xx storms. In-process limits remain per-replica until a shared store exists (existing known limitation).
- **Retention / cleanup:** `setu_purge_invitation_outbox()` deletes terminal rows older than retention (proposed: 24h grace after `delivered`, then 30 days total; 30 days for `permanent_failed`/`cancelled`, aligned with max invitation TTL), verifying `encrypted_payload IS NULL` for `cancelled`/`permanent_failed` and nulling it for aged `delivered` rows. Invitation history in `organisation_invitations` remains retained for audit as today.

---

## 7. Provider abstraction

Two distinct layers; no vendor structs cross the boundary:

```go
// domain (internal/email)
type Message struct {
    To, Subject, TextBody string
    IdempotencyKey        string // stable outbox ID; empty if unsupported
    Timeout               time.Duration
}
type Result struct{ ProviderMessageID string }
type FailureClass string // transient | rate_limited | timeout | auth | invalid_recipient | permanent | payload_invalid | key_unavailable
type Provider interface {
    Send(ctx context.Context, msg Message) (Result, error)
    SupportsIdempotency() bool
    MaxConcurrency() int
}
```

- `internal/outbox` owns rendering (subject/body from decrypted token + DB-loaded invitation data) and maps vendor errors into `FailureClass` via an adapter in `internal/email/<vendor>`. The adapter translates `Message` → vendor SDK request, sets the `Idempotency-Key`, enforces TLS and the context timeout, extracts `provider_message_id` and `Retry-After`, and scrubs error bodies.
- Requirements: idempotency on send (strong preference), stable provider message ID, distinguishable retryable vs permanent error taxonomy (5xx/429/timeout vs 400/403/422/invalid recipient), explicit timeout, rate-limit/rate-limit headers, signed webhooks for bounce/delivery telemetry, sandbox mode for CI, credentials injected via secret file/env (never DB).
- **No provider selected in P1.4a.** Selection criteria: idempotency support, error classification quality, India-region deliverability and reputation management, rate-limit transparency, data residency, webhook signature scheme, operational simplicity, cost — not popularity. Local development uses `FileEmailProvider` behind the same interface.

---

## 8. Testing strategy

Unit tests (`-tags` off) cover keyring parsing/validation, AES-GCM round-trip and AAD binding, error classification, backoff calculation, message rendering, and provider adapters with fake HTTP servers. **All tests involving transaction or concurrency behaviour use real PostgreSQL 18** under the existing `-tags=integration` harness and `_test` database; CI's "no skipped tests" policy applies. Add `SETU_TEST_WORKER_DATABASE_URL` (`setu_worker`) alongside the existing migration/runtime test URLs; integration tests reset only objects they create.

| Requirement | Test |
| --- | --- |
| Atomic invitation + outbox creation | Runtime role creates invitation → exactly one `pending` outbox row, `key_version = current`, ciphertext contains no raw token, `token_hash = SHA-256(token)`; reissue/revoke cancels prior outbox row in same tx. |
| Transaction rollback | Force error after `setu_create_invitation` (and separately fail outbox insertion via invalid key version/oversized payload) → neither invitation nor outbox row exists. |
| Concurrent workers | N concurrent claim calls against real PG → every row claimed once, no duplicate `processing` claims, distinct `claim_token`s, `SKIP LOCKED` no contention errors. |
| Lease expiration | Short test lease / migrated `lease_expires_at` → no reclaim while active; after expiry second worker reclaims; first worker's stale completion updates 0 rows. |
| Worker crash recovery | Claim without completion (simulated crash), lease expiry, restart → reclaimed and delivered to completion. |
| Retry limits | Fake transient-failing provider → attempts reach `max_attempts`, state `permanent_failed`, no further claims; backoff/jitter within bounds using injected clock. |
| Provider timeouts | Provider blocks past context timeout → `retryable_failed` (`timeout`), lease released, retry scheduled, no token in logs/errors. |
| Duplicate delivery | Provider accepts then worker crashes before `complete`: (a) idempotent fake provider → single provider message, `delivered`; (b) non-idempotent fake → two sends, but acceptance of token still single-use and revoked/expired tokens rejected; replay `409` maps to `delivered`. |
| Revoked invitations | Revoke before claim and during `processing` → outbox `cancelled`, claim skips, pre-send validation returns false, acceptance rejects token. |
| Expired invitations | Expiry sweep / clock control → `cancelled`, never decrypted or sent, acceptance rejects. |
| Encryption / decryption | Round-trip; unique nonces; tampering with `key_version`, `token_hash`, `email`, `expires_at`, or swapping ciphertext across rows fails AAD check; ciphertext never contains token bytes. |
| Key rotation | Encrypt under `k1`, rotate keyring to `k2` keeping `k1` → old rows decrypt, new rows use `k2`, `k1` rows drain/purge, retire `k1`; zero-downtime assertion. |
| Missing / invalid keys | Startup fails fast on missing, malformed, wrong-length, or unknown current version; claiming a row with retired `key_version` → `permanent_failed` (`key_unavailable`), no plaintext fallback. |
| Tenant isolation | `setu_worker` cannot read/write tenant tables or execute `setu_create_invitation`; AAD blocks cross-tenant ciphertext substitution; `setu_runtime` has no outbox privileges; existing RLS denial tests still pass. |
| Runtime & worker privilege boundaries | `VerifyWorkerRole` accepts `setu_worker`, rejects `setu_runtime`/`setu_migration`/superuser/`BYPASSRLS`; `setu_worker` denied DDL, role/policy changes, `schema_migrations`, direct outbox payload updates; `VerifyRuntimeRole` unchanged and still passes. |

---

## 9. Threat model

**Assets:** raw invitation tokens (bearer credentials for org membership), outbox ciphertext, outbox KEK, DB/worker/migration credentials, provider credentials, tenant email/roster data, logs/metrics.

| Threat / adversary | Attack path | Mitigation |
| --- | --- | --- |
| External attacker: token guessing / enumeration | Brute-force acceptance, guess pending emails | 256-bit tokens, generic `400` for all invalid states, rate limits, no token in API responses |
| External attacker: invite/email abuse | Flood invitations to exhaust provider quota or spam victims | Role check (owner/admin), email/role validation, per-org/inviter limits, per-org pending outbox cap, worker concurrency cap, circuit breaker |
| Compromised `setu_runtime` / API RCE | Read outbox payloads or bypass encryption | No outbox table grants for runtime; definer-only enqueue; token encrypted before leaving API memory |
| Compromised `setu_worker` / worker RCE | Read all tenant invitations, forge completions, alter payloads | Zero direct tenant/outbox grants; narrow definer functions with validity + `claim_token` checks; no `BYPASSRLS`, no role membership, no DDL; outbox-scoped KEK only |
| DB reader (backup theft, migration-role compromise) | Extract raw tokens from outbox | AEAD ciphertext only, no plaintext token column, crypto-shred on terminal states, separate key backup; migration-owner RLS bypass remains an accepted existing risk (no `FORCE`) |
| Key compromise / loss | Decrypt outstanding tokens, or permanently undeliverable queue | Outbox-only KEK (isolated from future credential keys), short ciphertext lifetime, versioned rotation, fail-closed on missing key, recovery by reissue |
| Ciphertext substitution / cross-tenant confusion | Swap `encrypted_payload` between outbox rows | AAD binds `key_version`, `outbox_id`, `invitation_id`, `organisation_id`, `token_hash`, `email`, `expires_at`, `role`; no direct table write grants |
| Stale worker / split-brain | Late completion overwrites newer state, duplicate sends | `claim_token` fencing + `status = 'processing'` guard; lease ≫ provider timeout; pre-send validity recheck |
| Revoke/reissue race | Stale email delivers revoked token | Same-tx cancellation; pre-send validity check; acceptance rejects revoked/superseded/expired/consumed tokens regardless of delivery |
| Log/trace/metric leakage | Token in provider error, structured log, or APM span | Typed `Message`, provider error scrubbing/classification, IDs-only logging, capture-log tests |
| Provider compromise / mail interception | Token read from email in transit | TLS to provider; short invitation TTL; single-use acceptance; token never reused; provider chosen on deliverability/security criteria |
| Insider/operator error | Wrong role or key in production | `VerifyRuntimeRole` + `VerifyWorkerRole` fail-fast, explicit migrations only, secret injection with no defaults in production |

---

## 10. Proposed database schema (design, not applied)

Intended for migration `000007_invitation_outbox` (with `.down.sql`), following the existing `setu_*` naming, `uuidv7()`, check constraints, `SECURITY DEFINER`/`SET search_path = ''`/`PUBLIC` revoke pattern.

```sql
CREATE TABLE public.invitation_outbox (
    id                    uuid PRIMARY KEY DEFAULT pg_catalog.uuidv7(),
    message_type          text NOT NULL CHECK (message_type = 'invitation_email'),
    organisation_id       uuid NOT NULL,
    invitation_id         uuid NOT NULL UNIQUE,
    idempotency_key       text NOT NULL UNIQUE,   -- 'invitation-outbox:' || id::text (stable across attempts)
    key_version           text NOT NULL,
    encrypted_payload     bytea NOT NULL CHECK (pg_catalog.octet_length(encrypted_payload) BETWEEN 28 AND 64),
    status                text NOT NULL CHECK (status IN
        ('pending','processing','retryable_failed','delivered','permanent_failed','cancelled')),
    attempts              integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    max_attempts          integer NOT NULL DEFAULT 8 CHECK (max_attempts BETWEEN 1 AND 20),
    lease_owner           text,
    claim_token           uuid,
    lease_expires_at      timestamptz,
    claimed_at            timestamptz,
    next_retry_at         timestamptz NOT NULL DEFAULT pg_catalog.clock_timestamp(),
    last_error_class      text,
    last_error_at         timestamptz,
    provider_message_id   text,
    delivered_at          timestamptz,
    cancelled_at          timestamptz,
    created_at            timestamptz NOT NULL DEFAULT pg_catalog.clock_timestamp(),
    updated_at            timestamptz NOT NULL DEFAULT pg_catalog.clock_timestamp(),
    CONSTRAINT invitation_outbox_tenant_fkey
        FOREIGN KEY (organisation_id, invitation_id)
        REFERENCES public.organisation_invitations (organisation_id, id) ON DELETE RESTRICT,
    CONSTRAINT invitation_outbox_processing_check CHECK (
        (status = 'processing') = (lease_owner IS NOT NULL AND claim_token IS NOT NULL AND lease_expires_at IS NOT NULL)
    ),
    CONSTRAINT invitation_outbox_delivered_check CHECK (
        (status = 'delivered') = (delivered_at IS NOT NULL)
    ),
    CONSTRAINT invitation_outbox_cancelled_check CHECK (
        (status = 'cancelled') = (cancelled_at IS NOT NULL)
    ),
    CONSTRAINT invitation_outbox_terminal_payload_check CHECK (
        status NOT IN ('cancelled','permanent_failed') OR encrypted_payload IS NULL
    ),
    CONSTRAINT invitation_outbox_timestamps_check CHECK (updated_at >= created_at)
);

-- Add to organisation_invitations in the same migration to support the composite tenant FK:
-- ALTER TABLE public.organisation_invitations ADD CONSTRAINT organisation_invitations_organisation_id_id_key UNIQUE (organisation_id, id);

CREATE INDEX invitation_outbox_due_idx ON public.invitation_outbox (next_retry_at, created_at, id)
    WHERE status IN ('pending','retryable_failed');
CREATE INDEX invitation_outbox_lease_idx ON public.invitation_outbox (lease_expires_at)
    WHERE status = 'processing';
CREATE INDEX invitation_outbox_org_status_idx ON public.invitation_outbox (organisation_id, status, created_at);
CREATE INDEX invitation_outbox_purge_idx ON public.invitation_outbox (status, updated_at);
```

**Definer functions (all `SECURITY DEFINER`, `SET search_path = ''`, `PUBLIC` execute revoked):**

| Function | Caller role | Purpose |
| --- | --- | --- |
| `setu_create_invitation(text,text,bytea,integer,text,bytea)` (extended, signature changes) | `setu_runtime` | Atomic invitation + outbox insert, cancels prior pending outbox on reissue |
| `setu_revoke_invitation(uuid)` (extended body) | `setu_runtime` | Revokes invitation and cancels its outbox row in one tx |
| `setu_claim_invitation_outbox(integer,integer,integer,text)` | `setu_worker` | `SKIP LOCKED` claim + lease reclamation + validity filtering + cancellation of invalid claims |
| `setu_worker_validate_delivery(uuid,uuid)` | `setu_worker` | Pre-send validity + lease/fencing check |
| `setu_complete_invitation_outbox(uuid,uuid,text)` | `setu_worker` | Fenced `delivered` transition; records `provider_message_id` |
| `setu_fail_invitation_outbox(uuid,uuid,text,boolean,integer)` | `setu_worker` | Fenced `retryable_failed` / `permanent_failed` with backoff |
| `setu_expire_invitation_outbox()`, `setu_purge_invitation_outbox(integer)` | ops/migration | Cancel invalid rows; purge terminal rows and crypto-shred aged `delivered` payloads |

No RLS policy on `invitation_outbox` (internal/global, zero direct grants). `VerifyRuntimeRole` signatures are updated for the new `setu_create_invitation`; `VerifyWorkerRole` asserts exact `setu_worker` privileges.

---

## 11. Transaction and worker flow

```text
API (setu_runtime, WithOrganisationContext):
  validate role/email/TTL -> generate rawToken -> tokenHash = SHA-256(rawToken)
  encrypt(rawToken, AAD = canonical(invitation data), key_version = current)
  BEGIN
    SELECT * FROM public.setu_create_invitation(email, role, tokenHash, ttl, keyVersion, ciphertext)
      -- revokes prior pending invitation + cancels its outbox row
      -- inserts organisation_invitations + invitation_outbox(pending)
  COMMIT  --> HTTP 201 (invitation only, no token)
  (failure anywhere -> rollback of both rows; no external email sent)

Worker (setu_worker, separate pool, outbox KEK):
  loop until shutdown:
    rows = SELECT * FROM public.setu_claim_invitation_outbox(batch, lease, maxAttempts, workerID)
    for each row in parallel (bounded MaxConcurrency):
      token = AEAD.Decrypt(keyring[row.key_version], row.encrypted_payload, AAD(row))
      if !setu_worker_validate_delivery(id, claim_token): continue   // cancelled
      ctx, cancel = context.WithTimeout(workerCtx, 10s)
      result, err = provider.Send(ctx, Message{
        To: row.email, ..., IdempotencyKey: "invitation-outbox:" + row.id,
      })
      class = Classify(err)   // sanitised; never logs token/body
      switch:
        success or idempotency replay -> setu_complete_invitation_outbox(id, claim_token, providerMsgID)
        retryable/timeout             -> setu_fail_invitation_outbox(..., retryable=true, retryAfter)
        permanent or key unavailable  -> setu_fail_invitation_outbox(..., retryable=false)
      (0 rows updated -> fenced/cancelled; stop, do not retry locally)
```

---

## 12. Phased implementation plan (P1.4b–P1.4d)

| Phase | Scope | Exit criteria |
| --- | --- | --- |
| **P1.4b — Durable enqueue + worker core** | Migration `000007` (table, constraints, indexes, definer functions, lossless down migration), `setu_worker` local bootstrap role, `VerifyWorkerRole`, versioned keyring loader + AES-256-GCM cipher + config, `Service.CreateInvitation` switched to encrypt-and-enqueue (remove synchronous `InvitationSender` call), in-process worker loop with `FileEmailProvider` behind the new provider interface, dev key generation flow, tests for atomicity/rollback/claim/decryption/key errors/tenant and role privileges. | Dev invite flow works through the outbox; production fails closed without KEK; no plaintext token in DB; real-PG integration tests pass with worker role. |
| **P1.4c — Retries, resilience & provider contract** | Backoff/jitter, `max_attempts`/poison handling, lease reclamation + fencing completion checks, pre-send validity recheck, provider interface + timeout/error classifier + idempotency-key support, expiry sweep + retention purge, per-org backpressure and rate limits, structured metrics/logs/alerts, duplicate-delivery and key-rotation tests. | Crash/timeout/duplicate/revocation/expiry/rotation scenarios covered; `permanent_failed` alerts; no token in logs or metrics. |
| **P1.4d — Production hardening & optional split** | Select and integrate one approved production provider adapter via secret injection (no credentials in repo); optional `cmd/worker` process split with independent pool/KEK scope and its own Compose/CI job; optional signature-verified webhook reconciliation (telemetry only); runbooks (KEK rotation, key loss → reissue, poison recovery, backlog alerting, purge); update `docs/ARCHITECTURE.md`, `docs/DATABASE.md`, `README.md`, CI role verification and no-skip policy. | Production delivery enabled only with injected KEK + provider credentials; split deployment verified; runbooks and docs reviewed. |

Follow-up (outside P1.4): extend the same outbox to `auth.EmailSender` verification emails and later workflow jobs.

---

## 13. Open questions and unresolved risks

1. **Provider choice and idempotency:** duplicate policy materially improves if the approved provider supports `Idempotency-Key`; no provider or credentials are selected here.
2. **Production secret injection & key custody:** secret manager vs mounted secrets, KEK backup/escrow owner, and when to unify with P3 credential encryption (possible external KMS later).
3. **Retry horizon vs invitation TTL:** with a 24h retry horizon and 7–30 day invitation TTL, a prolonged provider outage can let invitations expire unsent; decision needed on longer retries vs operator reissue alerts.
4. **Deployment topology:** in-process worker initially shares KEK with API; `cmd/worker` split in P1.4d trades operational complexity for stronger isolation.
5. **Shared rate limiting:** existing limits are per-process; multi-replica invitation abuse protection needs a shared store (deferred, no Redis requirement).
6. **Webhook semantics:** signature scheme and bounce handling depend on provider; webhooks remain telemetry-only.
7. **Template/branding source:** recommend loading organisation name from `organisations` at send time; decide if snapshot-at-invite is required for legal/audit copy.
8. **Outbox generality:** this design is invitation-specific; a future general-purpose outbox for workflow jobs may need tenant-scoped RLS policies and a different payload/retention policy.
9. **Migration-role RLS bypass:** pre-existing accepted risk (`FORCE RLS` off so owner helpers work); unchanged, depends on strict migration-credential separation.
10. **Retention windows:** proposed 30 days / 24h delivered grace need confirmation against legal and audit requirements.
