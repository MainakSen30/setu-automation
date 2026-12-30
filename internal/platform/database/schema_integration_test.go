//go:build integration

package database

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var testMigrationsPath = filepath.Join("..", "..", "..", "migrations")

// migratedTestPool resets the test schema, applies every migration and returns
// a pool against the migrated schema. Cleanup runs in reverse order: the pool
// is closed and then the test schema is removed.
func migratedTestPool(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()

	rawURL := testDatabaseURL(t)
	if err := resetTestSchema(rawURL); err != nil {
		t.Fatalf("reset test schema: %v", err)
	}
	t.Cleanup(func() {
		if err := resetTestSchema(rawURL); err != nil {
			t.Errorf("clean up test schema: %v", err)
		}
	})

	m, err := NewMigrator(testConfig(rawURL), testMigrationsPath)
	if err != nil {
		t.Fatalf("NewMigrator() error = %v", err)
	}
	if err := m.Up(); err != nil {
		closeMigrator(t, m)
		t.Fatalf("Up() error = %v", err)
	}
	assertMigrationVersion(t, m, 7, false)
	closeMigrator(t, m)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)

	pool, err := New(ctx, testConfig(rawURL))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(pool.Close)
	return pool, ctx
}

// migratedTestRuntimePool prepares a freshly migrated schema with the
// migration role and returns both the migration/admin pool and a pool using
// the restricted runtime role. Runtime tests seed data through the admin pool
// and exercise policies and application code through the runtime pool.
func migratedTestRuntimePool(t *testing.T) (*pgxpool.Pool, *pgxpool.Pool, context.Context) {
	t.Helper()

	runtimeURL := testRuntimeDatabaseURL(t)
	admin, ctx := migratedTestPool(t)

	runtimePool, err := New(ctx, testConfig(runtimeURL))
	if err != nil {
		t.Fatalf("New(runtime) error = %v", err)
	}
	t.Cleanup(runtimePool.Close)
	return admin, runtimePool, ctx
}

func requirePgError(t *testing.T, err error, code, constraint string) *pgconn.PgError {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want PostgreSQL error code %s", code)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("error = %v, want *pgconn.PgError with code %s", err, code)
	}
	if pgErr.Code != code {
		t.Fatalf("SQLSTATE = %s, want %s (%v)", pgErr.Code, code, err)
	}
	if constraint != "" && pgErr.ConstraintName != constraint {
		t.Fatalf("constraint = %q, want %q (%v)", pgErr.ConstraintName, constraint, err)
	}
	return pgErr
}

func execExpectPgError(t *testing.T, ctx context.Context, pool *pgxpool.Pool, code, constraint, sql string, args ...any) {
	t.Helper()
	_, err := pool.Exec(ctx, sql, args...)
	requirePgError(t, err, code, constraint)
}

func insertUser(t *testing.T, ctx context.Context, pool *pgxpool.Pool, email, displayName string) string {
	t.Helper()
	var id string
	err := pool.QueryRow(ctx,
		"INSERT INTO users (email, display_name) VALUES ($1, $2) RETURNING id::text",
		email, displayName,
	).Scan(&id)
	if err != nil {
		t.Fatalf("insert user %q: %v", email, err)
	}
	return id
}

func insertMembership(t *testing.T, ctx context.Context, pool *pgxpool.Pool, orgID, userID, role, status string) string {
	t.Helper()
	var id string
	err := pool.QueryRow(ctx, `
		INSERT INTO organisation_memberships (organisation_id, user_id, role, status)
		VALUES ($1, $2, $3, $4)
		RETURNING id::text
	`, orgID, userID, role, status).Scan(&id)
	if err != nil {
		t.Fatalf("insert membership role=%q status=%q: %v", role, status, err)
	}
	return id
}

