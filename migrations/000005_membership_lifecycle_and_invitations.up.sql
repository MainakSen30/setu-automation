-- P1.1f: Membership lifecycle and organisation invitations.
--
-- Adds tenant-owned invitations, hardened SECURITY DEFINER mutation paths for
-- membership management and invitation acceptance, RLS policies and restricted
-- runtime grants. The runtime role keeps SELECT-only access to tenant tables;
-- every write goes through a function that derives identity from transaction
-- context and re-validates the active organisation membership and role.

CREATE TABLE public.organisation_invitations (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    organisation_id uuid NOT NULL,
    email text NOT NULL,
    role text NOT NULL,
    invited_by_user_id uuid NOT NULL,
    token_hash bytea NOT NULL,
    expires_at timestamptz NOT NULL,
    accepted_at timestamptz,
    accepted_membership_id uuid,
    revoked_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT organisation_invitations_email_check CHECK (
        email = btrim(email)
        AND email = lower(email)
        AND char_length(email) <= 254
        AND email ~ '^[^[:space:]@]+@[^[:space:]@]+$'
    ),
    CONSTRAINT organisation_invitations_role_check CHECK (
        role IN ('admin', 'member')
    ),
    CONSTRAINT organisation_invitations_token_hash_key UNIQUE (token_hash),
    CONSTRAINT organisation_invitations_token_hash_check CHECK (
        octet_length(token_hash) = 32
    ),
    CONSTRAINT organisation_invitations_expiry_check CHECK (expires_at > created_at),
    CONSTRAINT organisation_invitations_accepted_check CHECK (
        accepted_membership_id IS NULL OR accepted_at IS NOT NULL
    ),
    CONSTRAINT organisation_invitations_revoked_check CHECK (
        revoked_at IS NULL OR (revoked_at >= created_at AND accepted_at IS NULL)
    ),
    CONSTRAINT organisation_invitations_timestamps_check CHECK (updated_at >= created_at),
    CONSTRAINT organisation_invitations_organisation_id_fkey
        FOREIGN KEY (organisation_id) REFERENCES public.organisations (id) ON DELETE RESTRICT,
    CONSTRAINT organisation_invitations_invited_by_user_id_fkey
        FOREIGN KEY (invited_by_user_id) REFERENCES public.users (id) ON DELETE RESTRICT,
    CONSTRAINT organisation_invitations_accepted_membership_fkey
        FOREIGN KEY (organisation_id, accepted_membership_id)
        REFERENCES public.organisation_memberships (organisation_id, id)
        ON DELETE SET NULL (accepted_membership_id)
);

-- At most one pending (unaccepted, unrevoked) invitation per organisation and
-- email address. Reissuing revokes the previous pending invitation first.
CREATE UNIQUE INDEX organisation_invitations_one_pending_per_email_idx
    ON public.organisation_invitations (organisation_id, email)
    WHERE accepted_at IS NULL AND revoked_at IS NULL;

CREATE INDEX organisation_invitations_organisation_id_idx
    ON public.organisation_invitations (organisation_id, created_at, id);

-- Returns the current user's active membership role in an active organisation,
-- or NULL when there is no such membership. SECURITY DEFINER lets RLS policies
-- and mutation functions inspect memberships without widening base-table
-- visibility for the runtime role. Identity comes only from transaction context.
CREATE FUNCTION public.setu_current_organisation_role(p_organisation_id uuid)
RETURNS text
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = ''
AS $$
    SELECT m.role
    FROM public.organisation_memberships AS m
    JOIN public.organisations AS o ON o.id = m.organisation_id
    WHERE m.organisation_id = p_organisation_id
      AND m.user_id = public.setu_current_user_id()
      AND m.status = 'active'
      AND o.status = 'active'
    LIMIT 1
$$;

CREATE FUNCTION public.setu_list_organisation_members()
RETURNS TABLE (
    membership_id uuid,
    user_id uuid,
    email text,
    display_name text,
    role text,
    status text,
    created_at timestamptz,
    updated_at timestamptz
)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_org_id uuid := public.setu_current_organisation_id();
BEGIN
    IF v_org_id IS NULL
       OR public.setu_current_organisation_role(v_org_id) IS NULL THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;

    RETURN QUERY
    SELECT m.id,
           m.user_id,
           u.email,
           u.display_name,
           m.role,
           m.status,
           m.created_at,
           m.updated_at
    FROM public.organisation_memberships AS m
    JOIN public.users AS u ON u.id = m.user_id
    WHERE m.organisation_id = v_org_id
    ORDER BY m.created_at, m.id;
