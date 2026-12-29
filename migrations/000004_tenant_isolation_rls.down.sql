-- Roll back P1.1e tenant isolation objects. The runtime role itself is
-- cluster-provisioned and is not dropped here.
DROP POLICY IF EXISTS organisation_memberships_select_own_active ON public.organisation_memberships;
DROP POLICY IF EXISTS organisations_select_tenant ON public.organisations;

ALTER TABLE public.organisation_memberships DISABLE ROW LEVEL SECURITY;
ALTER TABLE public.organisations DISABLE ROW LEVEL SECURITY;

DROP FUNCTION public.setu_create_organisation(text, text);
DROP FUNCTION public.setu_has_active_membership(uuid);
DROP FUNCTION public.setu_current_organisation_id();
DROP FUNCTION public.setu_current_user_id();

REVOKE ALL PRIVILEGES ON TABLE
    public.organisations,
    public.organisation_memberships,
    public.users,
    public.user_sessions,
    public.email_verification_tokens
FROM setu_runtime;
REVOKE USAGE ON SCHEMA public FROM setu_runtime;

-- Restore the P1.1b trigger function definition and default execute grant.
CREATE OR REPLACE FUNCTION public.setu_assert_organisation_has_active_owner() RETURNS trigger
LANGUAGE plpgsql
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
        FROM unnest(org_ids) AS t(candidate_id)
        ORDER BY t.candidate_id
    LOOP
        -- Serialise concurrent last-owner changes for the same organisation.
        PERFORM 1
        FROM organisations
        WHERE id = org_id
        FOR UPDATE;
        IF NOT FOUND THEN
            -- Organisation was deleted in the same transaction.
            CONTINUE;
        END IF;

        IF NOT EXISTS (
            SELECT 1
            FROM organisation_memberships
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
ALTER FUNCTION public.setu_assert_organisation_has_active_owner() SECURITY INVOKER;
ALTER FUNCTION public.setu_assert_organisation_has_active_owner() RESET search_path;
GRANT EXECUTE ON FUNCTION public.setu_assert_organisation_has_active_owner() TO PUBLIC;