func createOrgWithOwner(t *testing.T, ctx context.Context, pool *pgxpool.Pool, name, slug, ownerID string) (string, string) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin organisation transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var orgID, membershipID string
	if err := tx.QueryRow(ctx,
		"INSERT INTO organisations (name, slug) VALUES ($1, $2) RETURNING id::text",
		name, slug,
	).Scan(&orgID); err != nil {
		t.Fatalf("insert organisation %q: %v", slug, err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO organisation_memberships (organisation_id, user_id, role, status)
		VALUES ($1, $2, 'owner', 'active')
		RETURNING id::text
	`, orgID, ownerID).Scan(&membershipID); err != nil {
		t.Fatalf("insert owner membership for %q: %v", slug, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit organisation %q: %v", slug, err)
	}
	return orgID, membershipID
}

func countRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		t.Fatalf("count query failed: %v", err)
	}
	return n
}

func TestMigrations000002And000003SchemaIntegration(t *testing.T) {
	rawURL := testDatabaseURL(t)
	if err := resetTestSchema(rawURL); err != nil {
		t.Fatalf("reset test schema: %v", err)
	}
	t.Cleanup(func() {
		if err := resetTestSchema(rawURL); err != nil {
			t.Errorf("clean up test schema: %v", err)
		}
	})

	m, err := NewMigrator(testConfig(rawURL), testMigrationsPath)
	if err != nil {
		t.Fatalf("NewMigrator() error = %v", err)
	}
	defer closeMigrator(t, m)

	if err := m.Up(); err != nil {
		t.Fatalf("Up() error = %v", err)
	}
	assertMigrationVersion(t, m, 7, false)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool, err := New(ctx, testConfig(rawURL))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer pool.Close()

	assert000002Schema(t, ctx, pool)
	assert000003Schema(t, ctx, pool)
	assert000004Schema(t, ctx, pool)
	assert000007Schema(t, ctx, pool)

	// Rolling back 000007 restores the 000006 definitions in place.
	if err := m.Steps(-1); err != nil {
		t.Fatalf("Steps(-1) to 000006 error = %v", err)
	}
	assertMigrationVersion(t, m, 6, false)
	assert000005Schema(t, ctx, pool)

	// Rolling back 000006 restores the 000005 function definitions in place
	// without removing organisation_invitations or any 000005 objects.
	if err := m.Steps(-1); err != nil {
		t.Fatalf("Steps(-1) to 000005 error = %v", err)
	}
	assertMigrationVersion(t, m, 5, false)
	assert000005Schema(t, ctx, pool)

	// Rolling back 000005 must remove invitations/functions and leave 000004 intact.
	if err := m.Steps(-1); err != nil {
		t.Fatalf("Steps(-1) to 000004 error = %v", err)
	}
	assertMigrationVersion(t, m, 4, false)
	assert000005ObjectsAbsent(t, ctx, pool)
	assert000002Schema(t, ctx, pool)
	assert000003Schema(t, ctx, pool)
	assert000004Schema(t, ctx, pool)

	// Rolling back 000004 must leave 000002/000003 intact and remove only the
	// tenant isolation objects.
	if err := m.Steps(-1); err != nil {
		t.Fatalf("Steps(-1) to 000003 error = %v", err)
	}
	assertMigrationVersion(t, m, 3, false)
	assert000004ObjectsAbsent(t, ctx, pool)
	assertRestoredOwnerTriggerFunction(t, ctx, pool)
	assert000002Schema(t, ctx, pool)
	assert000003Schema(t, ctx, pool)

	// Rolling back 000003 must leave 000002 intact and remove only the
	// authentication objects.
	if err := m.Steps(-1); err != nil {
		t.Fatalf("Steps(-1) to 000002 error = %v", err)
	}
	assertMigrationVersion(t, m, 2, false)
	assert000003ObjectsAbsent(t, ctx, pool)
	assert000002Schema(t, ctx, pool)

	// Rolling back 000002 must leave the baseline version in place and remove
	// only the objects introduced by 000002.
	if err := m.Steps(-1); err != nil {
		t.Fatalf("Steps(-1) to 000001 error = %v", err)
	}
	assertMigrationVersion(t, m, 1, false)
	assert000002ObjectsAbsent(t, ctx, pool)
	assert000003ObjectsAbsent(t, ctx, pool)
	var version int
	var dirty bool
	if err := pool.QueryRow(ctx, "SELECT version, dirty FROM schema_migrations").Scan(&version, &dirty); err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	if version != 1 || dirty {
		t.Errorf("schema_migrations = (%d, %v), want (1, false)", version, dirty)
	}

	// Reapplying 000002 through 000006 on top of the baseline must succeed
	// and restore all schema objects.
	if err := m.Up(); err != nil {
		t.Fatalf("second Up() error = %v", err)
	}
	assertMigrationVersion(t, m, 7, false)
	assert000002Schema(t, ctx, pool)
	assert000003Schema(t, ctx, pool)
	assert000004Schema(t, ctx, pool)
	assert000005Schema(t, ctx, pool)

	// Full rollback to no version and reapply from scratch also succeeds.
	if err := m.Steps(-7); err != nil {
		t.Fatalf("Steps(-7) error = %v", err)
	}
	if v, dirty, err := m.Version(); !errors.Is(err, migrate.ErrNilVersion) {
		t.Errorf("Version() after full down = (%d, %v, %v), want migrate.ErrNilVersion", v, dirty, err)
	}
	assert000002ObjectsAbsent(t, ctx, pool)
	assert000003ObjectsAbsent(t, ctx, pool)
	assert000004ObjectsAbsent(t, ctx, pool)
	assert000005ObjectsAbsent(t, ctx, pool)

	if err := m.Up(); err != nil {
		t.Fatalf("third Up() error = %v", err)
	}
	assertMigrationVersion(t, m, 7, false)
	assert000002Schema(t, ctx, pool)
	assert000003Schema(t, ctx, pool)
	assert000004Schema(t, ctx, pool)
	assert000005Schema(t, ctx, pool)
}

func TestMigration000003SchemaIntegration(t *testing.T) {
	rawURL := testDatabaseURL(t)
	if err := resetTestSchema(rawURL); err != nil {
		t.Fatalf("reset test schema: %v", err)
	}
	t.Cleanup(func() {
		if err := resetTestSchema(rawURL); err != nil {
			t.Errorf("clean up test schema: %v", err)
		}
	})

	m, err := NewMigrator(testConfig(rawURL), testMigrationsPath)
	if err != nil {
		t.Fatalf("NewMigrator() error = %v", err)
	}
	defer closeMigrator(t, m)
	if err := m.Up(); err != nil {
		t.Fatalf("Up() error = %v", err)
	}
	assertMigrationVersion(t, m, 7, false)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool, err := New(ctx, testConfig(rawURL))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer pool.Close()
	assert000003Schema(t, ctx, pool)
	assert000004Schema(t, ctx, pool)
	assert000007Schema(t, ctx, pool)

	if err := m.Steps(-4); err != nil {
		t.Fatalf("Steps(-4) to 000003 error = %v", err)
	}
	assertMigrationVersion(t, m, 3, false)
	assert000005ObjectsAbsent(t, ctx, pool)
	assert000004ObjectsAbsent(t, ctx, pool)
	assertRestoredOwnerTriggerFunction(t, ctx, pool)
	assert000003Schema(t, ctx, pool)

	if err := m.Steps(-1); err != nil {
		t.Fatalf("second Steps(-1) error = %v", err)
	}
	assertMigrationVersion(t, m, 2, false)
	assert000003ObjectsAbsent(t, ctx, pool)
	var usersExists bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('public.users') IS NOT NULL").Scan(&usersExists); err != nil {
		t.Fatalf("check users after rolling back 000003: %v", err)
	}
	if !usersExists {
		t.Error("rolling back 000003 removed 000002 table public.users")
	}

	if err := m.Up(); err != nil {
		t.Fatalf("reapply Up() error = %v", err)
	}
	assertMigrationVersion(t, m, 7, false)
	assert000003Schema(t, ctx, pool)
	assert000004Schema(t, ctx, pool)
	assert000007Schema(t, ctx, pool)
}

func assert000002Schema(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()

	requiredColumns := map[string][]string{
		"users": {
			"id", "email", "display_name", "password_hash", "status",
			"email_verified_at", "created_at", "updated_at",
		},
		"organisations": {
			"id", "name", "slug", "status", "created_at", "updated_at",
		},
		"organisation_memberships": {
			"id", "organisation_id", "user_id", "role", "status", "created_at", "updated_at",
		},
	}
	for table, want := range requiredColumns {
		var exists bool
		if err := pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", "public."+table).Scan(&exists); err != nil {
			t.Fatalf("check table %s: %v", table, err)
		}
		if !exists {
			t.Errorf("table public.%s is missing", table)
			continue
		}
		rows, err := pool.Query(ctx, `
			SELECT column_name
			FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = $1
		`, table)
		if err != nil {
			t.Fatalf("query columns for %s: %v", table, err)
		}
		got := map[string]bool{}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				t.Fatalf("scan column for %s: %v", table, err)
			}
			got[name] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatalf("iterate columns for %s: %v", table, err)
		}
		rows.Close()
		for _, col := range want {
			if !got[col] {
				t.Errorf("column %s.%s is missing", table, col)
			}
		}
	}

	requiredConstraints := map[string]string{
		"users_pkey":                    "p",
		"organisations_pkey":            "p",
		"organisation_memberships_pkey": "p",
		"organisations_slug_key":        "u",
		"organisation_memberships_organisation_id_user_id_key": "u",
		"organisation_memberships_organisation_id_id_key":      "u",
		"organisation_memberships_organisation_id_fkey":        "f",
		"organisation_memberships_user_id_fkey":                "f",
		"users_email_check":                                    "c",
		"users_display_name_check":                             "c",
		"users_password_hash_check":                            "c",
		"users_status_check":                                   "c",
		"users_email_verified_at_check":                        "c",
		"users_pending_verification_check":                     "c",
		"users_timestamps_check":                               "c",
		"organisations_name_check":                             "c",
		"organisations_slug_format_check":                      "c",
		"organisations_status_check":                           "c",
		"organisations_timestamps_check":                       "c",
		"organisation_memberships_role_check":                  "c",
		"organisation_memberships_status_check":                "c",
		"organisation_memberships_timestamps_check":            "c",
	}
	rows, err := pool.Query(ctx, `
		SELECT c.conname, c.contype::text, COALESCE(c.confdeltype::text, ''),
		       COALESCE(c.confrelid::regclass::text, '')
		FROM pg_constraint c
		JOIN pg_namespace n ON n.oid = c.connamespace
		WHERE n.nspname = 'public'
	`)
	if err != nil {
		t.Fatalf("query constraints: %v", err)
	}
	type constraintInfo struct {
		kind     string
		delType  string
		refTable string
	}
	constraints := map[string]constraintInfo{}
	for rows.Next() {
		var name string
		var info constraintInfo
		if err := rows.Scan(&name, &info.kind, &info.delType, &info.refTable); err != nil {
			rows.Close()
			t.Fatalf("scan constraint: %v", err)
		}
		constraints[name] = info
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate constraints: %v", err)
	}
	rows.Close()
	for name, kind := range requiredConstraints {
		info, ok := constraints[name]
		if !ok {
			t.Errorf("constraint %s is missing", name)
			continue
		}
		if info.kind != kind {
			t.Errorf("constraint %s type = %q, want %q", name, info.kind, kind)
		}
	}
	wantFKs := map[string]struct {
		ref string
		del string
	}{
		"organisation_memberships_organisation_id_fkey": {ref: "organisations", del: "r"},
		"organisation_memberships_user_id_fkey":         {ref: "users", del: "r"},
	}
	for name, want := range wantFKs {
		info, ok := constraints[name]
		if !ok {
			continue
		}
		if info.refTable != want.ref {
			t.Errorf("foreign key %s references %q, want %q", name, info.refTable, want.ref)
		}
		if info.delType != want.del {
			t.Errorf("foreign key %s delete action = %q, want %q (RESTRICT)", name, info.delType, want.del)
		}
	}

	requiredIndexes := map[string]struct {
		unique   bool
		contains []string
	}{
		"users_email_lower_key": {
			unique:   true,
			contains: []string{"lower(email)"},
		},
		"organisations_slug_key": {
			unique:   true,
			contains: []string{"(slug)"},
		},
		"organisation_memberships_organisation_id_user_id_key": {
			unique:   true,
			contains: []string{"(organisation_id, user_id)"},
		},
		"organisation_memberships_organisation_id_id_key": {
			unique:   true,
			contains: []string{"(organisation_id, id)"},
		},
		"organisation_memberships_user_id_idx": {
			contains: []string{"(user_id)"},
		},
		"organisation_memberships_active_owners_idx": {
			contains: []string{"(organisation_id)", "WHERE", "owner", "active"},
		},
	}
	rows, err = pool.Query(ctx, `
		SELECT indexname, indexdef
		FROM pg_indexes
		WHERE schemaname = 'public'
		  AND tablename IN ('users', 'organisations', 'organisation_memberships')
	`)
	if err != nil {
		t.Fatalf("query indexes: %v", err)
	}
	indexes := map[string]string{}
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			rows.Close()
			t.Fatalf("scan index: %v", err)
		}
		indexes[name] = def
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate indexes: %v", err)
	}
	rows.Close()
	for name, want := range requiredIndexes {
		def, ok := indexes[name]
		if !ok {
			t.Errorf("index %s is missing", name)
			continue
		}
		if want.unique && !strings.HasPrefix(def, "CREATE UNIQUE INDEX") {
			t.Errorf("index %s definition = %q, want unique index", name, def)
		}
		for _, sub := range want.contains {
			if !strings.Contains(def, sub) {
				t.Errorf("index %s definition = %q, want substring %q", name, def, sub)
			}
		}
	}

	var funcExists bool
	if err := pool.QueryRow(ctx,
		"SELECT to_regprocedure('setu_assert_organisation_has_active_owner()') IS NOT NULL",
	).Scan(&funcExists); err != nil {
		t.Fatalf("check trigger function: %v", err)
	}
	if !funcExists {
		t.Error("function setu_assert_organisation_has_active_owner() is missing")
	}

	rows, err = pool.Query(ctx, `
		SELECT tg.tgname, c.relname, tg.tgdeferrable, tg.tginitdeferred, tg.tgenabled::text
		FROM pg_trigger tg
		JOIN pg_class c ON c.oid = tg.tgrelid
		WHERE NOT tg.tgisinternal
		  AND c.relname IN ('organisations', 'organisation_memberships')
	`)
	if err != nil {
		t.Fatalf("query triggers: %v", err)
	}
	type triggerInfo struct {
		table        string
		deferrable   bool
		initDeferred bool
		enabled      string
	}
	triggers := map[string]triggerInfo{}
	for rows.Next() {
		var name string
		var info triggerInfo
		if err := rows.Scan(&name, &info.table, &info.deferrable, &info.initDeferred, &info.enabled); err != nil {
			rows.Close()
			t.Fatalf("scan trigger: %v", err)
		}
		triggers[name] = info
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate triggers: %v", err)
	}
	rows.Close()
	wantTriggers := map[string]string{
		"organisations_require_active_owner":            "organisations",
		"organisation_memberships_require_active_owner": "organisation_memberships",
	}
	for name, table := range wantTriggers {
		info, ok := triggers[name]
		if !ok {
			t.Errorf("trigger %s is missing", name)
			continue
		}
		if info.table != table {
			t.Errorf("trigger %s table = %q, want %q", name, info.table, table)
		}
		if !info.deferrable || !info.initDeferred {
			t.Errorf("trigger %s = deferrable:%v initDeferred:%v, want constraint trigger deferred initially", name, info.deferrable, info.initDeferred)
		}
		if info.enabled != "O" {
			t.Errorf("trigger %s enabled = %q, want origin (O)", name, info.enabled)
		}
	}
}

func assert000002ObjectsAbsent(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	objects := []string{
		"public.users",
		"public.organisations",
		"public.organisation_memberships",
		"public.organisation_memberships_user_id_idx",
		"public.organisation_memberships_active_owners_idx",
		"public.users_email_lower_key",
		"public.organisations_slug_key",
	}
	for _, object := range objects {
		var exists bool
		if err := pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", object).Scan(&exists); err != nil {
			t.Fatalf("check %s: %v", object, err)
		}
		if exists {
			t.Errorf("%s still exists after rolling back 000002", object)
		}
	}
	var funcExists bool
	if err := pool.QueryRow(ctx,
		"SELECT to_regprocedure('setu_assert_organisation_has_active_owner()') IS NOT NULL",
	).Scan(&funcExists); err != nil {
		t.Fatalf("check trigger function: %v", err)
	}
	if funcExists {
		t.Error("function setu_assert_organisation_has_active_owner() still exists after rolling back 000002")
	}
	var triggerCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM pg_trigger tg
		JOIN pg_class c ON c.oid = tg.tgrelid
		WHERE NOT tg.tgisinternal
		  AND tg.tgname IN ('organisations_require_active_owner', 'organisation_memberships_require_active_owner')
	`).Scan(&triggerCount); err != nil {
		t.Fatalf("count leftover triggers: %v", err)
	}
	if triggerCount != 0 {
		t.Errorf("leftover owner triggers after rollback = %d, want 0", triggerCount)
	}
	var baseExists bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('public.schema_migrations') IS NOT NULL").Scan(&baseExists); err != nil {
		t.Fatalf("check schema_migrations: %v", err)
	}
	if !baseExists {
		t.Error("schema_migrations table is missing after rolling back 000002")
	}
}

