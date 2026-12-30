-- P1.4b: Durable transactional invitation outbox.
--
-- Replaces synchronous in-transaction invitation email delivery with an atomic
-- invitation + encrypted outbox insertion. The API generates the invitation ID,
-- outbox ID, created_at and expires_at before AES-256-GCM encryption so that
-- authenticated additional data (AAD) is bound to the exact persisted values;
-- this function validates and persists those values verbatim.
--
-- Token semantics: sha256(base64url(token)) is stored in organisation_invitations
-- and the same 43-character base64url string is encrypted in the outbox.
-- Ciphertext is 12-byte nonce + 43-byte token + 16-byte GCM tag = 71 bytes.
--
-- Security model: setu_runtime keeps SELECT-only tenant access and has no
-- privileges on invitation_outbox; setu_worker has zero direct table privileges
-- and only EXECUTE on narrow definer worker functions (no tenant context).
-- The old 4-argument setu_create_invitation is dropped (PostgreSQL cannot
-- CREATE OR REPLACE a new signature) so the synchronous path is not callable.
--
-- Down migration is intentionally destructive for undelivered outbox rows:
-- rolling back drops invitation_outbox and its encrypted payloads.

ALTER TABLE public.organisation_invitations
    ADD CONSTRAINT organisation_invitations_organisation_id_id_key UNIQUE (organisation_id, id);

CREATE TABLE public.invitation_outbox (
    id                  uuid PRIMARY KEY DEFAULT pg_catalog.uuidv7(),
    message_type        text NOT NULL DEFAULT 'invitation_email'
                        CHECK (message_type = 'invitation_email'),
    organisation_id     uuid NOT NULL,
    invitation_id       uuid NOT NULL UNIQUE,
    -- Stable across all attempts of this delivery intent; a reissue creates a
    -- new outbox row and therefore a new idempotency key.
    idempotency_key     text NOT NULL UNIQUE,
    key_version         text NOT NULL CHECK (key_version ~ '^[A-Za-z0-9_-]{1,64}$'),
    -- NULL means the payload was intentionally destroyed (crypto-shred).
    encrypted_payload   bytea CHECK (
        encrypted_payload IS NULL OR pg_catalog.octet_length(encrypted_payload) = 71
    ),
    status              text NOT NULL CHECK (status IN (
        'pending', 'processing', 'retryable_failed',
        'delivered', 'permanent_failed', 'cancelled'
    )),
    attempts            integer NOT NULL DEFAULT 0 CHECK (attempts >= 0),
    -- Single authoritative source for the attempt limit: worker functions read
    -- this column and never accept a caller-supplied limit.
    max_attempts        integer NOT NULL DEFAULT 8 CHECK (max_attempts = 8),
    next_retry_at       timestamptz NOT NULL DEFAULT pg_catalog.clock_timestamp(),
    lease_expires_at    timestamptz,
    lease_owner         text,
    claim_token         uuid,
    last_error_class    text CHECK (last_error_class IN (
        'transient', 'rate_limited', 'timeout', 'auth', 'invalid_recipient',
        'permanent', 'payload_invalid', 'key_unavailable',
        'invitation_invalid', 'lease_expired'
    )),
    last_error_at       timestamptz,
    provider_message_id text,
    created_at          timestamptz NOT NULL DEFAULT pg_catalog.clock_timestamp(),
    updated_at          timestamptz NOT NULL DEFAULT pg_catalog.clock_timestamp(),
    delivered_at        timestamptz,
    cancelled_at        timestamptz,
    payload_purged_at   timestamptz,
    CONSTRAINT invitation_outbox_tenant_fkey
        FOREIGN KEY (organisation_id, invitation_id)
        REFERENCES public.organisation_invitations (organisation_id, id)
        ON DELETE RESTRICT,
    CONSTRAINT invitation_outbox_state_check CHECK (
        (status = 'pending'
            AND encrypted_payload IS NOT NULL AND payload_purged_at IS NULL
            AND lease_owner IS NULL AND claim_token IS NULL AND lease_expires_at IS NULL
            AND delivered_at IS NULL AND cancelled_at IS NULL
            AND attempts >= 0 AND last_error_class IS NULL)
        OR (status = 'processing'
            AND encrypted_payload IS NOT NULL AND payload_purged_at IS NULL
            AND lease_owner IS NOT NULL AND claim_token IS NOT NULL AND lease_expires_at IS NOT NULL
            AND delivered_at IS NULL AND cancelled_at IS NULL
            AND attempts >= 1 AND attempts <= max_attempts)
        OR (status = 'retryable_failed'
            AND encrypted_payload IS NOT NULL AND payload_purged_at IS NULL
            AND lease_owner IS NULL AND claim_token IS NULL AND lease_expires_at IS NULL
            AND delivered_at IS NULL AND cancelled_at IS NULL
            AND attempts >= 1 AND last_error_class IS NOT NULL)
        OR (status = 'delivered'
            AND delivered_at IS NOT NULL AND cancelled_at IS NULL
            AND lease_owner IS NULL AND claim_token IS NULL AND lease_expires_at IS NULL
            AND (encrypted_payload IS NULL) = (payload_purged_at IS NOT NULL))
        OR (status = 'permanent_failed'
            AND encrypted_payload IS NULL AND payload_purged_at IS NOT NULL
            AND delivered_at IS NULL AND cancelled_at IS NULL
            AND lease_owner IS NULL AND claim_token IS NULL AND lease_expires_at IS NULL
            AND attempts >= 1 AND last_error_class IS NOT NULL)
        OR (status = 'cancelled'
            AND encrypted_payload IS NULL AND payload_purged_at IS NOT NULL
            AND delivered_at IS NULL AND cancelled_at IS NOT NULL
            AND lease_owner IS NULL AND claim_token IS NULL AND lease_expires_at IS NULL)
    ),
    CONSTRAINT invitation_outbox_timestamps_check CHECK (
        updated_at >= created_at
        AND (payload_purged_at IS NULL OR payload_purged_at >= created_at)
    )
);

