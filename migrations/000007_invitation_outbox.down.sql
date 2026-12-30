-- Rollback P1.4b: remove the durable invitation outbox.
--
-- INTENTIONALLY DESTRUCTIVE: drops public.invitation_outbox and all queued,
-- delivered, failed and cancelled outbox records (including encrypted token
-- payloads). Unsent invitations remain in organisation_invitations but their
-- delivery intent is permanently lost; reissue invitations after rollback if
-- needed. Restores the exact 000006 function bodies and ACLs losslessly so
-- migrations 000005/000006 can be rolled back afterwards.

DROP TRIGGER IF EXISTS invitation_outbox_cancel_check ON public.organisation_invitations;
DROP FUNCTION IF EXISTS public.setu_cancel_outbox_on_invitation_close();
DROP TRIGGER IF EXISTS invitation_outbox_cap_check ON public.invitation_outbox;
DROP TRIGGER IF EXISTS invitation_outbox_transition_check ON public.invitation_outbox;
DROP FUNCTION IF EXISTS public.setu_enforce_invitation_outbox_cap();
DROP FUNCTION IF EXISTS public.setu_check_invitation_outbox_transition();
DROP FUNCTION IF EXISTS public.setu_cancel_invitation_outbox(uuid, text);
DROP FUNCTION IF EXISTS public.setu_claim_invitation_outbox(integer, integer, text);
DROP FUNCTION IF EXISTS public.setu_worker_validate_delivery(uuid, uuid);
DROP FUNCTION IF EXISTS public.setu_complete_invitation_outbox(uuid, uuid, text);
DROP FUNCTION IF EXISTS public.setu_fail_invitation_outbox(uuid, uuid, text, boolean, integer);
DROP FUNCTION IF EXISTS public.setu_release_invitation_outbox(uuid, uuid);
DROP FUNCTION IF EXISTS public.setu_expire_invitation_outbox();
DROP FUNCTION IF EXISTS public.setu_purge_invitation_outbox(integer);
DROP TABLE IF EXISTS public.invitation_outbox;

ALTER TABLE public.organisation_invitations
    DROP CONSTRAINT IF EXISTS organisation_invitations_organisation_id_id_key;

DROP FUNCTION IF EXISTS public.setu_reserve_invitation(text, text, bytea, integer, uuid, uuid, text);
DROP FUNCTION IF EXISTS public.setu_insert_invitation_outbox(uuid, uuid, text, bytea);