func assert000003Schema(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()

	requiredColumns := map[string][]string{
		"user_sessions": {
			"id", "user_id", "token_hash", "csrf_token_hash",
			"created_at", "expires_at", "last_used_at", "revoked_at",
		},
		"email_verification_tokens": {
			"id", "user_id", "token_hash", "created_at", "expires_at", "consumed_at",
		},
	}
	for table, want := range requiredColumns {
		var exists bool
		if err := pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", "public."+table).Scan(&exists); err != nil {
			t.Fatalf("check table %s: %v", table, err)
		}
		if !exists {
			t.Errorf("table public.%s is missing", table)
			continue
		}
		rows, err := pool.Query(ctx, `
			SELECT column_name
			FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = $1
		`, table)
		if err != nil {
			t.Fatalf("query columns for %s: %v", table, err)
		}
		got := map[string]bool{}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				t.Fatalf("scan column for %s: %v", table, err)
			}
			got[name] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatalf("iterate columns for %s: %v", table, err)
		}
		rows.Close()
		for _, col := range want {
			if !got[col] {
				t.Errorf("column %s.%s is missing", table, col)
			}
		}
	}

	requiredConstraints := map[string]string{
		"user_sessions_pkey":                          "p",
		"user_sessions_token_hash_key":                "u",
		"user_sessions_user_id_fkey":                  "f",
		"user_sessions_token_hash_check":              "c",
		"user_sessions_csrf_token_hash_check":         "c",
		"user_sessions_expiry_check":                  "c",
		"user_sessions_last_used_at_check":            "c",
		"user_sessions_revoked_at_check":              "c",
		"email_verification_tokens_pkey":              "p",
		"email_verification_tokens_token_hash_key":    "u",
		"email_verification_tokens_user_id_fkey":      "f",
		"email_verification_tokens_token_hash_check":  "c",
		"email_verification_tokens_expiry_check":      "c",
		"email_verification_tokens_consumed_at_check": "c",
	}
	rows, err := pool.Query(ctx, `
		SELECT c.conname, c.contype::text, COALESCE(c.confdeltype::text, ''),
		       COALESCE(c.confrelid::regclass::text, '')
		FROM pg_constraint c
		JOIN pg_namespace n ON n.oid = c.connamespace
		WHERE n.nspname = 'public'
		  AND c.conrelid::regclass::text IN ('user_sessions', 'email_verification_tokens')
	`)
	if err != nil {
		t.Fatalf("query auth constraints: %v", err)
	}
	type constraintInfo struct {
		kind     string
		delType  string
		refTable string
	}
	constraints := map[string]constraintInfo{}
	for rows.Next() {
		var name string
		var info constraintInfo
		if err := rows.Scan(&name, &info.kind, &info.delType, &info.refTable); err != nil {
			rows.Close()
			t.Fatalf("scan auth constraint: %v", err)
		}
		constraints[name] = info
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate auth constraints: %v", err)
	}
	rows.Close()
	for name, kind := range requiredConstraints {
		info, ok := constraints[name]
		if !ok {
			t.Errorf("constraint %s is missing", name)
			continue
		}
		if info.kind != kind {
			t.Errorf("constraint %s type = %q, want %q", name, info.kind, kind)
		}
	}
	wantFKs := map[string]string{
		"user_sessions_user_id_fkey":             "users",
		"email_verification_tokens_user_id_fkey": "users",
	}
	for name, wantRef := range wantFKs {
		info, ok := constraints[name]
		if !ok {
			continue
		}
		if info.refTable != wantRef {
			t.Errorf("foreign key %s references %q, want %q", name, info.refTable, wantRef)
		}
		if info.delType != "r" {
			t.Errorf("foreign key %s delete action = %q, want %q (RESTRICT)", name, info.delType, "r")
		}
	}

	requiredIndexes := map[string]struct {
		unique   bool
		contains []string
	}{
		"user_sessions_token_hash_key": {
			unique:   true,
			contains: []string{"(token_hash)"},
		},
		"user_sessions_user_id_active_idx": {
			contains: []string{"(user_id)", "WHERE", "revoked_at IS NULL"},
		},
		"email_verification_tokens_token_hash_key": {
			unique:   true,
			contains: []string{"(token_hash)"},
		},
		"email_verification_tokens_user_id_idx": {
			contains: []string{"(user_id)"},
		},
		"email_verification_tokens_one_unconsumed_per_user_idx": {
			unique:   true,
			contains: []string{"(user_id)", "WHERE", "consumed_at IS NULL"},
		},
	}
	rows, err = pool.Query(ctx, `
		SELECT indexname, indexdef
		FROM pg_indexes
		WHERE schemaname = 'public'
		  AND tablename IN ('user_sessions', 'email_verification_tokens')
	`)
	if err != nil {
		t.Fatalf("query auth indexes: %v", err)
	}
	indexes := map[string]string{}
	for rows.Next() {
		var name, def string
		if err := rows.Scan(&name, &def); err != nil {
			rows.Close()
			t.Fatalf("scan auth index: %v", err)
		}
		indexes[name] = def
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate auth indexes: %v", err)
	}
	rows.Close()
	for name, want := range requiredIndexes {
		def, ok := indexes[name]
		if !ok {
			t.Errorf("index %s is missing", name)
			continue
		}
		if want.unique && !strings.HasPrefix(def, "CREATE UNIQUE INDEX") {
			t.Errorf("index %s definition = %q, want unique index", name, def)
		}
		for _, sub := range want.contains {
			if !strings.Contains(def, sub) {
				t.Errorf("index %s definition = %q, want substring %q", name, def, sub)
			}
		}
	}
}

func assert000003ObjectsAbsent(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	objects := []string{
		"public.user_sessions",
		"public.email_verification_tokens",
		"public.user_sessions_user_id_active_idx",
		"public.email_verification_tokens_user_id_idx",
		"public.email_verification_tokens_one_unconsumed_per_user_idx",
		"public.user_sessions_token_hash_key",
		"public.email_verification_tokens_token_hash_key",
	}
	for _, object := range objects {
		var exists bool
		if err := pool.QueryRow(ctx, "SELECT to_regclass($1) IS NOT NULL", object).Scan(&exists); err != nil {
			t.Fatalf("check %s: %v", object, err)
		}
		if exists {
			t.Errorf("%s still exists after rolling back 000003", object)
		}
	}
}