CREATE INDEX invitation_outbox_due_idx
    ON public.invitation_outbox (next_retry_at, created_at, id)
    WHERE status IN ('pending', 'retryable_failed');
CREATE INDEX invitation_outbox_lease_idx
    ON public.invitation_outbox (lease_expires_at)
    WHERE status = 'processing';
CREATE INDEX invitation_outbox_org_status_idx
    ON public.invitation_outbox (organisation_id, status, created_at, id);
CREATE INDEX invitation_outbox_purge_idx
    ON public.invitation_outbox (status, updated_at)
    WHERE status IN ('delivered', 'permanent_failed', 'cancelled');

-- Definer-only state transition guard. Same-state updates (payload purge on a
-- delivered row) are allowed; all other transitions must follow the state machine.
CREATE FUNCTION public.setu_check_invitation_outbox_transition()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
BEGIN
    IF OLD.status = NEW.status THEN
        RETURN NEW;
    END IF;
    IF (OLD.status = 'pending' AND NEW.status IN ('processing', 'cancelled'))
       OR (OLD.status = 'processing' AND NEW.status IN ('pending', 'delivered', 'retryable_failed', 'permanent_failed', 'cancelled'))
       OR (OLD.status = 'retryable_failed' AND NEW.status IN ('processing', 'permanent_failed', 'cancelled')) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'setu_invalid_outbox_transition: % -> %', OLD.status, NEW.status
        USING ERRCODE = '23514';
END;
$$;

CREATE TRIGGER invitation_outbox_transition_check
    BEFORE UPDATE OF status ON public.invitation_outbox
    FOR EACH ROW EXECUTE FUNCTION public.setu_check_invitation_outbox_transition();

-- Concurrency-safe per-organisation cap on active outbox rows. Locking the
-- organisation row serialises concurrent enqueues for the same tenant.
CREATE FUNCTION public.setu_enforce_invitation_outbox_cap()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_active integer;
BEGIN
    IF NEW.status NOT IN ('pending', 'processing', 'retryable_failed') THEN
        RETURN NULL;
    END IF;
    -- Only an insert or a transition into the active set can exceed the cap.
    -- Skipping active-to-active updates also avoids locking organisations from
    -- worker completion/failure paths (consistent org-before-outbox lock order).
    IF TG_OP = 'UPDATE' AND OLD.status IN ('pending', 'processing', 'retryable_failed') THEN
        RETURN NULL;
    END IF;

    PERFORM 1 FROM public.organisations AS o
    WHERE o.id = NEW.organisation_id
    FOR UPDATE;

    SELECT count(*) INTO v_active
    FROM public.invitation_outbox AS o
    WHERE o.organisation_id = NEW.organisation_id
      AND o.status IN ('pending', 'processing', 'retryable_failed');

    IF v_active > 100 THEN
        RAISE EXCEPTION 'setu_outbox_cap_exceeded' USING ERRCODE = '55000';
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER invitation_outbox_cap_check
    AFTER INSERT OR UPDATE OF status ON public.invitation_outbox
    FOR EACH ROW EXECUTE FUNCTION public.setu_enforce_invitation_outbox_cap();

