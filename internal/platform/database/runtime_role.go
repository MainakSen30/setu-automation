package database

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

type requiredPrivilege struct {
	table string
	priv  string
}

var runtimeTablePrivileges = []requiredPrivilege{
	{"public.organisations", "SELECT"},
	{"public.organisation_memberships", "SELECT"},
	{"public.organisation_invitations", "SELECT"},
	{"public.users", "SELECT"},
	{"public.users", "INSERT"},
	{"public.users", "UPDATE"},
	{"public.user_sessions", "SELECT"},
	{"public.user_sessions", "INSERT"},
	{"public.user_sessions", "UPDATE"},
	{"public.email_verification_tokens", "SELECT"},
	{"public.email_verification_tokens", "INSERT"},
	{"public.email_verification_tokens", "UPDATE"},
	{"public.email_verification_tokens", "DELETE"},
}

// VerifyRuntimeRole fails clearly when the configured API connection is not a
// restricted, non-owner runtime role or is missing schema/privileges required
// by the current tenant and auth paths.
func VerifyRuntimeRole(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return errors.New("database pool is required")
	}

	var (
		roleName   string
		isSuper    bool
		bypassRLS  bool
		ownsPublic bool
		tenantRLS  map[string]bool
	)
	if err := pool.QueryRow(ctx, `
		SELECT current_user::text,
		       r.rolsuper,
		       r.rolbypassrls,
		       EXISTS (
		           SELECT 1
		           FROM pg_catalog.pg_class c
		           JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		           JOIN pg_catalog.pg_roles owner ON owner.oid = c.relowner
		           WHERE n.nspname = 'public'
		             AND c.relkind IN ('r', 'p')
		             AND owner.rolname = current_user
		       )
		FROM pg_catalog.pg_roles r
		WHERE r.rolname = current_user
	`).Scan(&roleName, &isSuper, &bypassRLS, &ownsPublic); err != nil {
		return fmt.Errorf("read runtime role attributes: %w", err)
	}
	if isSuper {
		return fmt.Errorf("runtime database role %q must not be a superuser", roleName)
	}
	if bypassRLS {
		return fmt.Errorf("runtime database role %q must not have BYPASSRLS", roleName)
	}
	if ownsPublic {
		return fmt.Errorf("runtime database role %q must not own tables in schema public", roleName)
	}

	tenantRLS = make(map[string]bool, 3)
	rows, err := pool.Query(ctx, `
		SELECT c.relname, c.relrowsecurity
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public'
		  AND c.relkind IN ('r', 'p')
		  AND c.relname IN ('organisations', 'organisation_memberships', 'organisation_invitations')
	`)
	if err != nil {
		return fmt.Errorf("read tenant table security flags: %w", err)
	}
	for rows.Next() {
		var name string
		var enabled bool
		if err := rows.Scan(&name, &enabled); err != nil {
			rows.Close()
			return fmt.Errorf("scan tenant table security flags: %w", err)
		}
		tenantRLS[name] = enabled
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate tenant table security flags: %w", err)
	}
	rows.Close()
	for _, table := range []string{"organisations", "organisation_memberships", "organisation_invitations"} {
		enabled, ok := tenantRLS[table]
		if !ok {
			return fmt.Errorf("required table public.%s does not exist; run migrations", table)
		}
		if !enabled {
			return fmt.Errorf("row level security is not enabled on public.%s", table)
		}
	}

	for _, req := range runtimeTablePrivileges {
		var ok bool
		if err := pool.QueryRow(ctx,
			"SELECT pg_catalog.has_table_privilege(current_user, $1, $2)",
			req.table, req.priv,
		).Scan(&ok); err != nil {
			return fmt.Errorf("check runtime privilege on %s: %w", req.table, err)
		}
		if !ok {
			return fmt.Errorf("runtime database role %q is missing %s privilege on %s", roleName, req.priv, req.table)
		}
	}

	// The API runtime must have zero direct privileges on the outbox table.
	for _, priv := range []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE", "REFERENCES", "TRIGGER"} {
		var ok bool
		if err := pool.QueryRow(ctx,
			"SELECT pg_catalog.has_table_privilege(current_user, 'public.invitation_outbox', $1)",
			priv,
		).Scan(&ok); err != nil {
			return fmt.Errorf("check runtime privilege on invitation_outbox: %w", err)
		}
		if ok {
			return fmt.Errorf("runtime database role %q must not have %s on public.invitation_outbox", roleName, priv)
		}
	}

	for _, signature := range []string{
		"public.setu_create_organisation(text, text)",
		"public.setu_current_organisation_role(uuid)",
		"public.setu_list_organisation_members()",
		"public.setu_reserve_invitation(text, text, bytea, integer, uuid, uuid, text)",
		"public.setu_insert_invitation_outbox(uuid, uuid, text, bytea)",
		"public.setu_revoke_invitation(uuid)",
		"public.setu_update_membership_role(uuid, text)",
		"public.setu_suspend_membership(uuid)",
		"public.setu_reactivate_membership(uuid)",
		"public.setu_remove_membership(uuid)",
		"public.setu_transfer_ownership(uuid)",
		"public.setu_accept_invitation(bytea)",
	} {
		var canExecute bool
		if err := pool.QueryRow(ctx, `
			SELECT pg_catalog.has_function_privilege(current_user, $1, 'EXECUTE')
		`, signature).Scan(&canExecute); err != nil {
			return fmt.Errorf("check runtime privilege on %s: %w", signature, err)
		}
		if !canExecute {
			return fmt.Errorf("runtime database role %q is missing EXECUTE privilege on %s", roleName, signature)
		}
	}

	return nil
}

