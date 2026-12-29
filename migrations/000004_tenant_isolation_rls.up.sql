-- P1.1e: Database-enforced tenant isolation foundation.
--
-- Enables row level security on the tenant-owned tables, adds transaction
-- scoped identity/context helper functions, replaces the ownership trigger
-- function with a hardened SECURITY DEFINER version, and grants the runtime
-- role only the privileges it needs. The runtime role (setu_runtime) must be
-- provisioned before this migration is applied; see docs/DATABASE.md.
--
-- Table owner is the migration role. RLS is enabled but not FORCEd: the
-- runtime role is a non-owner and is always subject to RLS, while the owner
-- requires bypass for migrations and for the narrow SECURITY DEFINER helpers
-- below. The runtime role cannot become owner or bypass RLS.

-- Context readers return NULL for missing or malformed settings so policies
-- fail closed instead of raising cast errors.
CREATE FUNCTION public.setu_current_user_id() RETURNS uuid
LANGUAGE sql
STABLE
SET search_path = ''
AS $$
    SELECT CASE
        WHEN pg_catalog.current_setting('setu.user_id', true)
             ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
        THEN pg_catalog.current_setting('setu.user_id', true)::uuid
    END
$$;

CREATE FUNCTION public.setu_current_organisation_id() RETURNS uuid
LANGUAGE sql
STABLE
SET search_path = ''
AS $$
    SELECT CASE
        WHEN pg_catalog.current_setting('setu.organisation_id', true)
             ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
        THEN pg_catalog.current_setting('setu.organisation_id', true)::uuid
    END
$$;

-- Policy helper. SECURITY DEFINER is required so the policy can check the
-- caller's active membership without recursively evaluating the memberships
-- RLS policy. It derives the user from transaction context, never a parameter.
CREATE FUNCTION public.setu_has_active_membership(p_organisation_id uuid)
RETURNS boolean
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = ''
AS $$
    SELECT EXISTS (
        SELECT 1
        FROM public.organisation_memberships AS m
        JOIN public.organisations AS o ON o.id = m.organisation_id
        WHERE m.organisation_id = p_organisation_id
          AND m.user_id = public.setu_current_user_id()
          AND m.status = 'active'
          AND o.status = 'active'
    )
$$;

-- Organisation creation is the only write path granted to the runtime role
-- for tenant tables. Running it as the owner lets it insert the organisation
-- and its first owner atomically without granting direct INSERT on either
-- table or exposing an insert policy that could be abused to join another
-- organisation.
CREATE FUNCTION public.setu_create_organisation(p_name text, p_slug text)
RETURNS TABLE (
    organisation_id uuid,
    organisation_name text,
    organisation_slug text,
    organisation_status text,
    membership_id uuid,
    membership_role text,
    membership_status text
)
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    v_user_id uuid := public.setu_current_user_id();
    v_org_id uuid;
    v_org_name text;
    v_org_slug text;
    v_org_status text;
    v_membership_id uuid;
    v_membership_role text;
    v_membership_status text;
BEGIN
    IF v_user_id IS NULL THEN
        RAISE EXCEPTION 'user context is required'
            USING ERRCODE = 'insufficient_privilege';
    END IF;
    IF pg_catalog.current_setting('setu.organisation_id', true) IS NOT NULL
       AND pg_catalog.current_setting('setu.organisation_id', true) <> '' THEN
        RAISE EXCEPTION 'organisation creation requires global user context'
            USING ERRCODE = 'insufficient_privilege';
    END IF;

    INSERT INTO public.organisations (id, name, slug)
    VALUES (pg_catalog.uuidv7(), p_name, p_slug)
    RETURNING id, name, slug, status
    INTO v_org_id, v_org_name, v_org_slug, v_org_status;

    INSERT INTO public.organisation_memberships (id, organisation_id, user_id, role, status)
    VALUES (pg_catalog.uuidv7(), v_org_id, v_user_id, 'owner', 'active')
    RETURNING id, role, status
    INTO v_membership_id, v_membership_role, v_membership_status;

    RETURN QUERY
    SELECT v_org_id, v_org_name, v_org_slug, v_org_status,
           v_membership_id, v_membership_role, v_membership_status;
END;
$$;