CREATE FUNCTION public.setu_cancel_invitation_outbox(
    p_invitation_id uuid,
    p_error_class text
)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_now timestamptz := pg_catalog.clock_timestamp();
BEGIN
    UPDATE public.invitation_outbox AS o
    SET status = 'cancelled',
        cancelled_at = v_now,
        payload_purged_at = v_now,
        encrypted_payload = NULL,
        lease_owner = NULL,
        claim_token = NULL,
        lease_expires_at = NULL,
        last_error_class = p_error_class,
        last_error_at = v_now,
        updated_at = v_now
    WHERE o.invitation_id = p_invitation_id
      AND o.status IN ('pending', 'processing', 'retryable_failed');
END;
$$;

-- Cancel and crypto-shred any queued delivery as soon as an invitation is
-- accepted or revoked, so a delayed worker can never email a closed invitation.
CREATE FUNCTION public.setu_cancel_outbox_on_invitation_close()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
BEGIN
    IF (NEW.accepted_at IS DISTINCT FROM OLD.accepted_at AND NEW.accepted_at IS NOT NULL)
       OR (NEW.revoked_at IS DISTINCT FROM OLD.revoked_at AND NEW.revoked_at IS NOT NULL) THEN
        PERFORM public.setu_cancel_invitation_outbox(NEW.id, 'invitation_invalid');
    END IF;
    RETURN NULL;
END;
$$;

CREATE TRIGGER invitation_outbox_cancel_check
    AFTER UPDATE OF accepted_at, revoked_at ON public.organisation_invitations
    FOR EACH ROW EXECUTE FUNCTION public.setu_cancel_outbox_on_invitation_close();

-- Two-phase enqueue inside one transaction: the API generates the invitation
-- and outbox UUIDs before encryption, acquires the organisation lock and
-- authoritative clock_timestamp() values via setu_reserve_invitation, encrypts
-- the token with AAD bound to those exact values, then writes the outbox row
-- via setu_insert_invitation_outbox. This avoids both an AAD circular
-- dependency and created_at/revoked_at clock inversion under lock contention.
CREATE FUNCTION public.setu_reserve_invitation(
    p_email text,
    p_role text,
    p_token_hash bytea,
    p_ttl_seconds integer,
    p_invitation_id uuid,
    p_outbox_id uuid,
    p_key_version text
)
RETURNS TABLE (
    invitation_id uuid,
    invitation_email text,
    invitation_role text,
    invited_by_user_id uuid,
    invitation_expires_at timestamptz,
    invitation_created_at timestamptz,
    outbox_id uuid,
    organisation_id uuid,
    key_version text
)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_user_id uuid := public.setu_current_user_id();
    v_org_id uuid := public.setu_current_organisation_id();
    v_caller_role text;
    v_email text;
    v_superseded_id uuid;
    v_created_at timestamptz;
