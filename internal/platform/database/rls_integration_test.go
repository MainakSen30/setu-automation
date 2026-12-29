//go:build integration

package database_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/setu/internal/auth"
	"example.com/setu/internal/config"
	"example.com/setu/internal/httpserver"
	"example.com/setu/internal/organisation"
	. "example.com/setu/internal/platform/database"
)

func queryStringColumn(ctx context.Context, tx pgx.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func sortedStrings(values []string) []string {
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}

func sameStrings(a, b []string) bool {
	a = sortedStrings(a)
	b = sortedStrings(b)
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func userColumn(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, query string) []string {
	t.Helper()
	var values []string
	if err := WithUserContext(ctx, pool, userID, func(tx pgx.Tx) error {
		var err error
		values, err = queryStringColumn(ctx, tx, query)
		return err
	}); err != nil {
		t.Fatalf("user context query failed: %v", err)
	}
	return values
}

func organisationColumn(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, organisationID, query string) []string {
	t.Helper()
	var values []string
	if err := WithOrganisationContext(ctx, pool, userID, organisationID, func(tx pgx.Tx) error {
		var err error
		values, err = queryStringColumn(ctx, tx, query)
		return err
	}); err != nil {
		t.Fatalf("organisation context query failed: %v", err)
	}
	return values
}

func TestRLSSchemaHardeningIntegration(t *testing.T) {
	admin, _, ctx := MigratedTestRuntimePool(t)
	Assert000004Schema(t, ctx, admin)
}

func TestRuntimeRolePrivilegesIntegration(t *testing.T) {
	admin, runtime, ctx := MigratedTestRuntimePool(t)

	if err := VerifyRuntimeRole(ctx, runtime); err != nil {
		t.Fatalf("VerifyRuntimeRole(runtime) error = %v", err)
	}
	if err := VerifyRuntimeRole(ctx, admin); err == nil {
		t.Fatal("VerifyRuntimeRole(admin) error = nil, want rejection of privileged migration role")
	}

	var role string
	var isSuper, bypass bool
	if err := runtime.QueryRow(ctx, `
		SELECT current_user::text, r.rolsuper, r.rolbypassrls
		FROM pg_catalog.pg_roles r
		WHERE r.rolname = current_user
	`).Scan(&role, &isSuper, &bypass); err != nil {
		t.Fatalf("query runtime role attributes: %v", err)
	}
	if role != "setu_runtime" || isSuper || bypass {
		t.Fatalf("runtime role = (%s, super=%v, bypassrls=%v), want setu_runtime non-superuser without BYPASSRLS", role, isSuper, bypass)
	}

	var ownedTables int
	if err := runtime.QueryRow(ctx, `
		SELECT count(*)
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_catalog.pg_roles owner ON owner.oid = c.relowner
		WHERE n.nspname = 'public' AND owner.rolname = current_user
	`).Scan(&ownedTables); err != nil {
		t.Fatalf("count runtime-owned tables: %v", err)
	}
	if ownedTables != 0 {
		t.Errorf("runtime role owns %d tables in public, want 0", ownedTables)
	}

	var ownerRole string
	if err := admin.QueryRow(ctx, "SELECT tableowner FROM pg_catalog.pg_tables WHERE schemaname='public' AND tablename='organisations'").Scan(&ownerRole); err != nil {
		t.Fatalf("read table owner: %v", err)
	}
	var isMember bool
	if err := admin.QueryRow(ctx, "SELECT pg_catalog.pg_has_role('setu_runtime', $1, 'MEMBER')", ownerRole).Scan(&isMember); err != nil {
		t.Fatalf("check runtime role membership: %v", err)
	}
	if isMember {
		t.Error("runtime role is a member of the migration/table-owner role")
	}

	privilegeChecks := []struct {
		table string
		priv  string
		want  bool
	}{
		{"public.organisations", "SELECT", true},
		{"public.organisations", "INSERT", false},
		{"public.organisations", "UPDATE", false},
		{"public.organisations", "DELETE", false},
		{"public.organisations", "TRUNCATE", false},
		{"public.organisation_memberships", "SELECT", true},
		{"public.organisation_memberships", "INSERT", false},
		{"public.organisation_memberships", "UPDATE", false},
		{"public.organisation_memberships", "DELETE", false},
		{"public.organisation_memberships", "TRUNCATE", false},
		{"public.users", "SELECT", true},
		{"public.users", "INSERT", true},
		{"public.users", "UPDATE", true},
		{"public.users", "DELETE", false},
		{"public.user_sessions", "SELECT", true},
		{"public.user_sessions", "INSERT", true},
		{"public.user_sessions", "UPDATE", true},
		{"public.user_sessions", "DELETE", false},
		{"public.email_verification_tokens", "SELECT", true},
		{"public.email_verification_tokens", "INSERT", true},
		{"public.email_verification_tokens", "UPDATE", true},
		{"public.email_verification_tokens", "DELETE", true},
		{"public.email_verification_tokens", "TRUNCATE", false},
	}
	for _, check := range privilegeChecks {
		var ok bool
		if err := runtime.QueryRow(ctx,
			"SELECT pg_catalog.has_table_privilege(current_user, $1, $2)", check.table, check.priv,
		).Scan(&ok); err != nil {
			t.Fatalf("check privilege %s on %s: %v", check.priv, check.table, err)
		}
		if ok != check.want {
			t.Errorf("runtime %s on %s = %v, want %v", check.priv, check.table, ok, check.want)
		}
	}

	if _, err := admin.Exec(ctx, "CREATE TABLE public.setu_ungranted_probe (id integer PRIMARY KEY)"); err != nil {
		t.Fatalf("create ungranted probe table: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(ctx, "DROP TABLE IF EXISTS public.setu_ungranted_probe")
	})
	_, err := runtime.Exec(ctx, "SELECT count(*) FROM public.setu_ungranted_probe")
	RequirePgError(t, err, "42501", "")

	ddlAttempts := []struct {
		name string
		sql  string
	}{
		{"create table", "CREATE TABLE public.setu_runtime_probe (id integer)"},
		{"alter table", "ALTER TABLE public.organisations ADD COLUMN probe text"},
		{"disable rls", "ALTER TABLE public.organisations DISABLE ROW LEVEL SECURITY"},
		{"force rls", "ALTER TABLE public.organisations FORCE ROW LEVEL SECURITY"},
		{"create policy", "CREATE POLICY probe ON public.organisations FOR SELECT TO setu_runtime USING (true)"},
		{"create role", "CREATE ROLE setu_runtime_probe_role"},
		{"alter role", "ALTER ROLE setu_runtime BYPASSRLS"},
		{"read migration state", "SELECT count(*) FROM public.schema_migrations"},
		{"insert organisation", "INSERT INTO public.organisations (name, slug) VALUES ('Nope', 'nope-org')"},
		{"update organisation", "UPDATE public.organisations SET name = name"},
		{"delete organisation", "DELETE FROM public.organisations"},
		{"truncate organisation", "TRUNCATE public.organisations"},
		{"insert membership", "INSERT INTO public.organisation_memberships (organisation_id, user_id, role, status) VALUES (gen_random_uuid(), gen_random_uuid(), 'owner', 'active')"},
		{"update membership", "UPDATE public.organisation_memberships SET role = role"},
		{"delete membership", "DELETE FROM public.organisation_memberships"},
	}
	for _, attempt := range ddlAttempts {
		t.Run(attempt.name, func(t *testing.T) {
			_, err := runtime.Exec(ctx, attempt.sql)
			RequirePgError(t, err, "42501", "")
		})
	}
}

func TestTenantRLSIsolationIntegration(t *testing.T) {
	admin, runtime, ctx := MigratedTestRuntimePool(t)

	alice := insertActiveUser(t, ctx, admin, "rls-alice@example.com", "Alice")
	bob := insertActiveUser(t, ctx, admin, "rls-bob@example.com", "Bob")
	carol := insertActiveUser(t, ctx, admin, "rls-carol@example.com", "Carol")

	orgA, aliceMemA := CreateOrgWithOwner(t, ctx, admin, "Alpha", "rls-alpha", alice)
	orgC, aliceMemC := CreateOrgWithOwner(t, ctx, admin, "Gamma", "rls-gamma", alice)
	orgB, bobMemB := CreateOrgWithOwner(t, ctx, admin, "Beta", "rls-beta", bob)
	orgSuspended, _ := CreateOrgWithOwner(t, ctx, admin, "Suspended", "rls-suspended", carol)
	orgDisabled, _ := CreateOrgWithOwner(t, ctx, admin, "Disabled", "rls-disabled", carol)
	InsertMembership(t, ctx, admin, orgA, carol, "member", "suspended")
	if _, err := admin.Exec(ctx, "UPDATE organisations SET status = 'suspended' WHERE id = $1", orgSuspended); err != nil {
		t.Fatalf("suspend organisation: %v", err)
	}
	if _, err := admin.Exec(ctx, "UPDATE organisations SET status = 'disabled' WHERE id = $1", orgDisabled); err != nil {
		t.Fatalf("disable organisation: %v", err)
	}

	if got := userColumn(t, ctx, runtime, alice, "SELECT id::text FROM organisations"); !sameStrings(got, []string{orgA, orgC}) {
		t.Errorf("alice organisations = %v, want [%s %s]", got, orgA, orgC)
	}
	if got := userColumn(t, ctx, runtime, alice, "SELECT id::text FROM organisation_memberships"); !sameStrings(got, []string{aliceMemA, aliceMemC}) {
		t.Errorf("alice memberships = %v, want own active memberships only", got)
	}
	if got := userColumn(t, ctx, runtime, bob, "SELECT id::text FROM organisations"); !sameStrings(got, []string{orgB}) {
		t.Errorf("bob organisations = %v, want [%s]", got, orgB)
	}
	if got := userColumn(t, ctx, runtime, bob, "SELECT id::text FROM organisation_memberships"); !sameStrings(got, []string{bobMemB}) {
		t.Errorf("bob memberships = %v, want [%s]", got, bobMemB)
	}

	if got := userColumn(t, ctx, runtime, carol, "SELECT id::text FROM organisations"); len(got) != 0 {
		t.Errorf("carol organisations = %v, want none (suspended/disabled orgs and suspended membership)", got)
	}
	if got := userColumn(t, ctx, runtime, carol, "SELECT id::text FROM organisation_memberships"); len(got) != 0 {
		t.Errorf("carol memberships = %v, want none", got)
	}

	var orgCount, membershipCount int
	if err := runtime.QueryRow(ctx, "SELECT count(*) FROM organisations").Scan(&orgCount); err != nil {
		t.Fatalf("count organisations without context: %v", err)
	}
	if err := runtime.QueryRow(ctx, "SELECT count(*) FROM organisation_memberships").Scan(&membershipCount); err != nil {
		t.Fatalf("count memberships without context: %v", err)
	}
	if orgCount != 0 || membershipCount != 0 {
		t.Errorf("without context counts = (%d, %d), want (0, 0)", orgCount, membershipCount)
	}

	if got := organisationColumn(t, ctx, runtime, alice, orgA, "SELECT id::text FROM organisations"); !sameStrings(got, []string{orgA}) {
		t.Errorf("alice orgA organisations = %v, want [%s]", got, orgA)
	}
	if got := organisationColumn(t, ctx, runtime, alice, orgA, "SELECT id::text FROM organisation_memberships"); !sameStrings(got, []string{aliceMemA}) {
		t.Errorf("alice orgA memberships = %v, want [%s]", got, aliceMemA)
	}
	if got := organisationColumn(t, ctx, runtime, alice, orgB, "SELECT id::text FROM organisations"); len(got) != 0 {
		t.Errorf("alice orgB organisations = %v, want none (non-member)", got)
	}
	if got := organisationColumn(t, ctx, runtime, carol, orgA, "SELECT id::text FROM organisations"); len(got) != 0 {
		t.Errorf("carol orgA organisations = %v, want none (suspended membership)", got)
	}
	if got := organisationColumn(t, ctx, runtime, carol, orgSuspended, "SELECT id::text FROM organisations"); len(got) != 0 {
		t.Errorf("carol suspended org = %v, want none (inactive organisation)", got)
	}

	tx, err := runtime.Begin(ctx)
	if err != nil {
		t.Fatalf("begin raw context tx: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT pg_catalog.set_config('setu.organisation_id', $1, true)", orgA); err != nil {
		t.Fatalf("set organisation setting alone: %v", err)
	}
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM organisations").Scan(&orgCount); err != nil {
		t.Fatalf("count orgs with only org context: %v", err)
	}
	if orgCount != 0 {
		t.Errorf("organisations with only org context = %d, want 0", orgCount)
	}

	tx2, err := runtime.Begin(ctx)
	if err != nil {
		t.Fatalf("begin malformed context tx: %v", err)
	}
	defer func() { _ = tx2.Rollback(ctx) }()
	if _, err := tx2.Exec(ctx, "SELECT pg_catalog.set_config('setu.user_id', 'not-a-uuid', true), pg_catalog.set_config('setu.organisation_id', 'also-bad', true)"); err != nil {
		t.Fatalf("set malformed context: %v", err)
	}
	if err := tx2.QueryRow(ctx, "SELECT count(*) FROM organisations").Scan(&orgCount); err != nil {
		t.Fatalf("count orgs with malformed context: %v", err)
	}
	if orgCount != 0 {
		t.Errorf("organisations with malformed context = %d, want 0", orgCount)
	}
	tx3, err := runtime.Begin(ctx)
	if err != nil {
		t.Fatalf("begin malformed org context tx: %v", err)
	}
	defer func() { _ = tx3.Rollback(ctx) }()
	if _, err := tx3.Exec(ctx, "SELECT pg_catalog.set_config('setu.user_id', $1, true), pg_catalog.set_config('setu.organisation_id', 'not-a-uuid', true)", alice); err != nil {
		t.Fatalf("set malformed org context: %v", err)
	}
	if err := tx3.QueryRow(ctx, "SELECT count(*) FROM organisations").Scan(&orgCount); err != nil {
		t.Fatalf("count orgs with malformed org context: %v", err)
	}
	if orgCount != 0 {
		t.Errorf("organisations with malformed org context = %d, want 0", orgCount)
	}
}

func TestOrganisationCreationRLSIntegration(t *testing.T) {
	admin, runtime, ctx := MigratedTestRuntimePool(t)
	svc := newOrganisationTestService(t, runtime)

	alice := insertActiveUser(t, ctx, admin, "create-alice@example.com", "Alice")
	bob := insertActiveUser(t, ctx, admin, "create-bob@example.com", "Bob")
	existingOrg, _ := CreateOrgWithOwner(t, ctx, admin, "Existing", "existing-org", alice)

	result, err := svc.Create(ctx, alice, organisation.CreateInput{
		Name: "  Runtime Created  ",
		Slug: "  Runtime_Created  ",
	})
	if err != nil {
		t.Fatalf("Create() under runtime role error = %v", err)
	}
	if result.Organisation.ID == "" || result.Organisation.Name != "Runtime Created" ||
		result.Organisation.Slug != "runtime-created" || result.Organisation.Status != "active" ||
		result.Membership.ID == "" || result.Membership.Role != organisation.RoleOwner ||
		result.Membership.Status != "active" {
		t.Errorf("Create() result = %+v", result)
	}

	if got := userColumn(t, ctx, runtime, alice, "SELECT id::text FROM organisations"); !sameStrings(got, []string{existingOrg, result.Organisation.ID}) {
		t.Errorf("alice organisations after runtime create = %v", got)
	}
	if got := organisationColumn(t, ctx, runtime, alice, result.Organisation.ID, "SELECT id::text FROM organisation_memberships"); !sameStrings(got, []string{result.Membership.ID}) {
		t.Errorf("new organisation memberships in org context = %v", got)
	}

	var ownerCount int
	if err := admin.QueryRow(ctx, `
		SELECT count(*)
		FROM organisation_memberships
		WHERE organisation_id = $1 AND user_id = $2 AND role = 'owner' AND status = 'active'
	`, result.Organisation.ID, alice).Scan(&ownerCount); err != nil {
		t.Fatalf("count created owner: %v", err)
	}
	if ownerCount != 1 {
		t.Errorf("created organisation active owner count = %d, want 1", ownerCount)
	}

	_, err = svc.Create(ctx, alice, organisation.CreateInput{Name: "Duplicate", Slug: "runtime-created"})
	if !errors.Is(err, organisation.ErrSlugTaken) {
		t.Errorf("duplicate slug error = %v, want ErrSlugTaken", err)
	}
	_, err = svc.Create(ctx, bob, organisation.CreateInput{Name: "Duplicate", Slug: "runtime-created"})
	if !errors.Is(err, organisation.ErrSlugTaken) {
		t.Errorf("cross-user duplicate slug error = %v, want ErrSlugTaken", err)
	}
	if count := CountRows(t, ctx, admin, "SELECT count(*) FROM organisations WHERE slug = 'runtime-created'"); count != 1 {
		t.Errorf("organisations with duplicate slug = %d, want 1", count)
	}
	if count := CountRows(t, ctx, admin, "SELECT count(*) FROM organisations WHERE slug = 'runtime-created' AND NOT EXISTS (SELECT 1 FROM organisation_memberships WHERE organisation_id = organisations.id)"); count != 0 {
		t.Error("duplicate slug failure left an ownerless organisation")
	}

	tx, err := runtime.Begin(ctx)
	if err != nil {
		t.Fatalf("begin org-context create tx: %v", err)
	}
	if err := SetOrganisationContext(ctx, tx, alice, existingOrg); err != nil {
		t.Fatalf("SetOrganisationContext() error = %v", err)
	}
	_, err = tx.Exec(ctx, "SELECT * FROM public.setu_create_organisation('Nope', 'nope-org')")
	RequirePgError(t, err, "42501", "")
	_ = tx.Rollback(ctx)

	txNoUser, err := runtime.Begin(ctx)
	if err != nil {
		t.Fatalf("begin no-context create tx: %v", err)
	}
	_, err = txNoUser.Exec(ctx, "SELECT * FROM public.setu_create_organisation('Nope', 'nope-no-user')")
	RequirePgError(t, err, "42501", "")
	_ = txNoUser.Rollback(ctx)

	err = WithUserContext(ctx, runtime, alice, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "INSERT INTO organisations (name, slug) VALUES ('Direct', 'direct-org')")
		return err
	})
	RequirePgError(t, err, "42501", "")

	sentinel := errors.New("force rollback")
	err = WithUserContext(ctx, runtime, alice, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT * FROM public.setu_create_organisation('Rollback', 'rollback-org')"); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("rollback creation error = %v, want sentinel", err)
	}
	if count := CountRows(t, ctx, admin, "SELECT count(*) FROM organisations WHERE slug = 'rollback-org'"); count != 0 {
		t.Errorf("rolled-back organisation count = %d, want 0", count)
	}
}