// VerifyWorkerRole fails clearly when the configured worker connection is not
// a dedicated, restricted role with zero direct table privileges and EXECUTE
// only on the five narrow worker definer functions.
func VerifyWorkerRole(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return errors.New("database pool is required")
	}

	var (
		roleName      string
		isSuper       bool
		isCreateDB    bool
		isCreateRole  bool
		isInherit     bool
		isReplication bool
		bypassRLS     bool
		ownsPublic    bool
	)
	if err := pool.QueryRow(ctx, `
		SELECT current_user::text,
		       r.rolsuper,
		       r.rolcreatedb,
		       r.rolcreaterole,
		       r.rolinherit,
		       r.rolreplication,
		       r.rolbypassrls,
		       EXISTS (
		           SELECT 1
		           FROM pg_catalog.pg_class c
		           JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		           JOIN pg_catalog.pg_roles owner ON owner.oid = c.relowner
		           WHERE n.nspname = 'public'
		             AND c.relkind IN ('r', 'p')
		             AND owner.rolname = current_user
		       )
		FROM pg_catalog.pg_roles r
		WHERE r.rolname = current_user
	`).Scan(&roleName, &isSuper, &isCreateDB, &isCreateRole, &isInherit, &isReplication, &bypassRLS, &ownsPublic); err != nil {
		return fmt.Errorf("read worker role attributes: %w", err)
	}
	if roleName != "setu_worker" {
		return fmt.Errorf("worker database role must be setu_worker, got %q", roleName)
	}
	if isSuper || isCreateDB || isCreateRole || isInherit || isReplication || bypassRLS {
		return fmt.Errorf("worker database role %q has forbidden attributes", roleName)
	}
	if ownsPublic {
		return fmt.Errorf("worker database role %q must not own tables in schema public", roleName)
	}
	for _, other := range []string{"setu_migration", "setu_runtime"} {
		var member bool
		if err := pool.QueryRow(ctx,
			"SELECT pg_catalog.pg_has_role(current_user, $1, 'MEMBER')", other,
		).Scan(&member); err != nil {
			return fmt.Errorf("check worker role membership: %w", err)
		}
		if member {
			return fmt.Errorf("worker database role %q must not be a member of %q", roleName, other)
		}
	}

	for _, table := range []string{
		"public.organisations", "public.organisation_memberships",
		"public.organisation_invitations", "public.invitation_outbox",
		"public.users", "public.user_sessions", "public.email_verification_tokens",
		"public.schema_migrations",
	} {
		for _, priv := range []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE", "REFERENCES", "TRIGGER"} {
			var ok bool
			if err := pool.QueryRow(ctx,
				"SELECT pg_catalog.has_table_privilege(current_user, $1, $2)", table, priv,
			).Scan(&ok); err != nil {
				return fmt.Errorf("check worker privilege on %s: %w", table, err)
			}
			if ok {
				return fmt.Errorf("worker database role %q must not have %s on %s", roleName, priv, table)
			}
		}
	}

	wantExec := map[string]bool{
		"public.setu_claim_invitation_outbox(integer, integer, text)":            true,
		"public.setu_worker_validate_delivery(uuid, uuid)":                       true,
		"public.setu_complete_invitation_outbox(uuid, uuid, text)":               true,
		"public.setu_fail_invitation_outbox(uuid, uuid, text, boolean, integer)": true,
		"public.setu_release_invitation_outbox(uuid, uuid)":                      true,
	}
	rows, err := pool.Query(ctx, `
		SELECT n.nspname || '.' || p.proname || '(' ||
               COALESCE((
                   SELECT pg_catalog.string_agg(pg_catalog.format_type(arg.oid, NULL), ', ' ORDER BY arg.ord)
                   FROM pg_catalog.unnest(p.proargtypes) WITH ORDINALITY AS arg(oid, ord)
               ), '') || ')',
		       p.prosecdef,
		       COALESCE(p.proconfig @> ARRAY['search_path=""'], false),
		       EXISTS (
		           SELECT 1 FROM pg_catalog.aclexplode(
		               COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))
		           ) AS a
		           WHERE a.grantee = 0 AND a.privilege_type = 'EXECUTE'
		       )
		FROM pg_catalog.pg_proc AS p
		JOIN pg_catalog.pg_namespace AS n ON n.oid = p.pronamespace
		WHERE n.nspname = 'public'
		  AND pg_catalog.has_function_privilege(current_user, p.oid, 'EXECUTE')
	`)
	if err != nil {
		return fmt.Errorf("read worker function privileges: %w", err)
	}
	seen := make(map[string]bool, len(wantExec))
	for rows.Next() {
		var signature string
		var definer, emptySearchPath, publicExec bool
		if err := rows.Scan(&signature, &definer, &emptySearchPath, &publicExec); err != nil {
			rows.Close()
			return fmt.Errorf("scan worker function privilege: %w", err)
		}
		if !wantExec[signature] {
			rows.Close()
			return fmt.Errorf("worker database role %q has unexpected EXECUTE on %s", roleName, signature)
		}
		if !definer || !emptySearchPath || publicExec {
			rows.Close()
			return fmt.Errorf("worker function %s must be SECURITY DEFINER with empty search_path and no PUBLIC EXECUTE", signature)
		}
		seen[signature] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate worker function privileges: %w", err)
	}
	rows.Close()
	for signature := range wantExec {
		if !seen[signature] {
			return fmt.Errorf("worker database role %q is missing EXECUTE on %s", roleName, signature)
		}
	}
	return nil
}