BEGIN
    IF v_user_id IS NULL OR v_org_id IS NULL THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    -- Consistent lock order with setu_transfer_ownership and the outbox cap
    -- trigger (organisation row before invitation/outbox rows).
    PERFORM 1 FROM public.organisations AS o
    WHERE o.id = v_org_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    v_caller_role := public.setu_current_organisation_role(v_org_id);
    IF v_caller_role IS NULL OR v_caller_role NOT IN ('owner', 'admin') THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    IF p_role IS NULL OR p_role NOT IN ('admin', 'member') THEN
        RAISE EXCEPTION 'setu_invalid_role' USING ERRCODE = '22023';
    END IF;
    IF p_ttl_seconds IS NULL OR p_ttl_seconds <= 0 OR p_ttl_seconds > 2592000 THEN
        RAISE EXCEPTION 'setu_invalid_ttl' USING ERRCODE = '22023';
    END IF;
    IF p_token_hash IS NULL OR pg_catalog.octet_length(p_token_hash) <> 32 THEN
        RAISE EXCEPTION 'setu_invalid_token' USING ERRCODE = '22023';
    END IF;
    v_email := pg_catalog.lower(pg_catalog.btrim(COALESCE(p_email, '')));
    IF v_email = ''
       OR pg_catalog.char_length(v_email) > 254
       OR v_email !~ '^[^[:space:]@]+@[^[:space:]@]+$' THEN
        RAISE EXCEPTION 'setu_invalid_email' USING ERRCODE = '22023';
    END IF;
    IF p_invitation_id IS NULL OR p_outbox_id IS NULL OR p_invitation_id = p_outbox_id THEN
        RAISE EXCEPTION 'setu_invalid_outbox_ids' USING ERRCODE = '22023';
    END IF;
    IF p_key_version IS NULL OR p_key_version !~ '^[A-Za-z0-9_-]{1,64}$' THEN
        RAISE EXCEPTION 'setu_invalid_key_version' USING ERRCODE = '22023';
    END IF;

    UPDATE public.organisation_invitations AS i
    SET revoked_at = pg_catalog.clock_timestamp(),
        updated_at = pg_catalog.clock_timestamp()
    WHERE i.organisation_id = v_org_id
      AND i.email = v_email
      AND i.accepted_at IS NULL
      AND i.revoked_at IS NULL
    RETURNING i.id INTO v_superseded_id;

    IF v_superseded_id IS NOT NULL THEN
        PERFORM public.setu_cancel_invitation_outbox(v_superseded_id, 'invitation_invalid');
    END IF;

    -- Evaluated after the organisation row lock and superseding UPDATE are
    -- complete (P1.3.2 clock_timestamp() rule).
    v_created_at := pg_catalog.clock_timestamp();

    INSERT INTO public.organisation_invitations (
        id, organisation_id, email, role, invited_by_user_id,
        token_hash, expires_at, created_at, updated_at
    )
    VALUES (
        p_invitation_id, v_org_id, v_email, p_role, v_user_id,
        p_token_hash, v_created_at + pg_catalog.make_interval(secs => p_ttl_seconds),
        v_created_at, v_created_at
    );

    RETURN QUERY
    SELECT p_invitation_id, v_email, p_role, v_user_id,
           v_created_at + pg_catalog.make_interval(secs => p_ttl_seconds),
           v_created_at, p_outbox_id, v_org_id, p_key_version;
END;
$$;

-- Persists the encrypted outbox payload in the same transaction as
-- setu_reserve_invitation. Validates the reserved IDs and key version so the
-- ciphertext cannot be attached to a different invitation or tenant.
CREATE FUNCTION public.setu_insert_invitation_outbox(
    p_outbox_id uuid,
    p_invitation_id uuid,
    p_key_version text,
    p_encrypted_payload bytea
)
RETURNS void
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_org_id uuid := public.setu_current_organisation_id();
    v_created_at timestamptz;
BEGIN
    IF v_org_id IS NULL THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    IF p_encrypted_payload IS NULL OR pg_catalog.octet_length(p_encrypted_payload) <> 71 THEN
        RAISE EXCEPTION 'setu_invalid_encrypted_payload' USING ERRCODE = '22023';
    END IF;

    SELECT i.created_at INTO v_created_at
    FROM public.organisation_invitations AS i
    WHERE i.id = p_invitation_id
      AND i.organisation_id = v_org_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;

    INSERT INTO public.invitation_outbox (
        id, organisation_id, invitation_id, idempotency_key,
        key_version, encrypted_payload, status, next_retry_at,
        created_at, updated_at
    )
    VALUES (
        p_outbox_id, v_org_id, p_invitation_id,
        'invitation-outbox:' || p_outbox_id::text,
        p_key_version, p_encrypted_payload, 'pending', pg_catalog.clock_timestamp(),
        v_created_at, v_created_at
    );
END;
$$;

-- Remove the synchronous 4-argument entry point so no caller can bypass the
-- outbox and send email inside a creation transaction.
DROP FUNCTION public.setu_create_invitation(text, text, bytea, integer);