func TestContextTransactionIsolationIntegration(t *testing.T) {
	admin, _, ctx := MigratedTestRuntimePool(t)

	runtimeURL := RuntimeTestDatabaseURL(t)
	tightCfg := RuntimeTestConfig(runtimeURL)
	tightCfg.MaxConns = 1
	tightCfg.MinConns = 1
	tightPool, err := New(ctx, tightCfg)
	if err != nil {
		t.Fatalf("New(tight runtime pool) error = %v", err)
	}
	t.Cleanup(tightPool.Close)

	alice := insertActiveUser(t, ctx, admin, "pool-alice@example.com", "Alice")
	bob := insertActiveUser(t, ctx, admin, "pool-bob@example.com", "Bob")
	orgA, _ := CreateOrgWithOwner(t, ctx, admin, "Pool Alpha", "pool-alpha", alice)
	orgB, _ := CreateOrgWithOwner(t, ctx, admin, "Pool Beta", "pool-beta", bob)

	var gotUser, gotOrg string
	err = WithUserContext(ctx, tightPool, alice, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(current_setting('setu.user_id', true), ''),
			       COALESCE(current_setting('setu.organisation_id', true), '')
		`).Scan(&gotUser, &gotOrg); err != nil {
			return err
		}
		ids, err := queryStringColumn(ctx, tx, "SELECT id::text FROM organisations ORDER BY id")
		if err != nil {
			return err
		}
		if !sameStrings(ids, []string{orgA}) {
			return fmt.Errorf("alice user context organisations = %v, want [%s]", ids, orgA)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithUserContext(alice) error = %v", err)
	}
	if gotUser != alice || gotOrg != "" {
		t.Errorf("inside user context settings = (%q, %q), want (%q, \"\")", gotUser, gotOrg, alice)
	}
	assertNoContextOnPool(t, ctx, tightPool)
	if got := userColumn(t, ctx, tightPool, bob, "SELECT id::text FROM organisations"); !sameStrings(got, []string{orgB}) {
		t.Errorf("bob organisations after alice commit = %v, want [%s]", got, orgB)
	}

	err = WithOrganisationContext(ctx, tightPool, alice, orgA, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT COALESCE(current_setting('setu.user_id', true), ''),
			       COALESCE(current_setting('setu.organisation_id', true), '')
		`).Scan(&gotUser, &gotOrg); err != nil {
			return err
		}
		ids, err := queryStringColumn(ctx, tx, "SELECT id::text FROM organisations ORDER BY id")
		if err != nil {
			return err
		}
		if !sameStrings(ids, []string{orgA}) {
			return fmt.Errorf("alice org context organisations = %v, want [%s]", ids, orgA)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithOrganisationContext() error = %v", err)
	}
	if gotUser != alice || gotOrg != orgA {
		t.Errorf("inside org context settings = (%q, %q), want (%q, %q)", gotUser, gotOrg, alice, orgA)
	}
	assertNoContextOnPool(t, ctx, tightPool)

	err = WithUserContext(ctx, tightPool, alice, func(tx pgx.Tx) error {
		var orgSetting string
		if err := tx.QueryRow(ctx, "SELECT COALESCE(current_setting('setu.organisation_id', true), '')").Scan(&orgSetting); err != nil {
			return err
		}
		if orgSetting != "" {
			return fmt.Errorf("organisation context = %q after switching to user context, want empty", orgSetting)
		}
		ids, err := queryStringColumn(ctx, tx, "SELECT id::text FROM organisations")
		if err != nil {
			return err
		}
		if !sameStrings(ids, []string{orgA}) {
			return fmt.Errorf("alice user context after org context = %v, want [%s]", ids, orgA)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("user context after org context error = %v", err)
	}
	assertNoContextOnPool(t, ctx, tightPool)

	sentinel := errors.New("context rollback sentinel")
	err = WithUserContext(ctx, tightPool, alice, func(tx pgx.Tx) error {
		var userSetting string
		if err := tx.QueryRow(ctx, "SELECT current_setting('setu.user_id', true)").Scan(&userSetting); err != nil {
			return err
		}
		if userSetting != alice {
			return fmt.Errorf("user context inside rollback callback = %q, want %q", userSetting, alice)
		}
		if _, err := tx.Exec(ctx, "SELECT * FROM public.setu_create_organisation('Rolled Back', 'context-rollback')"); err != nil {
			return err
		}
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("WithUserContext rollback error = %v, want sentinel", err)
	}
	assertNoContextOnPool(t, ctx, tightPool)
	if count := CountRows(t, ctx, admin, "SELECT count(*) FROM organisations WHERE slug = 'context-rollback'"); count != 0 {
		t.Errorf("rolled-back organisation count = %d, want 0", count)
	}

	err = WithOrganisationContext(ctx, tightPool, alice, orgA, func(tx pgx.Tx) error {
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("WithOrganisationContext rollback error = %v, want sentinel", err)
	}
	assertNoContextOnPool(t, ctx, tightPool)

	err = WithUserContext(ctx, tightPool, alice, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, "SELECT * FROM public.setu_create_organisation('Committed', 'context-commit')")
		return err
	})
	if err != nil {
		t.Fatalf("WithUserContext create commit error = %v", err)
	}
	if count := CountRows(t, ctx, admin, "SELECT count(*) FROM organisations WHERE slug = 'context-commit'"); count != 1 {
		t.Errorf("committed organisation count = %d, want 1", count)
	}
	assertNoContextOnPool(t, ctx, tightPool)

	called := false
	err = WithUserContext(ctx, tightPool, "not-a-uuid", func(tx pgx.Tx) error {
		called = true
		return nil
	})
	if err == nil || called {
		t.Errorf("invalid user UUID error = %v, callback called = %v", err, called)
	}
	called = false
	err = WithOrganisationContext(ctx, tightPool, alice, "'; DROP TABLE organisations; --", func(tx pgx.Tx) error {
		called = true
		return nil
	})
	if err == nil || called {
		t.Errorf("invalid organisation UUID error = %v, callback called = %v", err, called)
	}
	called = false
	err = WithOrganisationContext(ctx, tightPool, "", orgA, func(tx pgx.Tx) error {
		called = true
		return nil
	})
	if err == nil || called {
		t.Errorf("missing user UUID error = %v, callback called = %v", err, called)
	}
}

func assertNoContextOnPool(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	var userSetting, orgSetting string
	if err := pool.QueryRow(ctx, `
		SELECT COALESCE(current_setting('setu.user_id', true), ''),
		       COALESCE(current_setting('setu.organisation_id', true), '')
	`).Scan(&userSetting, &orgSetting); err != nil {
		t.Fatalf("read pooled connection settings: %v", err)
	}
	if userSetting != "" || orgSetting != "" {
		t.Errorf("pooled connection retained context settings (%q, %q), want empty", userSetting, orgSetting)
	}
	var orgCount int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM organisations").Scan(&orgCount); err != nil {
		t.Fatalf("count organisations without context: %v", err)
	}
	if orgCount != 0 {
		t.Errorf("organisations visible without context after transaction = %d, want 0", orgCount)
	}
}

func TestContextConcurrentIsolationIntegration(t *testing.T) {
	admin, runtime, ctx := MigratedTestRuntimePool(t)

	alice := insertActiveUser(t, ctx, admin, "concurrent-alice@example.com", "Alice")
	bob := insertActiveUser(t, ctx, admin, "concurrent-bob@example.com", "Bob")
	orgA, _ := CreateOrgWithOwner(t, ctx, admin, "Concurrent Alpha", "concurrent-alpha", alice)
	orgB, _ := CreateOrgWithOwner(t, ctx, admin, "Concurrent Beta", "concurrent-beta", bob)

	const workers = 6
	const iterations = 15
	errCh := make(chan error, workers*iterations)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			userID, orgID := alice, orgA
			otherOrg := orgB
			if worker%2 == 1 {
				userID, orgID = bob, orgB
				otherOrg = orgA
			}
			for i := 0; i < iterations; i++ {
				err := WithUserContext(ctx, runtime, userID, func(tx pgx.Tx) error {
					ids, err := queryStringColumn(ctx, tx, "SELECT id::text FROM organisations")
					if err != nil {
						return err
					}
					if !sameStrings(ids, []string{orgID}) {
						return fmt.Errorf("user context leaked: got %v, want [%s]", ids, orgID)
					}
					return nil
				})
				if err != nil {
					errCh <- err
					continue
				}
				err = WithOrganisationContext(ctx, runtime, userID, orgID, func(tx pgx.Tx) error {
					ids, err := queryStringColumn(ctx, tx, "SELECT id::text FROM organisations")
					if err != nil {
						return err
					}
					if !sameStrings(ids, []string{orgID}) {
						return fmt.Errorf("org context leaked: got %v, want [%s]", ids, orgID)
					}
					return nil
				})
				if err != nil {
					errCh <- err
					continue
				}
				err = WithOrganisationContext(ctx, runtime, userID, otherOrg, func(tx pgx.Tx) error {
					ids, err := queryStringColumn(ctx, tx, "SELECT id::text FROM organisations")
					if err != nil {
						return err
					}
					if len(ids) != 0 {
						return fmt.Errorf("cross-tenant org context leaked: got %v, want none", ids)
					}
					return nil
				})
				if err != nil {
					errCh <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent context error: %v", err)
	}
}

func TestRuntimeHTTPFlowIntegration(t *testing.T) {
	admin, runtime, ctx := MigratedTestRuntimePool(t)
	sender := &captureSender{}
	authSvc, authCfg := newAuthTestService(t, runtime, sender)
	orgSvc := newOrganisationTestService(t, runtime)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	handler := httpserver.New(config.Config{HTTPAddr: ":0"}, logger, httpserver.Dependencies{
		Auth:          authSvc,
		Organisations: orgSvc,
		AuthConfig:    authCfg,
	}).Handler()

	const password = "correct horse battery staple"
	serve := func(method, target, body string, cookies []*http.Cookie, headers map[string]string) *httptest.ResponseRecorder {
		var req *http.Request
		if body == "" {
			req = httptest.NewRequest(method, target, nil)
		} else {
			req = httptest.NewRequest(method, target, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	login := func(email, displayName string) (userID string, session, csrf *http.Cookie) {
		before := sender.count()
		rec := serve(http.MethodPost, "/api/v1/auth/register", fmt.Sprintf(
			`{"email":%q,"display_name":%q,"password":%q}`, email, displayName, password), nil, nil)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("register(%s) status = %d, body = %s", email, rec.Code, rec.Body.String())
		}
		if sender.count() != before+1 {
			t.Fatalf("register(%s) sent %d verification messages, want 1", email, sender.count()-before)
		}
		verification := sender.last(t)
		rec = serve(http.MethodPost, "/api/v1/auth/verify-email", fmt.Sprintf(`{"token":%q}`, verification.Token), nil, nil)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("verify(%s) status = %d, body = %s", email, rec.Code, rec.Body.String())
		}
		rec = serve(http.MethodPost, "/api/v1/auth/login", fmt.Sprintf(
			`{"email":%q,"password":%q}`, email, password), nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("login(%s) status = %d, body = %s", email, rec.Code, rec.Body.String())
		}
		var loginBody struct {
			User struct {
				ID string `json:"id"`
			} `json:"user"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &loginBody); err != nil {
			t.Fatalf("decode login response: %v", err)
		}
		cookies := rec.Result().Cookies()
		session = findCookie(cookies, authCfg.CookieName)
		csrf = findCookie(cookies, authCfg.CSRFCookieName())
		if session == nil || csrf == nil || loginBody.User.ID == "" {
			t.Fatalf("login(%s) missing session/csrf/user id: cookies=%v body=%s", email, cookies, rec.Body.String())
		}
		return loginBody.User.ID, session, csrf
	}

	adaID, adaSession, adaCSRF := login("runtime-ada@example.com", "Ada Lovelace")
	graceID, graceSession, graceCSRF := login("runtime-grace@example.com", "Grace Hopper")
	adaSessionCookies := []*http.Cookie{adaSession}
	adaCookies := []*http.Cookie{adaSession, adaCSRF}
	graceCookies := []*http.Cookie{graceSession, graceCSRF}
	graceSessionCookies := []*http.Cookie{graceSession}

	rec := serve(http.MethodPost, "/api/v1/organisations", `{"name":"Acme","slug":"runtime-acme"}`, adaSessionCookies, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("create without CSRF status = %d, want 403", rec.Code)
	}
	if count := CountRows(t, ctx, admin, "SELECT count(*) FROM organisations"); count != 0 {
		t.Fatalf("organisations after CSRF rejection = %d, want 0", count)
	}
	rec = serve(http.MethodPost, "/api/v1/organisations", `{"name":"Acme","slug":"runtime-acme"}`, adaCookies, map[string]string{"X-CSRF-Token": adaCSRF.Value})
	if rec.Code != http.StatusCreated {
		t.Fatalf("ada create status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var adaCreated struct {
		Organisation struct {
			ID string `json:"id"`
		} `json:"organisation"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &adaCreated); err != nil || adaCreated.Organisation.ID == "" {
		t.Fatalf("decode ada create response: %v body=%s", err, rec.Body.String())
	}
	rec = serve(http.MethodPost, "/api/v1/organisations", `{"name":"Globex","slug":"runtime-globex"}`, graceCookies, map[string]string{"X-CSRF-Token": graceCSRF.Value})
	if rec.Code != http.StatusCreated {
		t.Fatalf("grace create status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var graceCreated struct {
		Organisation struct {
			ID string `json:"id"`
		} `json:"organisation"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &graceCreated); err != nil || graceCreated.Organisation.ID == "" {
		t.Fatalf("decode grace create response: %v body=%s", err, rec.Body.String())
	}
	if adaCreated.Organisation.ID == graceCreated.Organisation.ID {
		t.Fatal("two users received the same organisation id")
	}

	rec = serve(http.MethodGet, "/api/v1/organisations", "", adaSessionCookies, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), adaCreated.Organisation.ID) || strings.Contains(rec.Body.String(), graceCreated.Organisation.ID) {
		t.Errorf("ada list = %d %s, want only ada organisation", rec.Code, rec.Body.String())
	}
	rec = serve(http.MethodGet, "/api/v1/organisations", "", adaSessionCookies, map[string]string{
		"X-User-ID":         graceID,
		"X-Organisation-ID": graceCreated.Organisation.ID,
		"X-Session-ID":      graceSession.Value,
	})
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), graceCreated.Organisation.ID) || !strings.Contains(rec.Body.String(), adaCreated.Organisation.ID) {
		t.Errorf("spoofed-header ada list = %d %s, want only ada organisation", rec.Code, rec.Body.String())
	}
	rec = serve(http.MethodGet, "/api/v1/organisations", "", graceSessionCookies, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), graceCreated.Organisation.ID) || strings.Contains(rec.Body.String(), adaCreated.Organisation.ID) {
		t.Errorf("grace list = %d %s, want only grace organisation", rec.Code, rec.Body.String())
	}

	rec = serve(http.MethodGet, "/api/v1/organisations/current", "", adaSessionCookies, map[string]string{"X-Organisation-ID": adaCreated.Organisation.ID})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), adaCreated.Organisation.ID) {
		t.Errorf("ada current own org = %d %s", rec.Code, rec.Body.String())
	}
	rec = serve(http.MethodGet, "/api/v1/organisations/current", "", adaSessionCookies, map[string]string{
		"X-Organisation-ID": graceCreated.Organisation.ID,
		"X-User-ID":         graceID,
	})
	if rec.Code != http.StatusForbidden {
		t.Errorf("ada current grace org with spoofed user = %d, want 403", rec.Code)
	}
	rec = serve(http.MethodGet, "/api/v1/organisations/current", "", graceSessionCookies, map[string]string{"X-Organisation-ID": adaCreated.Organisation.ID})
	if rec.Code != http.StatusForbidden {
		t.Errorf("grace current ada org = %d, want 403", rec.Code)
	}

	rec = serve(http.MethodPost, "/api/v1/auth/logout", "", adaCookies, nil)
	if rec.Code != http.StatusForbidden {
		t.Errorf("logout without CSRF = %d, want 403", rec.Code)
	}
	rec = serve(http.MethodPost, "/api/v1/auth/logout", "", adaCookies, map[string]string{"X-CSRF-Token": adaCSRF.Value})
	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout status = %d, body = %s", rec.Code, rec.Body.String())
	}
	rec = serve(http.MethodGet, "/api/v1/auth/me", "", adaSessionCookies, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("/me after logout = %d, want 401", rec.Code)
	}
	for _, secret := range []string{password, adaSession.Value, adaCSRF.Value, graceSession.Value, graceCSRF.Value} {
		if strings.Contains(logBuf.String(), secret) {
			t.Errorf("logs contain secret material")
		}
	}
	_ = adaID
}

func TestRuntimeAuthServiceIntegration(t *testing.T) {
	admin, runtime, ctx := MigratedTestRuntimePool(t)
	sender := &captureSender{}
	svc, _ := newAuthTestService(t, runtime, sender)

	if err := svc.Register(ctx, auth.RegisterInput{
		Email:       "runtime-auth@example.com",
		DisplayName: "Runtime Auth",
		Password:    "correct horse battery staple",
	}); err != nil {
		t.Fatalf("Register() error = %v", err)
	}
	first := sender.last(t)
	if err := svc.IssueEmailVerificationToken(ctx, mustUserIDByEmail(t, ctx, admin, "runtime-auth@example.com")); err != nil {
		t.Fatalf("IssueEmailVerificationToken() error = %v", err)
	}
	if sender.count() != 2 {
		t.Fatalf("verification messages = %d, want 2", sender.count())
	}
	second := sender.last(t)
	if second.Token == first.Token {
		t.Fatal("IssueEmailVerificationToken did not rotate the token")
	}
	if err := svc.VerifyEmail(ctx, first.Token); !errors.Is(err, auth.ErrInvalidVerificationToken) {
		t.Errorf("VerifyEmail(old token) error = %v, want ErrInvalidVerificationToken", err)
	}
	if err := svc.VerifyEmail(ctx, second.Token); err != nil {
		t.Fatalf("VerifyEmail(second token) error = %v", err)
	}
	login, err := svc.Login(ctx, "runtime-auth@example.com", "correct horse battery staple")
	if err != nil {
		t.Fatalf("Login() error = %v", err)
	}
	principal, err := svc.Authenticate(ctx, login.SessionToken)
	if err != nil {
		t.Fatalf("Authenticate() error = %v", err)
	}
	if err := svc.ValidateCSRF(ctx, principal.SessionID, login.CSRFToken, login.CSRFToken); err != nil {
		t.Fatalf("ValidateCSRF() error = %v", err)
	}
	revoked, err := svc.RevokeAllSessions(ctx, principal.User.ID)
	if err != nil || revoked != 1 {
		t.Fatalf("RevokeAllSessions() = (%d, %v), want (1, nil)", revoked, err)
	}
	if _, err := svc.Authenticate(ctx, login.SessionToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Errorf("Authenticate() after revoke error = %v, want ErrUnauthenticated", err)
	}
}

func mustUserIDByEmail(t *testing.T, ctx context.Context, pool *pgxpool.Pool, email string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(ctx, "SELECT id::text FROM users WHERE lower(email) = lower($1)", email).Scan(&id); err != nil {
		t.Fatalf("lookup user %q: %v", email, err)
	}
	return id
}