CREATE FUNCTION public.setu_create_invitation(
    p_email text,
    p_role text,
    p_token_hash bytea,
    p_ttl_seconds integer
)
RETURNS TABLE (
    invitation_id uuid,
    invitation_email text,
    invitation_role text,
    invited_by_user_id uuid,
    invitation_expires_at timestamptz,
    invitation_created_at timestamptz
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
    v_invitation_id uuid;
    v_expires_at timestamptz;
    v_created_at timestamptz;
    v_now timestamptz;
BEGIN
    IF v_user_id IS NULL OR v_org_id IS NULL THEN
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

    UPDATE public.organisation_invitations
    SET revoked_at = pg_catalog.clock_timestamp(), updated_at = pg_catalog.clock_timestamp()
    WHERE organisation_id = v_org_id
      AND email = v_email
      AND accepted_at IS NULL
      AND revoked_at IS NULL;

    -- Evaluated after the UPDATE above has finished acquiring all row locks.
    v_now := pg_catalog.clock_timestamp();

    INSERT INTO public.organisation_invitations (
        id, organisation_id, email, role, invited_by_user_id,
        token_hash, expires_at, created_at, updated_at
    )
    VALUES (
        pg_catalog.uuidv7(), v_org_id, v_email, p_role, v_user_id,
        p_token_hash, v_now + pg_catalog.make_interval(secs => p_ttl_seconds), v_now, v_now
    )
    RETURNING id, expires_at, created_at
    INTO v_invitation_id, v_expires_at, v_created_at;

    RETURN QUERY
    SELECT v_invitation_id, v_email, p_role, v_user_id, v_expires_at, v_created_at;
END;
$$;

CREATE OR REPLACE FUNCTION public.setu_revoke_invitation(p_invitation_id uuid)
RETURNS TABLE (invitation_id uuid, revoked_at timestamptz)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_org_id uuid := public.setu_current_organisation_id();
    v_caller_role text;
    v_invitation_id uuid;
    v_accepted_at timestamptz;
    v_revoked_at timestamptz;
    v_now timestamptz;
BEGIN
    IF v_org_id IS NULL THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    v_caller_role := public.setu_current_organisation_role(v_org_id);
    IF v_caller_role IS NULL OR v_caller_role NOT IN ('owner', 'admin') THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;

    SELECT i.id, i.accepted_at, i.revoked_at
    INTO v_invitation_id, v_accepted_at, v_revoked_at
    FROM public.organisation_invitations AS i
    WHERE i.organisation_id = v_org_id
      AND i.id = p_invitation_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'setu_invitation_not_found' USING ERRCODE = 'P0002';
    END IF;
    IF v_accepted_at IS NOT NULL OR v_revoked_at IS NOT NULL THEN
        RAISE EXCEPTION 'setu_invitation_not_pending' USING ERRCODE = '55000';
    END IF;

    -- Evaluated after SELECT ... FOR UPDATE has acquired the row lock.
    v_now := pg_catalog.clock_timestamp();
    UPDATE public.organisation_invitations AS i
    SET revoked_at = v_now, updated_at = v_now
    WHERE i.id = v_invitation_id;

    RETURN QUERY SELECT v_invitation_id, v_now;
END;
$$;

CREATE OR REPLACE FUNCTION public.setu_accept_invitation(p_token_hash bytea)
RETURNS TABLE (
    membership_id uuid,
    organisation_id uuid,
    organisation_name text,
    organisation_slug text,
    organisation_status text,
    membership_role text,
    membership_status text
)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_user_id uuid := public.setu_current_user_id();
    v_invitation_id uuid;
    v_invitation_org_id uuid;
    v_invitation_email text;
    v_invitation_role text;
    v_invitation_expires_at timestamptz;
    v_invitation_accepted_at timestamptz;
    v_invitation_revoked_at timestamptz;
    v_user_email text;
    v_user_status text;
    v_user_verified_at timestamptz;
    v_org_name text;
    v_org_slug text;
    v_org_status text;
    v_existing_membership_id uuid;
    v_membership_id uuid;
    v_now timestamptz;
BEGIN
    IF v_user_id IS NULL THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    IF COALESCE(pg_catalog.current_setting('setu.organisation_id', true), '') <> '' THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    IF p_token_hash IS NULL OR pg_catalog.octet_length(p_token_hash) <> 32 THEN
        RAISE EXCEPTION 'setu_invalid_invitation' USING ERRCODE = 'P0001';
    END IF;

    SELECT i.id, i.organisation_id, i.email, i.role,
           i.expires_at, i.accepted_at, i.revoked_at
    INTO v_invitation_id, v_invitation_org_id, v_invitation_email, v_invitation_role,
         v_invitation_expires_at, v_invitation_accepted_at, v_invitation_revoked_at
    FROM public.organisation_invitations AS i
    WHERE i.token_hash = p_token_hash
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'setu_invalid_invitation' USING ERRCODE = 'P0001';
    END IF;
    IF v_invitation_accepted_at IS NOT NULL
       OR v_invitation_revoked_at IS NOT NULL
       OR v_invitation_expires_at <= pg_catalog.clock_timestamp() THEN
        RAISE EXCEPTION 'setu_invalid_invitation' USING ERRCODE = 'P0001';
    END IF;

    SELECT u.email, u.status, u.email_verified_at
    INTO v_user_email, v_user_status, v_user_verified_at
    FROM public.users AS u
    WHERE u.id = v_user_id;
    IF NOT FOUND
       OR v_user_status <> 'active'
       OR v_user_verified_at IS NULL
       OR pg_catalog.lower(v_user_email) <> v_invitation_email THEN
        RAISE EXCEPTION 'setu_invalid_invitation' USING ERRCODE = 'P0001';
    END IF;

    SELECT o.name, o.slug, o.status
    INTO v_org_name, v_org_slug, v_org_status
    FROM public.organisations AS o
    WHERE o.id = v_invitation_org_id
    FOR UPDATE;
    IF NOT FOUND OR v_org_status <> 'active' THEN
        RAISE EXCEPTION 'setu_invalid_invitation' USING ERRCODE = 'P0001';
    END IF;

    SELECT m.id
    INTO v_existing_membership_id
    FROM public.organisation_memberships AS m
    WHERE m.organisation_id = v_invitation_org_id
      AND m.user_id = v_user_id
    FOR UPDATE;
    IF FOUND THEN
        RAISE EXCEPTION 'setu_already_member' USING ERRCODE = 'P0001';
    END IF;

    INSERT INTO public.organisation_memberships (
        id, organisation_id, user_id, role, status
    )
    VALUES (
        pg_catalog.uuidv7(), v_invitation_org_id, v_user_id, v_invitation_role, 'active'
    )
    RETURNING id INTO v_membership_id;

    -- Evaluated after all row locks (invitation, organisation, membership) are held.
    v_now := pg_catalog.clock_timestamp();
    UPDATE public.organisation_invitations AS i
    SET accepted_at = v_now,
        accepted_membership_id = v_membership_id,
        updated_at = v_now
    WHERE i.id = v_invitation_id;

    RETURN QUERY
    SELECT v_membership_id, v_invitation_org_id, v_org_name, v_org_slug,
           v_org_status, v_invitation_role, 'active'::text;
END;
$$;

REVOKE ALL ON FUNCTION public.setu_create_invitation(text, text, bytea, integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_revoke_invitation(uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_accept_invitation(bytea) FROM PUBLIC;

GRANT EXECUTE ON FUNCTION public.setu_create_invitation(text, text, bytea, integer) TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_revoke_invitation(uuid) TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_accept_invitation(bytea) TO setu_runtime;