-- Atomically claim due outbox rows using FOR UPDATE SKIP LOCKED. Returns only
-- authoritative delivery data; cancels invalid invitations and parks exhausted
-- lease reclamations in permanent_failed in the same transaction.
CREATE FUNCTION public.setu_claim_invitation_outbox(
    p_limit integer,
    p_lease_seconds integer,
    p_worker_id text
)
RETURNS TABLE (
    outbox_id uuid,
    invitation_id uuid,
    organisation_id uuid,
    organisation_name text,
    email text,
    role text,
    expires_at timestamptz,
    created_at timestamptz,
    token_hash bytea,
    key_version text,
    encrypted_payload bytea,
    idempotency_key text,
    claim_token uuid,
    attempts integer,
    max_attempts integer
)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_now timestamptz;
    v_ids uuid[];
BEGIN
    IF p_limit IS NULL OR p_limit < 1 OR p_limit > 100 THEN
        RAISE EXCEPTION 'setu_invalid_claim_limit' USING ERRCODE = '22023';
    END IF;
    IF p_lease_seconds IS NULL OR p_lease_seconds < 5 OR p_lease_seconds > 3600 THEN
        RAISE EXCEPTION 'setu_invalid_lease' USING ERRCODE = '22023';
    END IF;
    IF p_worker_id IS NULL OR pg_catalog.btrim(p_worker_id) = '' OR pg_catalog.char_length(p_worker_id) > 128 THEN
        RAISE EXCEPTION 'setu_invalid_worker_id' USING ERRCODE = '22023';
    END IF;

    -- Lock candidate rows first, then sample the authoritative time so that
    -- cancelled_at/payload_purged_at/updated_at are never earlier than a
    -- concurrently committed outbox row's created_at.
    SELECT pg_catalog.array_agg(s.id) INTO v_ids
    FROM (
        SELECT o.id
        FROM public.invitation_outbox AS o
        WHERE (o.status IN ('pending', 'retryable_failed')
               AND o.next_retry_at <= pg_catalog.clock_timestamp())
           OR (o.status = 'processing' AND o.lease_expires_at < pg_catalog.clock_timestamp())
        ORDER BY o.next_retry_at, o.created_at, o.id
        LIMIT p_limit
        FOR UPDATE OF o SKIP LOCKED
    ) AS s;
    v_now := pg_catalog.clock_timestamp();
    RETURN QUERY
    WITH picked AS (
        SELECT pg_catalog.unnest(v_ids) AS id
    ),
    invalid AS (
        UPDATE public.invitation_outbox AS o
        SET status = 'cancelled',
            cancelled_at = v_now,
            payload_purged_at = v_now,
            encrypted_payload = NULL,
            lease_owner = NULL,
            claim_token = NULL,
            lease_expires_at = NULL,
            last_error_class = 'invitation_invalid',
            last_error_at = v_now,
            updated_at = v_now
        FROM picked
        JOIN public.invitation_outbox AS current_row ON current_row.id = picked.id
        JOIN public.organisation_invitations AS i ON i.id = current_row.invitation_id
        JOIN public.organisations AS org ON org.id = i.organisation_id
        WHERE o.id = picked.id
          AND current_row.status IN ('pending', 'processing', 'retryable_failed')
          AND (i.accepted_at IS NOT NULL
               OR i.revoked_at IS NOT NULL
               OR i.expires_at <= pg_catalog.clock_timestamp()
               OR org.status <> 'active')
        RETURNING o.id
    ),
    exhausted AS (
        UPDATE public.invitation_outbox AS o
        SET status = 'permanent_failed',
            encrypted_payload = NULL,
            payload_purged_at = v_now,
            lease_owner = NULL,
            claim_token = NULL,
            lease_expires_at = NULL,
            last_error_class = 'lease_expired',
            last_error_at = v_now,
            updated_at = v_now
        FROM picked
        JOIN public.invitation_outbox AS current_row ON current_row.id = picked.id
        JOIN public.organisation_invitations AS i ON i.id = current_row.invitation_id
        JOIN public.organisations AS org ON org.id = i.organisation_id
        WHERE o.id = picked.id
          AND current_row.status IN ('pending', 'processing', 'retryable_failed')
          AND i.accepted_at IS NULL
          AND i.revoked_at IS NULL
          AND i.expires_at > pg_catalog.clock_timestamp()
          AND org.status = 'active'
          AND o.attempts >= o.max_attempts
        RETURNING o.id
    ),
    claimed AS (
        UPDATE public.invitation_outbox AS o
        SET status = 'processing',
            attempts = o.attempts + 1,
            claim_token = pg_catalog.gen_random_uuid(),
            lease_owner = pg_catalog.btrim(p_worker_id),
            lease_expires_at = v_now + pg_catalog.make_interval(secs => p_lease_seconds),
            last_error_class = NULL,
            last_error_at = NULL,
            updated_at = v_now
        FROM picked
        JOIN public.invitation_outbox AS current_row ON current_row.id = picked.id
        JOIN public.organisation_invitations AS i ON i.id = current_row.invitation_id
        JOIN public.organisations AS org ON org.id = i.organisation_id
        WHERE o.id = picked.id
          AND current_row.status IN ('pending', 'processing', 'retryable_failed')
          AND i.accepted_at IS NULL
          AND i.revoked_at IS NULL
          AND i.expires_at > pg_catalog.clock_timestamp()
          AND org.status = 'active'
          AND o.attempts < o.max_attempts
        RETURNING o.id, o.invitation_id, o.organisation_id, o.key_version,
                  o.encrypted_payload, o.idempotency_key, o.claim_token,
                  o.attempts, o.max_attempts
    )
    SELECT c.id, c.invitation_id, c.organisation_id, org.name,
           i.email, i.role, i.expires_at, i.created_at,
           i.token_hash, c.key_version, c.encrypted_payload,
           c.idempotency_key, c.claim_token, c.attempts, c.max_attempts
    FROM claimed AS c
    JOIN public.organisation_invitations AS i ON i.id = c.invitation_id
    JOIN public.organisations AS org ON org.id = c.organisation_id;