END;
$$;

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
    SET revoked_at = pg_catalog.now(), updated_at = pg_catalog.now()
    WHERE organisation_id = v_org_id
      AND email = v_email
      AND accepted_at IS NULL
      AND revoked_at IS NULL;

    INSERT INTO public.organisation_invitations (
        id, organisation_id, email, role, invited_by_user_id,
        token_hash, expires_at
    )
    VALUES (
        pg_catalog.uuidv7(), v_org_id, v_email, p_role, v_user_id,
        p_token_hash, pg_catalog.now() + pg_catalog.make_interval(secs => p_ttl_seconds)
    )
    RETURNING id, expires_at, created_at
    INTO v_invitation_id, v_expires_at, v_created_at;

    RETURN QUERY
    SELECT v_invitation_id, v_email, p_role, v_user_id, v_expires_at, v_created_at;
END;
$$;

CREATE FUNCTION public.setu_revoke_invitation(p_invitation_id uuid)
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

    v_now := pg_catalog.now();
    UPDATE public.organisation_invitations AS i
    SET revoked_at = v_now, updated_at = v_now
    WHERE i.id = v_invitation_id;

    RETURN QUERY SELECT v_invitation_id, v_now;
END;
$$;

CREATE FUNCTION public.setu_update_membership_role(
    p_membership_id uuid,
    p_role text
)
RETURNS TABLE (
    membership_id uuid,
    user_id uuid,
    role text,
    status text,
    updated_at timestamptz
)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_caller_user_id uuid := public.setu_current_user_id();
    v_org_id uuid := public.setu_current_organisation_id();
    v_caller_role text;
    v_target_user_id uuid;
    v_target_role text;
    v_target_status text;
BEGIN
    IF v_caller_user_id IS NULL OR v_org_id IS NULL THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    v_caller_role := public.setu_current_organisation_role(v_org_id);
    IF v_caller_role IS NULL OR v_caller_role NOT IN ('owner', 'admin') THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    IF p_role IS NULL OR p_role NOT IN ('admin', 'member') THEN
        RAISE EXCEPTION 'setu_invalid_role' USING ERRCODE = '22023';
    END IF;

    SELECT m.user_id, m.role, m.status
    INTO v_target_user_id, v_target_role, v_target_status
    FROM public.organisation_memberships AS m
    WHERE m.organisation_id = v_org_id
      AND m.id = p_membership_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'setu_membership_not_found' USING ERRCODE = 'P0002';
    END IF;
    IF v_target_user_id = v_caller_user_id THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    IF v_caller_role = 'admin' AND v_target_role = 'owner' THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    IF v_target_status <> 'active' THEN
        RAISE EXCEPTION 'setu_invalid_membership_state' USING ERRCODE = '55000';
    END IF;

    RETURN QUERY
    UPDATE public.organisation_memberships AS m
    SET role = p_role, updated_at = pg_catalog.now()
    WHERE m.organisation_id = v_org_id AND m.id = p_membership_id
    RETURNING m.id, m.user_id, m.role, m.status, m.updated_at;
END;
$$;

CREATE FUNCTION public.setu_suspend_membership(p_membership_id uuid)
RETURNS TABLE (
    membership_id uuid,
    user_id uuid,
    role text,
    status text,
    updated_at timestamptz
)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_caller_user_id uuid := public.setu_current_user_id();
    v_org_id uuid := public.setu_current_organisation_id();
    v_caller_role text;
    v_target_user_id uuid;
    v_target_role text;
    v_target_status text;