func TestUserConstraintsIntegration(t *testing.T) {
	pool, ctx := migratedTestPool(t)

	var id, email, displayName, status string
	var passwordHash *string
	var verifiedAt *time.Time
	var createdAt, updatedAt time.Time
	var uuidVersion int
	err := pool.QueryRow(ctx, `
		INSERT INTO users (email, display_name)
		VALUES ($1, $2)
		RETURNING id::text, email, display_name, password_hash, status,
		          email_verified_at, created_at, updated_at, uuid_extract_version(id)
	`, "Alice@Example.com", "Alice").Scan(
		&id, &email, &displayName, &passwordHash, &status,
		&verifiedAt, &createdAt, &updatedAt, &uuidVersion,
	)
	if err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if uuidVersion != 7 {
		t.Errorf("user id UUID version = %d, want 7", uuidVersion)
	}
	if email != "Alice@Example.com" {
		t.Errorf("stored email = %q, want original case preserved", email)
	}
	if displayName != "Alice" {
		t.Errorf("display_name = %q, want Alice", displayName)
	}
	if status != "pending_verification" {
		t.Errorf("default status = %q, want pending_verification", status)
	}
	if passwordHash != nil {
		t.Errorf("password_hash = %q, want nil", *passwordHash)
	}
	if verifiedAt != nil {
		t.Errorf("email_verified_at = %v, want nil", verifiedAt)
	}
	if createdAt.IsZero() || updatedAt.IsZero() {
		t.Errorf("timestamps not set: created_at=%v updated_at=%v", createdAt, updatedAt)
	}

	// Case-insensitive uniqueness: exact and differently-cased duplicates fail.
	execExpectPgError(t, ctx, pool, "23505", "users_email_lower_key",
		"INSERT INTO users (email, display_name) VALUES ($1, $2)", "Alice@Example.com", "Duplicate")
	execExpectPgError(t, ctx, pool, "23505", "users_email_lower_key",
		"INSERT INTO users (email, display_name) VALUES ($1, $2)", "alice@example.com", "Duplicate Lower")
	execExpectPgError(t, ctx, pool, "23505", "users_email_lower_key",
		"INSERT INTO users (email, display_name) VALUES ($1, $2)", "ALICE@EXAMPLE.COM", "Duplicate Upper")
	if got := countRows(t, ctx, pool, "SELECT count(*) FROM users"); got != 1 {
		t.Errorf("user count after duplicate attempts = %d, want 1", got)
	}

	longEmail := strings.Repeat("a", 64) + "@" + strings.Repeat("b", 190) + ".com"
	checkCases := []struct {
		name       string
		sql        string
		args       []any
		constraint string
	}{
		{
			name:       "email with surrounding whitespace",
			sql:        "INSERT INTO users (email, display_name) VALUES ($1, $2)",
			args:       []any{" bob@example.com ", "Bob"},
			constraint: "users_email_check",
		},
		{
			name:       "email missing at sign",
			sql:        "INSERT INTO users (email, display_name) VALUES ($1, $2)",
			args:       []any{"not-an-email", "Bob"},
			constraint: "users_email_check",
		},
		{
			name:       "email with two at signs",
			sql:        "INSERT INTO users (email, display_name) VALUES ($1, $2)",
			args:       []any{"a@b@c.example", "Bob"},
			constraint: "users_email_check",
		},
		{
			name:       "email longer than 254 characters",
			sql:        "INSERT INTO users (email, display_name) VALUES ($1, $2)",
			args:       []any{longEmail, "Bob"},
			constraint: "users_email_check",
		},
		{
			name:       "blank display name",
			sql:        "INSERT INTO users (email, display_name) VALUES ($1, $2)",
			args:       []any{"bob@example.com", "   "},
			constraint: "users_display_name_check",
		},
		{
			name:       "empty password hash",
			sql:        "INSERT INTO users (email, display_name, password_hash) VALUES ($1, $2, $3)",
			args:       []any{"bob@example.com", "Bob", ""},
			constraint: "users_password_hash_check",
		},
		{
			name:       "invalid status",
			sql:        "INSERT INTO users (email, display_name, status) VALUES ($1, $2, $3)",
			args:       []any{"bob@example.com", "Bob", "invited"},
			constraint: "users_status_check",
		},
		{
			name:       "pending verification with verified timestamp",
			sql:        "INSERT INTO users (email, display_name, email_verified_at) VALUES ($1, $2, now())",
			args:       []any{"bob@example.com", "Bob"},
			constraint: "users_pending_verification_check",
		},
		{
			name:       "verified timestamp before created_at",
			sql:        "INSERT INTO users (email, display_name, status, email_verified_at) VALUES ($1, $2, 'active', now() - interval '1 day')",
			args:       []any{"bob@example.com", "Bob"},
			constraint: "users_email_verified_at_check",
		},
		{
			name:       "updated_at before created_at",
			sql:        "INSERT INTO users (email, display_name, updated_at) VALUES ($1, $2, now() - interval '1 day')",
			args:       []any{"bob@example.com", "Bob"},
			constraint: "users_timestamps_check",
		},
	}
	for _, tc := range checkCases {
		t.Run(tc.name, func(t *testing.T) {
			execExpectPgError(t, ctx, pool, "23514", tc.constraint, tc.sql, tc.args...)
		})
	}

	if _, err := pool.Exec(ctx, `
		UPDATE users
		SET status = 'active', email_verified_at = now(), updated_at = now()
		WHERE id = $1
	`, id); err != nil {
		t.Fatalf("activate user: %v", err)
	}
	var activeStatus string
	var activeVerified *time.Time
	if err := pool.QueryRow(ctx, "SELECT status, email_verified_at FROM users WHERE id = $1", id).Scan(&activeStatus, &activeVerified); err != nil {
		t.Fatalf("read activated user: %v", err)
	}
	if activeStatus != "active" || activeVerified == nil {
		t.Errorf("activated user = (status %q, verified %v), want active with timestamp", activeStatus, activeVerified)
	}
}

func TestOrganisationConstraintsIntegration(t *testing.T) {
	pool, ctx := migratedTestPool(t)
	owner := insertUser(t, ctx, pool, "owner@example.com", "Owner")

	orgID, _ := createOrgWithOwner(t, ctx, pool, "Acme Manufacturing", "acme-manufacturing", owner)
	var name, slug, status string
	var uuidVersion int
	if err := pool.QueryRow(ctx, `
		SELECT name, slug, status, uuid_extract_version(id)
		FROM organisations WHERE id = $1
	`, orgID).Scan(&name, &slug, &status, &uuidVersion); err != nil {
		t.Fatalf("read organisation: %v", err)
	}
	if name != "Acme Manufacturing" || slug != "acme-manufacturing" || status != "active" {
		t.Errorf("organisation = (%q, %q, %q), want preserved name/slug and active status", name, slug, status)
	}
	if uuidVersion != 7 {
		t.Errorf("organisation id UUID version = %d, want 7", uuidVersion)
	}

	// Organisation names are not globally unique; slugs are.
	createOrgWithOwner(t, ctx, pool, "Acme Manufacturing", "acme-second", owner)
	if got := countRows(t, ctx, pool, "SELECT count(*) FROM organisations WHERE name = $1", "Acme Manufacturing"); got != 2 {
		t.Errorf("count of organisations named Acme Manufacturing = %d, want 2", got)
	}
	execExpectPgError(t, ctx, pool, "23505", "organisations_slug_key",
		"INSERT INTO organisations (name, slug) VALUES ($1, $2)", "Different Name", "acme-manufacturing")

	invalidSlugs := []string{
		"ab",
		"Uppercase",
		"-leading",
		"trailing-",
		"double--hyphen",
		"under_score",
		"has space",
		strings.Repeat("a", 64),
	}
	for _, badSlug := range invalidSlugs {
		name := fmt.Sprintf("invalid slug %q", badSlug)
		t.Run(name, func(t *testing.T) {
			execExpectPgError(t, ctx, pool, "23514", "organisations_slug_format_check",
				"INSERT INTO organisations (name, slug) VALUES ($1, $2)", "Name", badSlug)
		})
	}

	execExpectPgError(t, ctx, pool, "23514", "organisations_name_check",
		"INSERT INTO organisations (name, slug) VALUES ($1, $2)", "   ", "blank-name")
	execExpectPgError(t, ctx, pool, "23514", "organisations_status_check",
		"INSERT INTO organisations (name, slug, status) VALUES ($1, $2, $3)", "Name", "bad-status", "pending")
	execExpectPgError(t, ctx, pool, "23514", "organisations_timestamps_check",
		"UPDATE organisations SET updated_at = created_at - interval '1 second' WHERE id = $1", orgID)

	// Creating an organisation without an active owner fails at commit.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin orphan organisation tx: %v", err)
	}
	if _, err := tx.Exec(ctx, "INSERT INTO organisations (name, slug) VALUES ($1, $2)", "Orphan Org", "orphan-org"); err != nil {
		t.Fatalf("insert orphan organisation: %v", err)
	}
	err = tx.Commit(ctx)
	pgErr := requirePgError(t, err, "23514", "")
	if !strings.Contains(pgErr.Message, "must have at least one active owner") {
		t.Errorf("error message = %q, want active owner explanation", pgErr.Message)
	}
	if got := countRows(t, ctx, pool, "SELECT count(*) FROM organisations WHERE slug = $1", "orphan-org"); got != 0 {
		t.Errorf("orphan organisation rows = %d, want 0", got)
	}
}