END;
$$;

-- Final pre-send guard. Cancels the row if the invitation is no longer valid,
-- so a worker never intentionally starts a delivery it knows is invalid.
CREATE FUNCTION public.setu_worker_validate_delivery(
    p_outbox_id uuid,
    p_claim_token uuid
)
RETURNS boolean
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_valid boolean;
    v_invitation_id uuid;
BEGIN
    SELECT o.invitation_id,
           (o.status = 'processing'
            AND o.claim_token = p_claim_token
            AND i.accepted_at IS NULL
            AND i.revoked_at IS NULL
            AND i.expires_at > pg_catalog.clock_timestamp()
            AND org.status = 'active')
    INTO v_invitation_id, v_valid
    FROM public.invitation_outbox AS o
    JOIN public.organisation_invitations AS i ON i.id = o.invitation_id
    JOIN public.organisations AS org ON org.id = i.organisation_id
    WHERE o.id = p_outbox_id;
    IF NOT FOUND THEN
        RETURN false;
    END IF;
    IF v_valid IS NOT TRUE THEN
        -- Only cancel when this worker still owns the active claim; a newer
        -- claim must not be disturbed by a stale worker.
        IF EXISTS (
            SELECT 1 FROM public.invitation_outbox AS o
            WHERE o.id = p_outbox_id
              AND o.status = 'processing'
              AND o.claim_token = p_claim_token
        ) THEN
            PERFORM public.setu_cancel_invitation_outbox(v_invitation_id, 'invitation_invalid');
        END IF;
        RETURN false;
    END IF;
    RETURN true;
END;
$$;

CREATE FUNCTION public.setu_complete_invitation_outbox(
    p_outbox_id uuid,
    p_claim_token uuid,
    p_provider_message_id text
)
RETURNS boolean
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_now timestamptz := pg_catalog.clock_timestamp();
    v_updated integer;
BEGIN
    IF p_provider_message_id IS NULL OR pg_catalog.btrim(p_provider_message_id) = ''
       OR pg_catalog.char_length(p_provider_message_id) > 256 THEN
        RAISE EXCEPTION 'setu_invalid_provider_message_id' USING ERRCODE = '22023';
    END IF;

    UPDATE public.invitation_outbox AS o
    SET status = 'delivered',
        delivered_at = v_now,
        provider_message_id = pg_catalog.btrim(p_provider_message_id),
        lease_owner = NULL,
        claim_token = NULL,
        lease_expires_at = NULL,
        updated_at = v_now
    WHERE o.id = p_outbox_id
      AND o.status = 'processing'
      AND o.claim_token = p_claim_token;
    GET DIAGNOSTICS v_updated = ROW_COUNT;
    RETURN v_updated > 0;