BEGIN
    IF v_caller_user_id IS NULL OR v_org_id IS NULL THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    v_caller_role := public.setu_current_organisation_role(v_org_id);
    IF v_caller_role IS NULL OR v_caller_role NOT IN ('owner', 'admin') THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;

    SELECT m.user_id, m.role, m.status
    INTO v_target_user_id, v_target_role, v_target_status
    FROM public.organisation_memberships AS m
    WHERE m.organisation_id = v_org_id
      AND m.id = p_membership_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'setu_membership_not_found' USING ERRCODE = 'P0002';
    END IF;
    IF v_target_user_id = v_caller_user_id THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    IF v_caller_role = 'admin' AND v_target_role = 'owner' THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    IF v_target_status <> 'active' THEN
        RAISE EXCEPTION 'setu_invalid_membership_state' USING ERRCODE = '55000';
    END IF;

    RETURN QUERY
    UPDATE public.organisation_memberships AS m
    SET status = 'suspended', updated_at = pg_catalog.now()
    WHERE m.organisation_id = v_org_id AND m.id = p_membership_id
    RETURNING m.id, m.user_id, m.role, m.status, m.updated_at;
END;
$$;

CREATE FUNCTION public.setu_reactivate_membership(p_membership_id uuid)
RETURNS TABLE (
    membership_id uuid,
    user_id uuid,
    role text,
    status text,
    updated_at timestamptz
)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_org_id uuid := public.setu_current_organisation_id();
    v_caller_role text;
    v_target_user_id uuid;
    v_target_role text;
    v_target_status text;
BEGIN
    IF v_org_id IS NULL THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    v_caller_role := public.setu_current_organisation_role(v_org_id);
    IF v_caller_role IS NULL OR v_caller_role NOT IN ('owner', 'admin') THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;

    SELECT m.user_id, m.role, m.status
    INTO v_target_user_id, v_target_role, v_target_status
    FROM public.organisation_memberships AS m
    WHERE m.organisation_id = v_org_id
      AND m.id = p_membership_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'setu_membership_not_found' USING ERRCODE = 'P0002';
    END IF;
    IF v_caller_role = 'admin' AND v_target_role = 'owner' THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    IF v_target_status <> 'suspended' THEN
        RAISE EXCEPTION 'setu_invalid_membership_state' USING ERRCODE = '55000';
    END IF;

    RETURN QUERY
    UPDATE public.organisation_memberships AS m
    SET status = 'active', updated_at = pg_catalog.now()
    WHERE m.organisation_id = v_org_id AND m.id = p_membership_id
    RETURNING m.id, m.user_id, m.role, m.status, m.updated_at;
END;
$$;

CREATE FUNCTION public.setu_remove_membership(p_membership_id uuid)
RETURNS uuid
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_caller_user_id uuid := public.setu_current_user_id();
    v_org_id uuid := public.setu_current_organisation_id();
    v_caller_role text;
    v_target_user_id uuid;
    v_target_role text;
    v_removed_id uuid;
BEGIN
    IF v_caller_user_id IS NULL OR v_org_id IS NULL THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    v_caller_role := public.setu_current_organisation_role(v_org_id);
    IF v_caller_role IS NULL OR v_caller_role NOT IN ('owner', 'admin') THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;

    SELECT m.user_id, m.role
    INTO v_target_user_id, v_target_role
    FROM public.organisation_memberships AS m
    WHERE m.organisation_id = v_org_id
      AND m.id = p_membership_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'setu_membership_not_found' USING ERRCODE = 'P0002';
    END IF;
    IF v_target_user_id = v_caller_user_id THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    IF v_caller_role = 'admin' AND v_target_role = 'owner' THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;

    DELETE FROM public.organisation_memberships AS m
    WHERE m.organisation_id = v_org_id AND m.id = p_membership_id
    RETURNING m.id INTO v_removed_id;

    RETURN v_removed_id;
END;
$$;

CREATE FUNCTION public.setu_transfer_ownership(p_new_owner_membership_id uuid)
RETURNS TABLE (
    previous_owner_membership_id uuid,
    previous_owner_role text,
    new_owner_membership_id uuid,
    new_owner_user_id uuid,
    new_owner_role text,
    new_owner_status text
)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_caller_user_id uuid := public.setu_current_user_id();
    v_org_id uuid := public.setu_current_organisation_id();
    v_caller_role text;
    v_caller_membership_id uuid;
    v_caller_owner_user_id uuid;
    v_target_id uuid;
    v_target_user_id uuid;
    v_target_role text;
    v_target_status text;