func TestMembershipConstraintsIntegration(t *testing.T) {
	pool, ctx := migratedTestPool(t)
	u1 := insertUser(t, ctx, pool, "one@example.com", "One")
	u2 := insertUser(t, ctx, pool, "two@example.com", "Two")
	u3 := insertUser(t, ctx, pool, "three@example.com", "Three")

	orgA, ownerA := createOrgWithOwner(t, ctx, pool, "Org A", "org-a", u1)
	orgB, ownerB := createOrgWithOwner(t, ctx, pool, "Org B", "org-b", u2)
	adminInA := insertMembership(t, ctx, pool, orgA, u2, "admin", "active")
	insertMembership(t, ctx, pool, orgB, u1, "member", "active")

	var uuidVersion int
	if err := pool.QueryRow(ctx, "SELECT uuid_extract_version(id) FROM organisation_memberships WHERE id = $1", adminInA).Scan(&uuidVersion); err != nil {
		t.Fatalf("read membership UUID version: %v", err)
	}
	if uuidVersion != 7 {
		t.Errorf("membership id UUID version = %d, want 7", uuidVersion)
	}

	// Duplicate membership, including with a different role/status, is rejected.
	execExpectPgError(t, ctx, pool, "23505", "organisation_memberships_organisation_id_user_id_key",
		"INSERT INTO organisation_memberships (organisation_id, user_id, role, status) VALUES ($1, $2, 'member', 'active')", orgA, u2)

	// Non-existent user/organisation references are rejected with FK violations.
	missingUUID := "00000000-0000-7000-8000-000000000001"
	execExpectPgError(t, ctx, pool, "23503", "organisation_memberships_user_id_fkey",
		"INSERT INTO organisation_memberships (organisation_id, user_id, role, status) VALUES ($1, $2, 'member', 'active')", orgA, missingUUID)
	execExpectPgError(t, ctx, pool, "23503", "organisation_memberships_organisation_id_fkey",
		"INSERT INTO organisation_memberships (organisation_id, user_id, role, status) VALUES ($1, $2, 'member', 'active')", missingUUID, u3)

	for _, badRole := range []string{"superadmin", "OWNER", ""} {
		t.Run("invalid role "+badRole, func(t *testing.T) {
			execExpectPgError(t, ctx, pool, "23514", "organisation_memberships_role_check",
				"INSERT INTO organisation_memberships (organisation_id, user_id, role, status) VALUES ($1, $2, $3, 'active')", orgA, u3, badRole)
		})
	}
	for _, badStatus := range []string{"pending", "deleted", "ACTIVE", ""} {
		t.Run("invalid membership status "+badStatus, func(t *testing.T) {
			execExpectPgError(t, ctx, pool, "23514", "organisation_memberships_status_check",
				"INSERT INTO organisation_memberships (organisation_id, user_id, role, status) VALUES ($1, $2, 'member', $3)", orgA, u3, badStatus)
		})
	}
	execExpectPgError(t, ctx, pool, "23502", "",
		"INSERT INTO organisation_memberships (organisation_id, user_id, status) VALUES ($1, $2, 'active')", orgA, u3)
	execExpectPgError(t, ctx, pool, "23502", "",
		"INSERT INTO organisation_memberships (organisation_id, user_id, role) VALUES ($1, $2, 'member')", orgA, u3)

	memberInA := insertMembership(t, ctx, pool, orgA, u3, "member", "active")
	execExpectPgError(t, ctx, pool, "23514", "organisation_memberships_timestamps_check",
		"UPDATE organisation_memberships SET updated_at = created_at - interval '1 second' WHERE id = $1", memberInA)

	// Deleting a non-owner membership succeeds without affecting the owner.
	if _, err := pool.Exec(ctx, "DELETE FROM organisation_memberships WHERE id = $1", adminInA); err != nil {
		t.Fatalf("delete non-owner membership: %v", err)
	}
	if got := countRows(t, ctx, pool, "SELECT count(*) FROM organisation_memberships WHERE id = $1", adminInA); got != 0 {
		t.Errorf("deleted membership count = %d, want 0", got)
	}
	if got := countRows(t, ctx, pool, "SELECT count(*) FROM organisation_memberships WHERE id = $1", ownerA); got != 1 {
		t.Errorf("owner membership count after non-owner delete = %d, want 1", got)
	}

	// Deleting the sole active owner membership is rejected.
	execExpectPgError(t, ctx, pool, "23514", "",
		"DELETE FROM organisation_memberships WHERE id = $1", ownerA)
	if got := countRows(t, ctx, pool, "SELECT count(*) FROM organisation_memberships WHERE id = $1", ownerA); got != 1 {
		t.Errorf("sole owner membership count = %d, want 1", got)
	}

	// Deleting an organisation that still has memberships is blocked by RESTRICT.
	execExpectPgError(t, ctx, pool, "23001", "organisation_memberships_organisation_id_fkey",
		"DELETE FROM organisations WHERE id = $1", orgA)

	// Deleting a user who still has memberships is blocked by RESTRICT.
	execExpectPgError(t, ctx, pool, "23001", "organisation_memberships_user_id_fkey",
		"DELETE FROM users WHERE id = $1", u2)
	if got := countRows(t, ctx, pool, "SELECT count(*) FROM users WHERE id = $1", u2); got != 1 {
		t.Errorf("user count after blocked delete = %d, want 1", got)
	}

	// A user can be deleted after their memberships are removed.
	disposable := insertUser(t, ctx, pool, "disposable@example.com", "Disposable")
	insertMembership(t, ctx, pool, orgA, disposable, "member", "active")
	execExpectPgError(t, ctx, pool, "23001", "organisation_memberships_user_id_fkey",
		"DELETE FROM users WHERE id = $1", disposable)
	if _, err := pool.Exec(ctx, "DELETE FROM organisation_memberships WHERE organisation_id = $1 AND user_id = $2", orgA, disposable); err != nil {
		t.Fatalf("delete disposable membership: %v", err)
	}
	if _, err := pool.Exec(ctx, "DELETE FROM users WHERE id = $1", disposable); err != nil {
		t.Fatalf("delete disposable user: %v", err)
	}
	if got := countRows(t, ctx, pool, "SELECT count(*) FROM users WHERE id = $1", disposable); got != 0 {
		t.Errorf("disposable user count = %d, want 0", got)
	}

	// An organisation can be deleted together with all its memberships in one
	// transaction; the global user account remains.
	orgC, _ := createOrgWithOwner(t, ctx, pool, "Org C", "org-c", u3)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin organisation delete tx: %v", err)
	}
	if _, err := tx.Exec(ctx, "DELETE FROM organisation_memberships WHERE organisation_id = $1", orgC); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("delete organisation memberships: %v", err)
	}
	if _, err := tx.Exec(ctx, "DELETE FROM organisations WHERE id = $1", orgC); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("delete organisation: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit organisation delete: %v", err)
	}
	if got := countRows(t, ctx, pool, "SELECT count(*) FROM organisations WHERE id = $1", orgC); got != 0 {
		t.Errorf("deleted organisation count = %d, want 0", got)
	}
	if got := countRows(t, ctx, pool, "SELECT count(*) FROM organisation_memberships WHERE organisation_id = $1", orgC); got != 0 {
		t.Errorf("memberships for deleted organisation = %d, want 0", got)
	}
	if got := countRows(t, ctx, pool, "SELECT count(*) FROM users WHERE id = $1", u3); got != 1 {
		t.Errorf("global user count after organisation deletion = %d, want 1", got)
	}
	// Org B's owner remains a member of Org B after Org C deletion.
	if got := countRows(t, ctx, pool, "SELECT count(*) FROM organisation_memberships WHERE id = $1", ownerB); got != 1 {
		t.Errorf("unrelated owner membership count = %d, want 1", got)
	}
}

func TestMultiOrganisationMembershipIntegration(t *testing.T) {
	pool, ctx := migratedTestPool(t)
	userA := insertUser(t, ctx, pool, "a@example.com", "User A")
	userB := insertUser(t, ctx, pool, "b@example.com", "User B")
	userC := insertUser(t, ctx, pool, "c@example.com", "User C")

	orgX, _ := createOrgWithOwner(t, ctx, pool, "Org X", "org-x", userA)
	orgY, _ := createOrgWithOwner(t, ctx, pool, "Org Y", "org-y", userB)
	insertMembership(t, ctx, pool, orgY, userA, "admin", "active")
	insertMembership(t, ctx, pool, orgX, userB, "member", "active")
	insertMembership(t, ctx, pool, orgX, userC, "member", "active")
	insertMembership(t, ctx, pool, orgY, userC, "member", "active")

	if got := countRows(t, ctx, pool, "SELECT count(*) FROM users"); got != 3 {
		t.Errorf("user accounts = %d, want 3 global accounts", got)
	}
	if got := countRows(t, ctx, pool, "SELECT count(*) FROM organisation_memberships"); got != 6 {
		t.Errorf("memberships = %d, want 6", got)
	}

	rows, err := pool.Query(ctx, `
		SELECT u.email, o.slug, m.role, m.status
		FROM organisation_memberships m
		JOIN users u ON u.id = m.user_id
		JOIN organisations o ON o.id = m.organisation_id
	`)
	if err != nil {
		t.Fatalf("query membership matrix: %v", err)
	}
	got := map[string]string{}
	for rows.Next() {
		var email, slug, role, status string
		if err := rows.Scan(&email, &slug, &role, &status); err != nil {
			rows.Close()
			t.Fatalf("scan membership matrix: %v", err)
		}
		got[email+"|"+slug] = role + "/" + status
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate membership matrix: %v", err)
	}
	rows.Close()

	want := map[string]string{
		"a@example.com|org-x": "owner/active",
		"a@example.com|org-y": "admin/active",
		"b@example.com|org-x": "member/active",
		"b@example.com|org-y": "owner/active",
		"c@example.com|org-x": "member/active",
		"c@example.com|org-y": "member/active",
	}
	if len(got) != len(want) {
		t.Errorf("membership matrix size = %d, want %d (%v)", len(got), len(want), got)
	}
	for key, wantValue := range want {
		if got[key] != wantValue {
			t.Errorf("membership %s = %q, want %q", key, got[key], wantValue)
		}
	}

	// Changing one organisation membership does not affect the same user's
	// membership in another organisation.
	if _, err := pool.Exec(ctx, `
		UPDATE organisation_memberships m
		SET role = 'member', updated_at = now()
		FROM organisations o
		WHERE m.organisation_id = o.id AND o.slug = 'org-y' AND m.user_id = $1
	`, userA); err != nil {
		t.Fatalf("demote admin in org-y: %v", err)
	}
	var roleInX, roleInY string
	if err := pool.QueryRow(ctx, `
		SELECT
			(SELECT m.role FROM organisation_memberships m JOIN organisations o ON o.id = m.organisation_id WHERE o.slug = 'org-x' AND m.user_id = $1),
			(SELECT m.role FROM organisation_memberships m JOIN organisations o ON o.id = m.organisation_id WHERE o.slug = 'org-y' AND m.user_id = $1)
	`, userA).Scan(&roleInX, &roleInY); err != nil {
		t.Fatalf("read roles across organisations: %v", err)
	}
	if roleInX != "owner" || roleInY != "member" {
		t.Errorf("roles after org-y change = (org-x %q, org-y %q), want (owner, member)", roleInX, roleInY)
	}

	// Removing a user from one organisation leaves their other memberships and
	// global account intact.
	if _, err := pool.Exec(ctx, `
		DELETE FROM organisation_memberships
		WHERE user_id = $1
		  AND organisation_id = (SELECT id FROM organisations WHERE slug = 'org-y')
	`, userC); err != nil {
		t.Fatalf("remove user C from org-y: %v", err)
	}
	if got := countRows(t, ctx, pool, `
		SELECT count(*) FROM organisation_memberships m
		JOIN organisations o ON o.id = m.organisation_id
		WHERE m.user_id = $1 AND o.slug = 'org-x'
	`, userC); got != 1 {
		t.Errorf("user C org-x membership count = %d, want 1", got)
	}
	if got := countRows(t, ctx, pool, "SELECT count(*) FROM users WHERE id = $1", userC); got != 1 {
		t.Errorf("user C global account count = %d, want 1", got)
	}
}

