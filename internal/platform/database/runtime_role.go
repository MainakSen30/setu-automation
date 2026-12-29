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

	for _, signature := range []string{
		"public.setu_create_organisation(text, text)",
		"public.setu_current_organisation_role(uuid)",
		"public.setu_list_organisation_members()",
		"public.setu_create_invitation(text, text, bytea, integer)",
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