BEGIN
    IF v_caller_user_id IS NULL OR v_org_id IS NULL THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;

    -- Serialise ownership transfers for the organisation before re-reading the
    -- caller role so concurrent transfers cannot both succeed from a stale role.
    PERFORM 1
    FROM public.organisations AS o
    WHERE o.id = v_org_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    v_caller_role := public.setu_current_organisation_role(v_org_id);
    IF v_caller_role IS DISTINCT FROM 'owner' THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;

    SELECT m.id, m.user_id
    INTO v_caller_membership_id, v_caller_owner_user_id
    FROM public.organisation_memberships AS m
    WHERE m.organisation_id = v_org_id
      AND m.user_id = v_caller_user_id
      AND m.role = 'owner'
      AND m.status = 'active'
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;

    SELECT m.id, m.user_id, m.role, m.status
    INTO v_target_id, v_target_user_id, v_target_role, v_target_status
    FROM public.organisation_memberships AS m
    WHERE m.organisation_id = v_org_id
      AND m.id = p_new_owner_membership_id
    FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'setu_membership_not_found' USING ERRCODE = 'P0002';
    END IF;
    IF v_target_id = v_caller_membership_id OR v_target_user_id = v_caller_user_id THEN
        RAISE EXCEPTION 'setu_permission_denied' USING ERRCODE = '42501';
    END IF;
    IF v_target_status <> 'active' OR v_target_role NOT IN ('admin', 'member') THEN
        RAISE EXCEPTION 'setu_invalid_membership_state' USING ERRCODE = '55000';
    END IF;

    UPDATE public.organisation_memberships AS m
    SET role = 'owner', updated_at = pg_catalog.now()
    WHERE m.organisation_id = v_org_id AND m.id = v_target_id;

    UPDATE public.organisation_memberships AS m
    SET role = 'admin', updated_at = pg_catalog.now()
    WHERE m.organisation_id = v_org_id AND m.id = v_caller_membership_id;

    RETURN QUERY
    SELECT v_caller_membership_id, 'admin'::text,
           v_target_id, v_target_user_id, 'owner'::text, 'active'::text;
END;
$$;

CREATE FUNCTION public.setu_accept_invitation(p_token_hash bytea)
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
       OR v_invitation_expires_at <= pg_catalog.now() THEN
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

    UPDATE public.organisation_invitations AS i
    SET accepted_at = pg_catalog.now(),
        accepted_membership_id = v_membership_id,
        updated_at = pg_catalog.now()
    WHERE i.id = v_invitation_id;

    RETURN QUERY
    SELECT v_membership_id, v_invitation_org_id, v_org_name, v_org_slug,
           v_org_status, v_invitation_role, 'active'::text;
END;
$$;

ALTER TABLE public.organisation_invitations ENABLE ROW LEVEL SECURITY;

CREATE POLICY organisation_invitations_select_managers
    ON public.organisation_invitations
    FOR SELECT
    TO setu_runtime
    USING (
        organisation_id = public.setu_current_organisation_id()
        AND public.setu_current_organisation_role(organisation_id) IN ('owner', 'admin')
    );

REVOKE ALL PRIVILEGES ON TABLE public.organisation_invitations FROM setu_runtime;
GRANT SELECT ON TABLE public.organisation_invitations TO setu_runtime;

REVOKE ALL ON FUNCTION public.setu_current_organisation_role(uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_list_organisation_members() FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_create_invitation(text, text, bytea, integer) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_revoke_invitation(uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_update_membership_role(uuid, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_suspend_membership(uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_reactivate_membership(uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_remove_membership(uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_transfer_ownership(uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_accept_invitation(bytea) FROM PUBLIC;

GRANT EXECUTE ON FUNCTION public.setu_current_organisation_role(uuid) TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_list_organisation_members() TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_create_invitation(text, text, bytea, integer) TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_revoke_invitation(uuid) TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_update_membership_role(uuid, text) TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_suspend_membership(uuid) TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_reactivate_membership(uuid) TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_remove_membership(uuid) TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_transfer_ownership(uuid) TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_accept_invitation(bytea) TO setu_runtime;