func TestOwnershipInvariantIntegration(t *testing.T) {
	pool, ctx := migratedTestPool(t)
	owner1 := insertUser(t, ctx, pool, "owner1@example.com", "Owner One")
	owner2 := insertUser(t, ctx, pool, "owner2@example.com", "Owner Two")

	orgID, firstOwnerMembership := createOrgWithOwner(t, ctx, pool, "Ownership Org", "ownership-org", owner1)
	secondMembership := insertMembership(t, ctx, pool, orgID, owner2, "member", "active")

	// An organisation created in a transaction must have an active owner by
	// commit time; invited/suspended owners and active non-owners do not count.
	rejected := []struct {
		name   string
		role   string
		status string
	}{
		{name: "invited owner", role: "owner", status: "invited"},
		{name: "suspended owner", role: "owner", status: "suspended"},
		{name: "active admin", role: "admin", status: "active"},
		{name: "active member", role: "member", status: "active"},
	}
	for i, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			slug := fmt.Sprintf("rejected-org-%d", i)
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin tx: %v", err)
			}
			var orgID string
			if err := tx.QueryRow(ctx, "INSERT INTO organisations (name, slug) VALUES ($1, $2) RETURNING id::text", tc.name, slug).Scan(&orgID); err != nil {
				_ = tx.Rollback(ctx)
				t.Fatalf("insert organisation: %v", err)
			}
			if _, err := tx.Exec(ctx, `
				INSERT INTO organisation_memberships (organisation_id, user_id, role, status)
				VALUES ($1, $2, $3, $4)
			`, orgID, owner1, tc.role, tc.status); err != nil {
				_ = tx.Rollback(ctx)
				t.Fatalf("insert membership: %v", err)
			}
			err = tx.Commit(ctx)
			pgErr := requirePgError(t, err, "23514", "")
			if !strings.Contains(pgErr.Message, "must have at least one active owner") {
				t.Errorf("error message = %q, want active owner explanation", pgErr.Message)
			}
			if got := countRows(t, ctx, pool, "SELECT count(*) FROM organisations WHERE slug = $1", slug); got != 0 {
				t.Errorf("rejected organisation persisted: %d rows", got)
			}
		})
	}

	// A sole active owner cannot be demoted, suspended or deleted.
	execExpectPgError(t, ctx, pool, "23514", "",
		"UPDATE organisation_memberships SET role = 'member' WHERE id = $1", firstOwnerMembership)
	execExpectPgError(t, ctx, pool, "23514", "",
		"UPDATE organisation_memberships SET status = 'suspended' WHERE id = $1", firstOwnerMembership)
	execExpectPgError(t, ctx, pool, "23514", "",
		"DELETE FROM organisation_memberships WHERE id = $1", firstOwnerMembership)

	// Transfer ownership: promote the second user, then demote the first.
	if _, err := pool.Exec(ctx,
		"UPDATE organisation_memberships SET role = 'owner', updated_at = now() WHERE id = $1",
		secondMembership,
	); err != nil {
		t.Fatalf("promote second owner: %v", err)
	}
	if got := countRows(t, ctx, pool, `
		SELECT count(*) FROM organisation_memberships
		WHERE organisation_id = $1 AND role = 'owner' AND status = 'active'
	`, orgID); got != 2 {
		t.Errorf("active owners after promotion = %d, want 2", got)
	}
	if _, err := pool.Exec(ctx,
		"UPDATE organisation_memberships SET role = 'admin', updated_at = now() WHERE id = $1",
		firstOwnerMembership,
	); err != nil {
		t.Fatalf("demote first owner after transfer: %v", err)
	}
	var firstRole, secondRole string
	if err := pool.QueryRow(ctx, "SELECT role FROM organisation_memberships WHERE id = $1", firstOwnerMembership).Scan(&firstRole); err != nil {
		t.Fatalf("read first role: %v", err)
	}
	if err := pool.QueryRow(ctx, "SELECT role FROM organisation_memberships WHERE id = $1", secondMembership).Scan(&secondRole); err != nil {
		t.Fatalf("read second role: %v", err)
	}
	if firstRole != "admin" || secondRole != "owner" {
		t.Errorf("roles after transfer = (%q, %q), want (admin, owner)", firstRole, secondRole)
	}
	// The new sole owner is now protected as well.
	execExpectPgError(t, ctx, pool, "23514", "",
		"UPDATE organisation_memberships SET role = 'member' WHERE id = $1", secondMembership)
	if got := countRows(t, ctx, pool, `
		SELECT count(*) FROM organisation_memberships
		WHERE organisation_id = $1 AND role = 'owner' AND status = 'active'
	`, orgID); got != 1 {
		t.Errorf("active owners after rejected demotion = %d, want 1", got)
	}
}

func TestConcurrentLastOwnerDemotionIntegration(t *testing.T) {
	pool, ctx := migratedTestPool(t)
	owner1 := insertUser(t, ctx, pool, "concurrent1@example.com", "Concurrent One")
	owner2 := insertUser(t, ctx, pool, "concurrent2@example.com", "Concurrent Two")
	orgID, _ := createOrgWithOwner(t, ctx, pool, "Concurrent Org", "concurrent-org", owner1)
	insertMembership(t, ctx, pool, orgID, owner2, "owner", "active")

	for iteration := 1; iteration <= 3; iteration++ {
		if _, err := pool.Exec(ctx, `
			UPDATE organisation_memberships
			SET role = 'owner', status = 'active', updated_at = now()
			WHERE organisation_id = $1
		`, orgID); err != nil {
			t.Fatalf("iteration %d: reset owners: %v", iteration, err)
		}

		ready := make(chan struct{}, 2)
		start := make(chan struct{})
		results := make(chan error, 2)

		var wg sync.WaitGroup
		for _, userID := range []string{owner1, owner2} {
			wg.Add(1)
			go func(userID string) {
				defer wg.Done()
				conn, err := pool.Acquire(ctx)
				if err != nil {
					results <- fmt.Errorf("acquire connection: %w", err)
					ready <- struct{}{}
					return
				}
				defer conn.Release()

				tx, err := conn.Begin(ctx)
				if err != nil {
					results <- fmt.Errorf("begin transaction: %w", err)
					ready <- struct{}{}
					return
				}
				_, err = tx.Exec(ctx, `
					UPDATE organisation_memberships
					SET role = 'member', updated_at = now()
					WHERE organisation_id = $1 AND user_id = $2
				`, orgID, userID)
				if err != nil {
					_ = tx.Rollback(ctx)
					results <- fmt.Errorf("demote owner: %w", err)
					ready <- struct{}{}
					return
				}
				ready <- struct{}{}
				<-start
				if err := tx.Commit(ctx); err != nil {
					_ = tx.Rollback(ctx)
					results <- err
					return
				}
				results <- nil
			}(userID)
		}

		<-ready
		<-ready
		close(start)
		wg.Wait()
		close(results)

		var successes, checkViolations int
		var unexpected []error
		for err := range results {
			if err == nil {
				successes++
				continue
			}
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) && pgErr.Code == "23514" {
				checkViolations++
				continue
			}
			unexpected = append(unexpected, err)
		}
		if len(unexpected) > 0 {
			t.Fatalf("iteration %d: unexpected concurrent errors: %v", iteration, unexpected)
		}
		if successes != 1 || checkViolations != 1 {
			t.Fatalf("iteration %d: commit outcomes = %d success, %d check violations, want 1 and 1", iteration, successes, checkViolations)
		}
		if got := countRows(t, ctx, pool, `
			SELECT count(*) FROM organisation_memberships
			WHERE organisation_id = $1 AND role = 'owner' AND status = 'active'
		`, orgID); got != 1 {
			t.Fatalf("iteration %d: active owners after concurrent demotion = %d, want 1", iteration, got)
		}
	}
}