END;
$$;

CREATE FUNCTION public.setu_fail_invitation_outbox(
    p_outbox_id uuid,
    p_claim_token uuid,
    p_error_class text,
    p_retryable boolean,
    p_retry_delay_seconds integer
)
RETURNS boolean
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_now timestamptz := pg_catalog.clock_timestamp();
    v_updated integer;
    v_permanent boolean;
BEGIN
    IF p_error_class IS NULL OR p_error_class NOT IN (
        'transient', 'rate_limited', 'timeout', 'auth', 'invalid_recipient',
        'permanent', 'payload_invalid', 'key_unavailable'
    ) THEN
        RAISE EXCEPTION 'setu_invalid_error_class' USING ERRCODE = '22023';
    END IF;
    -- Decryption/key errors and non-retryable provider errors never retry.
    v_permanent := (p_retryable IS NOT TRUE)
        OR p_error_class IN ('auth', 'invalid_recipient', 'permanent', 'payload_invalid', 'key_unavailable');

    IF v_permanent THEN
        UPDATE public.invitation_outbox AS o
        SET status = 'permanent_failed',
            encrypted_payload = NULL,
            payload_purged_at = v_now,
            lease_owner = NULL,
            claim_token = NULL,
            lease_expires_at = NULL,
            last_error_class = p_error_class,
            last_error_at = v_now,
            updated_at = v_now
        WHERE o.id = p_outbox_id
          AND o.status = 'processing'
          AND o.claim_token = p_claim_token;
    ELSE
        -- Exhausted attempts transition directly to permanent_failed and
        -- crypto-shred the payload in the same fenced statement.
        UPDATE public.invitation_outbox AS o
        SET status = 'permanent_failed',
            encrypted_payload = NULL,
            payload_purged_at = v_now,
            lease_owner = NULL,
            claim_token = NULL,
            lease_expires_at = NULL,
            last_error_class = p_error_class,
            last_error_at = v_now,
            updated_at = v_now
        WHERE o.id = p_outbox_id
          AND o.status = 'processing'
          AND o.claim_token = p_claim_token
          AND o.attempts >= o.max_attempts;
        GET DIAGNOSTICS v_updated = ROW_COUNT;
        IF v_updated = 0 THEN
            UPDATE public.invitation_outbox AS o
            SET status = 'retryable_failed',
                next_retry_at = v_now + pg_catalog.make_interval(
                    secs => LEAST(GREATEST(COALESCE(p_retry_delay_seconds, 30), 1), 3600)
                ),
                lease_owner = NULL,
                claim_token = NULL,
                lease_expires_at = NULL,
                last_error_class = p_error_class,
                last_error_at = v_now,
                updated_at = v_now
            WHERE o.id = p_outbox_id
              AND o.status = 'processing'
              AND o.claim_token = p_claim_token
              AND o.attempts < o.max_attempts;
            GET DIAGNOSTICS v_updated = ROW_COUNT;
        END IF;
    END IF;
    RETURN v_updated > 0;
END;
$$;

-- Release an active lease without consuming an attempt (graceful shutdown or
-- context cancellation before delivery was attempted/completed).
CREATE FUNCTION public.setu_release_invitation_outbox(
    p_outbox_id uuid,
    p_claim_token uuid
)
RETURNS boolean
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_updated integer;
BEGIN
    UPDATE public.invitation_outbox AS o
    SET status = 'pending',
        next_retry_at = pg_catalog.clock_timestamp(),
        lease_owner = NULL,
        claim_token = NULL,
        lease_expires_at = NULL,
        last_error_class = NULL,
        last_error_at = NULL,
        updated_at = pg_catalog.clock_timestamp()
    WHERE o.id = p_outbox_id
      AND o.status = 'processing'
      AND o.claim_token = p_claim_token;
    GET DIAGNOSTICS v_updated = ROW_COUNT;
    RETURN v_updated > 0;
END;
$$;

-- Maintenance functions for ops/migration role only: cancel rows whose
-- invitation is expired/accepted/revoked and purge terminal rows/payloads.
CREATE FUNCTION public.setu_expire_invitation_outbox()
RETURNS integer
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_now timestamptz := pg_catalog.clock_timestamp();
    v_updated integer;