-- The deferred ownership trigger runs at commit as the invoking runtime role,
-- after SECURITY DEFINER callers have returned. It must inspect every owner
-- membership in the organisation, so it is SECURITY DEFINER as the owner.
CREATE OR REPLACE FUNCTION public.setu_assert_organisation_has_active_owner() RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = ''
AS $$
DECLARE
    org_ids uuid[];
    org_id uuid;
BEGIN
    IF TG_TABLE_NAME = 'organisations' THEN
        org_ids := ARRAY[NEW.id];
    ELSIF TG_OP = 'INSERT' THEN
        org_ids := ARRAY[NEW.organisation_id];
    ELSIF TG_OP = 'DELETE' THEN
        org_ids := ARRAY[OLD.organisation_id];
    ELSE
        org_ids := ARRAY[OLD.organisation_id, NEW.organisation_id];
    END IF;

    FOR org_id IN
        SELECT DISTINCT t.candidate_id
        FROM pg_catalog.unnest(org_ids) AS t(candidate_id)
        ORDER BY t.candidate_id
    LOOP
        -- Serialise concurrent last-owner changes for the same organisation.
        PERFORM 1
        FROM public.organisations
        WHERE id = org_id
        FOR UPDATE;
        IF NOT FOUND THEN
            -- Organisation was deleted in the same transaction.
            CONTINUE;
        END IF;

        IF NOT EXISTS (
            SELECT 1
            FROM public.organisation_memberships
            WHERE organisation_id = org_id
              AND role = 'owner'
              AND status = 'active'
        ) THEN
            RAISE EXCEPTION 'organisation % must have at least one active owner', org_id
                USING ERRCODE = 'check_violation';
        END IF;
    END LOOP;

    RETURN NULL;
END;
$$;

ALTER TABLE public.organisations ENABLE ROW LEVEL SECURITY;
ALTER TABLE public.organisation_memberships ENABLE ROW LEVEL SECURITY;

-- User context (organisation setting absent) allows a user to see active
-- organisations they actively belong to. Organisation context narrows this to
-- that one organisation. No row is visible without valid context.
CREATE POLICY organisations_select_tenant
    ON public.organisations
    FOR SELECT
    TO setu_runtime
    USING (
        status = 'active'
        AND public.setu_current_user_id() IS NOT NULL
        AND public.setu_has_active_membership(id)
        AND (
            COALESCE(pg_catalog.current_setting('setu.organisation_id', true), '') = ''
            OR id = public.setu_current_organisation_id()
        )
    );

CREATE POLICY organisation_memberships_select_own_active
    ON public.organisation_memberships
    FOR SELECT
    TO setu_runtime
    USING (
        user_id = public.setu_current_user_id()
        AND public.setu_current_user_id() IS NOT NULL
        AND status = 'active'
        AND public.setu_has_active_membership(organisation_id)
        AND (
            COALESCE(pg_catalog.current_setting('setu.organisation_id', true), '') = ''
            OR organisation_id = public.setu_current_organisation_id()
        )
    );

-- Runtime privileges: tenant tables are read-only; writes go through the
-- creation function. Global auth tables are not tenant-owned and keep no RLS,
-- but the runtime role receives only the DML each auth flow needs.
REVOKE ALL PRIVILEGES ON TABLE
    public.organisations,
    public.organisation_memberships,
    public.users,
    public.user_sessions,
    public.email_verification_tokens
FROM setu_runtime;

GRANT USAGE ON SCHEMA public TO setu_runtime;

GRANT SELECT ON TABLE
    public.organisations,
    public.organisation_memberships
TO setu_runtime;

GRANT SELECT, INSERT, UPDATE ON TABLE public.users TO setu_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.user_sessions TO setu_runtime;
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE public.email_verification_tokens TO setu_runtime;

REVOKE ALL ON FUNCTION public.setu_current_user_id() FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_current_organisation_id() FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_has_active_membership(uuid) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_create_organisation(text, text) FROM PUBLIC;
REVOKE ALL ON FUNCTION public.setu_assert_organisation_has_active_owner() FROM PUBLIC;

GRANT EXECUTE ON FUNCTION public.setu_current_user_id() TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_current_organisation_id() TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_has_active_membership(uuid) TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_create_organisation(text, text) TO setu_runtime;
GRANT EXECUTE ON FUNCTION public.setu_assert_organisation_has_active_owner() TO setu_runtime;
