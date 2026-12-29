-- Roll back P1.1f membership lifecycle and invitations. Accepted memberships
-- remain in organisation_memberships; invitation records are dropped.
DROP POLICY IF EXISTS organisation_invitations_select_managers ON public.organisation_invitations;
ALTER TABLE public.organisation_invitations DISABLE ROW LEVEL SECURITY;

DROP FUNCTION public.setu_accept_invitation(bytea);
DROP FUNCTION public.setu_transfer_ownership(uuid);
DROP FUNCTION public.setu_remove_membership(uuid);
DROP FUNCTION public.setu_reactivate_membership(uuid);
DROP FUNCTION public.setu_suspend_membership(uuid);
DROP FUNCTION public.setu_update_membership_role(uuid, text);
DROP FUNCTION public.setu_revoke_invitation(uuid);
DROP FUNCTION public.setu_create_invitation(text, text, bytea, integer);
DROP FUNCTION public.setu_list_organisation_members();
DROP FUNCTION public.setu_current_organisation_role(uuid);
DROP TABLE public.organisation_invitations;