BEGIN
    UPDATE public.invitation_outbox AS o
    SET status = 'cancelled',
        cancelled_at = v_now,
        payload_purged_at = v_now,
        encrypted_payload = NULL,
        lease_owner = NULL,
        claim_token = NULL,
        lease_expires_at = NULL,
        last_error_class = 'invitation_invalid',
        last_error_at = v_now,
        updated_at = v_now
    FROM public.organisation_invitations AS i
    JOIN public.organisations AS org ON org.id = i.organisation_id
    WHERE o.invitation_id = i.id
      AND o.status IN ('pending', 'processing', 'retryable_failed')
      AND (i.accepted_at IS NOT NULL
           OR i.revoked_at IS NOT NULL
           OR i.expires_at <= v_now
           OR org.status <> 'active');
    GET DIAGNOSTICS v_updated = ROW_COUNT;
    RETURN v_updated;
END;
$$;

CREATE FUNCTION public.setu_purge_invitation_outbox(p_older_than_seconds integer)
RETURNS integer
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_cutoff timestamptz;
    v_updated integer;
    v_deleted integer;
BEGIN
    IF p_older_than_seconds IS NULL OR p_older_than_seconds < 86400 THEN
        RAISE EXCEPTION 'setu_invalid_retention' USING ERRCODE = '22023';
    END IF;
    v_cutoff := pg_catalog.clock_timestamp() - pg_catalog.make_interval(secs => p_older_than_seconds);

    -- Delivered rows retain ciphertext until the idempotency window elapses;
    -- clear it first, then allow row deletion on a subsequent purge cycle.
    UPDATE public.invitation_outbox
    SET encrypted_payload = NULL,
        payload_purged_at = pg_catalog.clock_timestamp(),
        updated_at = pg_catalog.clock_timestamp()
    WHERE status = 'delivered'
      AND encrypted_payload IS NOT NULL
      AND delivered_at <= v_cutoff;
    GET DIAGNOSTICS v_updated = ROW_COUNT;

    DELETE FROM public.invitation_outbox
    WHERE status IN ('delivered', 'permanent_failed', 'cancelled')
      AND encrypted_payload IS NULL
      AND COALESCE(delivered_at, cancelled_at, last_error_at, updated_at) <= v_cutoff;
    GET DIAGNOSTICS v_deleted = ROW_COUNT;
    RETURN v_updated + v_deleted;
END;
$$;

REVOKE ALL ON TABLE public.invitation_outbox FROM PUBLIC, setu_runtime, setu_worker;
REVOKE ALL ON FUNCTION public.setu_check_invitation_outbox_transition() FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_enforce_invitation_outbox_cap() FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_cancel_invitation_outbox(uuid, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_cancel_outbox_on_invitation_close() FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_expire_invitation_outbox() FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_purge_invitation_outbox(integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_reserve_invitation(text, text, bytea, integer, uuid, uuid, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_insert_invitation_outbox(uuid, uuid, text, bytea) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_revoke_invitation(uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_accept_invitation(bytea) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_claim_invitation_outbox(integer, integer, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_worker_validate_delivery(uuid, uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_complete_invitation_outbox(uuid, uuid, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_fail_invitation_outbox(uuid, uuid, text, boolean, integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_release_invitation_outbox(uuid, uuid) FROM PUBLIC;

GRANT EXECUTE ON FUNCTION public.setu_reserve_invitation(text, text, bytea, integer, uuid, uuid, text) TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_insert_invitation_outbox(uuid, uuid, text, bytea) TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_revoke_invitation(uuid) TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_accept_invitation(bytea) TO setu_runtime;

GRANT EXECUTE ON FUNCTION public.setu_claim_invitation_outbox(integer, integer, text) TO setu_worker;
GRANT EXECUTE ON FUNCTION public.setu_worker_validate_delivery(uuid, uuid) TO setu_worker;
GRANT EXECUTE ON FUNCTION public.setu_complete_invitation_outbox(uuid, uuid, text) TO setu_worker;
GRANT EXECUTE ON FUNCTION public.setu_fail_invitation_outbox(uuid, uuid, text, boolean, integer) TO setu_worker;
GRANT EXECUTE ON FUNCTION public.setu_release_invitation_outbox(uuid, uuid) TO setu_worker;