func TestTenantCompositeForeignKeyIntegration(t *testing.T) {
	pool, ctx := migratedTestPool(t)
	ownerA := insertUser(t, ctx, pool, "tenant-a-owner@example.com", "Tenant A Owner")
	ownerB := insertUser(t, ctx, pool, "tenant-b-owner@example.com", "Tenant B Owner")
	memberAUser := insertUser(t, ctx, pool, "tenant-a-member@example.com", "Tenant A Member")

	orgA, _ := createOrgWithOwner(t, ctx, pool, "Tenant A", "tenant-a", ownerA)
	orgB, ownerMembershipB := createOrgWithOwner(t, ctx, pool, "Tenant B", "tenant-b", ownerB)
	memberMembershipA := insertMembership(t, ctx, pool, orgA, memberAUser, "member", "active")

	// A representative future organisation-owned table uses the composite
	// unique anchor (organisation_id, id) on organisation_memberships so that
	// a row can only reference a membership belonging to its own organisation.
	if _, err := pool.Exec(ctx, `
		CREATE TABLE setu_tenant_probe (
			id uuid PRIMARY KEY DEFAULT uuidv7(),
			organisation_id uuid NOT NULL,
			membership_id uuid NOT NULL,
			CONSTRAINT setu_tenant_probe_organisation_id_fkey
				FOREIGN KEY (organisation_id) REFERENCES organisations (id) ON DELETE RESTRICT,
			CONSTRAINT setu_tenant_probe_membership_fkey
				FOREIGN KEY (organisation_id, membership_id)
				REFERENCES organisation_memberships (organisation_id, id) ON DELETE RESTRICT
		)
	`); err != nil {
		t.Fatalf("create tenant probe table: %v", err)
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO setu_tenant_probe (organisation_id, membership_id)
		VALUES ($1, $2)
	`, orgA, memberMembershipA); err != nil {
		t.Fatalf("insert same-organisation tenant probe row: %v", err)
	}

	// Cross-organisation pairings are rejected by the composite foreign key even
	// though both the organisation and membership exist individually.
	execExpectPgError(t, ctx, pool, "23503", "setu_tenant_probe_membership_fkey", `
		INSERT INTO setu_tenant_probe (organisation_id, membership_id)
		VALUES ($1, $2)
	`, orgA, ownerMembershipB)
	execExpectPgError(t, ctx, pool, "23503", "setu_tenant_probe_membership_fkey", `
		INSERT INTO setu_tenant_probe (organisation_id, membership_id)
		VALUES ($1, $2)
	`, orgB, memberMembershipA)

	// Tenant-owned rows referencing a membership use RESTRICT delete behaviour.
	execExpectPgError(t, ctx, pool, "23001", "setu_tenant_probe_membership_fkey",
		"DELETE FROM organisation_memberships WHERE id = $1", memberMembershipA)
	if got := countRows(t, ctx, pool, "SELECT count(*) FROM setu_tenant_probe"); got != 1 {
		t.Errorf("tenant probe rows = %d, want 1", got)
	}

	if _, err := pool.Exec(ctx, "DROP TABLE setu_tenant_probe"); err != nil {
		t.Fatalf("drop tenant probe table: %v", err)
	}
}

func assert000004Schema(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()

	rows, err := pool.Query(ctx, `
		SELECT c.relname, c.relrowsecurity, c.relforcerowsecurity
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public'
		  AND c.relname IN (
		      'organisations', 'organisation_memberships',
		      'users', 'user_sessions', 'email_verification_tokens'
		  )
	`)
	if err != nil {
		t.Fatalf("query RLS flags: %v", err)
	}
	type rlsFlag struct{ enabled, forced bool }
	flags := map[string]rlsFlag{}
	for rows.Next() {
		var name string
		var enabled, forced bool
		if err := rows.Scan(&name, &enabled, &forced); err != nil {
			rows.Close()
			t.Fatalf("scan RLS flag: %v", err)
		}
		flags[name] = rlsFlag{enabled: enabled, forced: forced}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate RLS flags: %v", err)
	}
	rows.Close()
	for _, table := range []string{"organisations", "organisation_memberships"} {
		flag, ok := flags[table]
		if !ok {
			t.Errorf("table public.%s is missing", table)
			continue
		}
		if !flag.enabled {
			t.Errorf("RLS is not enabled on public.%s", table)
		}
		if flag.forced {
			t.Errorf("RLS is FORCEd on public.%s; owner/SECURITY DEFINER design expects non-forced RLS", table)
		}
	}
	for _, table := range []string{"users", "user_sessions", "email_verification_tokens"} {
		flag, ok := flags[table]
		if !ok {
			t.Errorf("table public.%s is missing", table)
			continue
		}
		if flag.enabled || flag.forced {
			t.Errorf("global auth table public.%s unexpectedly has RLS enabled", table)
		}
	}

	rows, err = pool.Query(ctx, `
		SELECT tablename, policyname, cmd, roles::text
		FROM pg_catalog.pg_policies
		WHERE schemaname = 'public'
		ORDER BY tablename, policyname
	`)
	if err != nil {
		t.Fatalf("query policies: %v", err)
	}
	type policyInfo struct{ table, cmd, roles string }
	policies := map[string]policyInfo{}
	for rows.Next() {
		var table, name, cmd, roles string
		if err := rows.Scan(&table, &name, &cmd, &roles); err != nil {
			rows.Close()
			t.Fatalf("scan policy: %v", err)
		}
		policies[name] = policyInfo{table: table, cmd: cmd, roles: roles}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate policies: %v", err)
	}
	rows.Close()

	wantPolicies := map[string]string{
		"organisations_select_tenant":                "organisations",
		"organisation_memberships_select_own_active": "organisation_memberships",
	}
	for name, table := range wantPolicies {
		info, ok := policies[name]
		if !ok {
			t.Errorf("policy %s is missing", name)
			continue
		}
		if info.table != table || info.cmd != "SELECT" || !strings.Contains(info.roles, "setu_runtime") {
			t.Errorf("policy %s = %+v, want SELECT for setu_runtime on %s", name, info, table)
		}
	}

	rows, err = pool.Query(ctx, `
		SELECT p.proname || '(' || pg_catalog.pg_get_function_identity_arguments(p.oid) || ')',
		       p.prosecdef,
		       COALESCE(p.proconfig::text, ''),
		       pg_catalog.has_function_privilege('setu_runtime', p.oid, 'EXECUTE'),
		       EXISTS (
		           SELECT 1
		           FROM pg_catalog.aclexplode(
		               COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))
		           ) AS a
		           WHERE a.grantee = 0 AND a.privilege_type = 'EXECUTE'
		       )
		FROM pg_catalog.pg_proc p
		JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname = 'public'
		  AND p.proname LIKE 'setu_%'
		ORDER BY 1
	`)
	if err != nil {
		t.Fatalf("query functions: %v", err)
	}
	type functionInfo struct {
		securityDefiner bool
		config          string
		runtimeExec     bool
		publicExec      bool
	}
	functions := map[string]functionInfo{}
	for rows.Next() {
		var name, config string
		var definer, runtimeExec, publicExec bool
		if err := rows.Scan(&name, &definer, &config, &runtimeExec, &publicExec); err != nil {
			rows.Close()
			t.Fatalf("scan function: %v", err)
		}
		functions[name] = functionInfo{definer, config, runtimeExec, publicExec}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate functions: %v", err)
	}
	rows.Close()

	wantFunctions := map[string]bool{
		"setu_assert_organisation_has_active_owner()":        true,
		"setu_create_organisation(p_name text, p_slug text)": true,
		"setu_current_organisation_id()":                     false,
		"setu_current_user_id()":                             false,
		"setu_has_active_membership(p_organisation_id uuid)": true,
	}
	for name, wantDefiner := range wantFunctions {
		info, ok := functions[name]
		if !ok {
			t.Errorf("function %s is missing", name)
			continue
		}
		if info.securityDefiner != wantDefiner {
			t.Errorf("function %s SECURITY DEFINER = %v, want %v", name, info.securityDefiner, wantDefiner)
		}
		if !strings.Contains(info.config, `search_path=\"\"`) {
			t.Errorf("function %s config = %q, want fixed empty search_path", name, info.config)
		}
		if !info.runtimeExec {
			t.Errorf("runtime role lacks EXECUTE on %s", name)
		}
		if info.publicExec {
			t.Errorf("PUBLIC unexpectedly has EXECUTE on %s", name)
		}
	}
}

func assert000005Schema(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()

	var exists bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('public.organisation_invitations') IS NOT NULL").Scan(&exists); err != nil {
		t.Fatalf("check organisation_invitations: %v", err)
	}
	if !exists {
		t.Fatal("table public.organisation_invitations is missing")
	}

	requiredColumns := map[string]bool{}
	rows, err := pool.Query(ctx, `
		SELECT column_name
		FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'organisation_invitations'
	`)
	if err != nil {
		t.Fatalf("query organisation_invitations columns: %v", err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			t.Fatalf("scan organisation_invitations column: %v", err)
		}
		requiredColumns[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate organisation_invitations columns: %v", err)
	}
	rows.Close()
	for _, col := range []string{
		"id", "organisation_id", "email", "role", "invited_by_user_id",
		"token_hash", "expires_at", "accepted_at", "accepted_membership_id",
		"revoked_at", "created_at", "updated_at",
	} {
		if !requiredColumns[col] {
			t.Errorf("column organisation_invitations.%s is missing", col)
		}
	}

	var relrowsecurity, relforcerowsecurity bool
	if err := pool.QueryRow(ctx, `
		SELECT c.relrowsecurity, c.relforcerowsecurity
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'organisation_invitations'
	`).Scan(&relrowsecurity, &relforcerowsecurity); err != nil {
		t.Fatalf("query invitation RLS flags: %v", err)
	}
	if !relrowsecurity || relforcerowsecurity {
		t.Errorf("organisation_invitations RLS = enabled:%v forced:%v, want enabled and not forced", relrowsecurity, relforcerowsecurity)
	}

	var policyCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM pg_catalog.pg_policies
		WHERE schemaname = 'public'
		  AND tablename = 'organisation_invitations'
		  AND policyname = 'organisation_invitations_select_managers'
		  AND cmd = 'SELECT'
	`).Scan(&policyCount); err != nil {
		t.Fatalf("query invitation policy: %v", err)
	}
	if policyCount != 1 {
		t.Errorf("organisation_invitations_select_managers policy count = %d, want 1", policyCount)
	}

	var indexExists bool
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_indexes
			WHERE schemaname = 'public'
			  AND tablename = 'organisation_invitations'
			  AND indexname = 'organisation_invitations_one_pending_per_email_idx'
		)
	`).Scan(&indexExists); err != nil {
		t.Fatalf("query invitation pending index: %v", err)
	}
	if !indexExists {
		t.Error("organisation_invitations_one_pending_per_email_idx is missing")
	}

	var constraintCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*)
		FROM pg_constraint
		WHERE conrelid = 'public.organisation_invitations'::regclass
		  AND conname IN (
		      'organisation_invitations_organisation_id_fkey',
		      'organisation_invitations_invited_by_user_id_fkey',
		      'organisation_invitations_accepted_membership_fkey',
		      'organisation_invitations_role_check',
		      'organisation_invitations_token_hash_check',
		      'organisation_invitations_email_check'
		  )
	`).Scan(&constraintCount); err != nil {
		t.Fatalf("query invitation constraints: %v", err)
	}
	if constraintCount != 6 {
		t.Errorf("organisation_invitations constraints = %d, want 6", constraintCount)
	}

	var schemaVersion int
	if err := pool.QueryRow(ctx, "SELECT max(version) FROM schema_migrations").Scan(&schemaVersion); err != nil {
		t.Fatalf("read schema version: %v", err)
	}
	createSignatures := []string{"public.setu_create_invitation(text, text, bytea, integer)"}
	if schemaVersion >= 7 {
		createSignatures = []string{
			"public.setu_reserve_invitation(text, text, bytea, integer, uuid, uuid, text)",
			"public.setu_insert_invitation_outbox(uuid, uuid, text, bytea)",
		}
	}
	signatures := []string{
		"public.setu_current_organisation_role(uuid)",
		"public.setu_list_organisation_members()",
	}
	signatures = append(signatures, createSignatures...)
	signatures = append(signatures,
		"public.setu_revoke_invitation(uuid)",
		"public.setu_update_membership_role(uuid, text)",
		"public.setu_suspend_membership(uuid)",
		"public.setu_reactivate_membership(uuid)",
		"public.setu_remove_membership(uuid)",
		"public.setu_transfer_ownership(uuid)",
		"public.setu_accept_invitation(bytea)",
	)
	for _, signature := range signatures {
		var (
			definer   bool
			configOK  bool
			runtimeOK bool
			publicOK  bool
		)
		if err := pool.QueryRow(ctx, `
			SELECT p.prosecdef,
			       COALESCE(p.proconfig @> ARRAY['search_path=""'], false),
			       pg_catalog.has_function_privilege('setu_runtime', p.oid, 'EXECUTE'),
			       EXISTS (
			           SELECT 1 FROM pg_catalog.aclexplode(
			               COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))
			           ) AS a
			           WHERE a.grantee = 0 AND a.privilege_type = 'EXECUTE'
			       )
			FROM pg_catalog.pg_proc p
			WHERE p.oid = pg_catalog.to_regprocedure($1)
		`, signature).Scan(&definer, &configOK, &runtimeOK, &publicOK); err != nil {
			t.Fatalf("query function %s: %v", signature, err)
		}
		if !definer {
			t.Errorf("function %s is not SECURITY DEFINER", signature)
		}
		if !configOK {
			t.Errorf("function %s does not have fixed empty search_path", signature)
		}
		if !runtimeOK {
			t.Errorf("runtime role lacks EXECUTE on %s", signature)
		}
		if publicOK {
			t.Errorf("PUBLIC has EXECUTE on %s", signature)
		}
	}
}

func assert000005ObjectsAbsent(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()

	var tableExists bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('public.organisation_invitations') IS NOT NULL").Scan(&tableExists); err != nil {
		t.Fatalf("check organisation_invitations after rollback: %v", err)
	}
	if tableExists {
		t.Error("public.organisation_invitations still exists after rolling back 000005")
	}
	for _, signature := range []string{
		"public.setu_current_organisation_role(uuid)",
		"public.setu_list_organisation_members()",
		"public.setu_create_invitation(text, text, bytea, integer)",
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
		var exists bool
		if err := pool.QueryRow(ctx, "SELECT to_regprocedure($1) IS NOT NULL", signature).Scan(&exists); err != nil {
			t.Fatalf("check function %s after rollback: %v", signature, err)
		}
		if exists {
			t.Errorf("function %s still exists after rolling back 000005", signature)
		}
	}
	var policyCount int
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM pg_catalog.pg_policies
		WHERE schemaname = 'public' AND policyname = 'organisation_invitations_select_managers'
	`).Scan(&policyCount); err != nil {
		t.Fatalf("count invitation policies after rollback: %v", err)
	}
	if policyCount != 0 {
		t.Errorf("invitation policy count after rollback = %d, want 0", policyCount)
	}
}

func assertRestoredOwnerTriggerFunction(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()

	var definer bool
	var config *string
	if err := pool.QueryRow(ctx, `
		SELECT p.prosecdef, p.proconfig::text
		FROM pg_catalog.pg_proc p
		WHERE p.oid = to_regprocedure('public.setu_assert_organisation_has_active_owner()')
	`).Scan(&definer, &config); err != nil {
		t.Fatalf("read restored trigger function: %v", err)
	}
	if definer || config != nil {
		t.Errorf("restored trigger function = SECURITY DEFINER %v config %v, want invoker with default search_path", definer, config)
	}
}

func assert000004ObjectsAbsent(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()

	rows, err := pool.Query(ctx, `
		SELECT c.relname, c.relrowsecurity, c.relforcerowsecurity
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public'
		  AND c.relname IN ('organisations', 'organisation_memberships')
	`)
	if err != nil {
		t.Fatalf("query RLS flags after rollback: %v", err)
	}
	for rows.Next() {
		var name string
		var enabled, forced bool
		if err := rows.Scan(&name, &enabled, &forced); err != nil {
			rows.Close()
			t.Fatalf("scan RLS flag after rollback: %v", err)
		}
		if enabled || forced {
			t.Errorf("RLS remains enabled on public.%s after rolling back 000004", name)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("iterate RLS flags after rollback: %v", err)
	}
	rows.Close()

	var policyCount int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM pg_catalog.pg_policies WHERE schemaname = 'public'").Scan(&policyCount); err != nil {
		t.Fatalf("count policies after rollback: %v", err)
	}
	if policyCount != 0 {
		t.Errorf("policies after rollback = %d, want 0", policyCount)
	}

	for _, signature := range []string{
		"public.setu_create_organisation(text, text)",
		"public.setu_has_active_membership(uuid)",
		"public.setu_current_organisation_id()",
		"public.setu_current_user_id()",
	} {
		var exists bool
		if err := pool.QueryRow(ctx, "SELECT to_regprocedure($1) IS NOT NULL", signature).Scan(&exists); err != nil {
			t.Fatalf("check function %s after rollback: %v", signature, err)
		}
		if exists {
			t.Errorf("function %s still exists after rolling back 000004", signature)
		}
	}

	var triggerExists bool
	if err := pool.QueryRow(ctx, "SELECT to_regprocedure('public.setu_assert_organisation_has_active_owner()') IS NOT NULL").Scan(&triggerExists); err != nil {
		t.Fatalf("check trigger function after rollback: %v", err)
	}
	if triggerExists {
		var triggerDefiner bool
		var triggerConfig *string
		if err := pool.QueryRow(ctx, `
			SELECT p.prosecdef, p.proconfig::text
			FROM pg_catalog.pg_proc p
			WHERE p.oid = to_regprocedure('public.setu_assert_organisation_has_active_owner()')
		`).Scan(&triggerDefiner, &triggerConfig); err != nil {
			t.Fatalf("read remaining trigger function: %v", err)
		}
		if triggerDefiner || triggerConfig != nil {
			t.Errorf("remaining trigger function = SECURITY DEFINER %v config %v, want invoker with default search_path", triggerDefiner, triggerConfig)
		}
	}

	var tableExists bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('public.organisations') IS NOT NULL").Scan(&tableExists); err != nil {
		t.Fatalf("check organisations table after rollback: %v", err)
	}
	if tableExists {
		var canSelect bool
		if err := pool.QueryRow(ctx, "SELECT pg_catalog.has_table_privilege('setu_runtime', 'public.organisations', 'SELECT')").Scan(&canSelect); err != nil {
			t.Fatalf("check runtime privilege after rollback: %v", err)
		}
		if canSelect {
			t.Error("runtime role still has SELECT on organisations after rolling back 000004")
		}
	}
}

// assert000007Schema verifies the durable invitation outbox schema introduced
// by migration 000007, including its definer-only ACL boundary.
func assert000007Schema(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()

	var outboxExists, uniqueAnchor bool
	if err := pool.QueryRow(ctx, "SELECT to_regclass('public.invitation_outbox') IS NOT NULL").Scan(&outboxExists); err != nil {
		t.Fatalf("check invitation_outbox: %v", err)
	}
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_catalog.pg_constraint
			WHERE connamespace = 'public'::regnamespace
			  AND conname = 'organisation_invitations_organisation_id_id_key'
		)
	`).Scan(&uniqueAnchor); err != nil {
		t.Fatalf("check composite unique anchor: %v", err)
	}
	if !outboxExists || !uniqueAnchor {
		t.Errorf("000007 objects missing: outbox=%v uniqueAnchor=%v", outboxExists, uniqueAnchor)
	}

	for _, priv := range []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE", "REFERENCES", "TRIGGER"} {
		for _, role := range []string{"setu_runtime", "setu_worker"} {
			var ok bool
			if err := pool.QueryRow(ctx,
				"SELECT pg_catalog.has_table_privilege($1, 'public.invitation_outbox', $2)", role, priv,
			).Scan(&ok); err != nil {
				t.Fatalf("check %s privilege on outbox: %v", role, err)
			}
			if ok {
				t.Errorf("%s must not have %s on public.invitation_outbox", role, priv)
			}
		}
	}
	for _, old := range []string{
		"public.setu_create_invitation(text, text, bytea, integer)",
		"public.setu_create_invitation(text, text, bytea, integer, uuid, uuid, timestamptz, timestamptz, text, bytea)",
	} {
		var exists bool
		if err := pool.QueryRow(ctx, "SELECT to_regprocedure($1) IS NOT NULL", old).Scan(&exists); err != nil {
			t.Fatalf("check old signature %s: %v", old, err)
		}
		if exists {
			t.Errorf("synchronous signature %s still callable", old)
		}
	}
}
