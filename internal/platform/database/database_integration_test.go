//go:build integration

package database

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
)

// testDatabaseURL returns SETU_TEST_DATABASE_URL after checking that it points
// at a database whose name ends in "_test". Integration tests run destructive
// migration operations and must never target a shared or production database.
func testDatabaseURL(t *testing.T) string {
	t.Helper()

	raw := os.Getenv("SETU_TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("SETU_TEST_DATABASE_URL is not set; skipping integration test")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal("SETU_TEST_DATABASE_URL is not a valid URL")
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	if !strings.HasSuffix(dbName, "_test") {
		t.Fatalf("SETU_TEST_DATABASE_URL must target a database whose name ends in _test, got %q", dbName)
	}
	return raw
}

// testRuntimeDatabaseURL returns SETU_TEST_RUNTIME_DATABASE_URL after checking
// that it also targets a database whose name ends in "_test" and matches the
// migration test database when SETU_TEST_DATABASE_URL is set.
func testRuntimeDatabaseURL(t *testing.T) string {
	t.Helper()

	raw := os.Getenv("SETU_TEST_RUNTIME_DATABASE_URL")
	if raw == "" {
		t.Skip("SETU_TEST_RUNTIME_DATABASE_URL is not set; skipping runtime role integration test")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal("SETU_TEST_RUNTIME_DATABASE_URL is not a valid URL")
	}
	dbName := strings.TrimPrefix(u.Path, "/")
	if !strings.HasSuffix(dbName, "_test") {
		t.Fatalf("SETU_TEST_RUNTIME_DATABASE_URL must target a database whose name ends in _test, got %q", dbName)
	}
	if adminRaw := os.Getenv("SETU_TEST_DATABASE_URL"); adminRaw != "" {
		adminURL, err := url.Parse(adminRaw)
		if err != nil {
			t.Fatal("SETU_TEST_DATABASE_URL is not a valid URL")
		}
		adminDBName := strings.TrimPrefix(adminURL.Path, "/")
		if adminDBName != dbName {
			t.Fatalf("SETU_TEST_RUNTIME_DATABASE_URL targets %q but SETU_TEST_DATABASE_URL targets %q; they must be the same database", dbName, adminDBName)
		}
	}
	return raw
}

func testConfig(rawURL string) Config {
	return Config{
		URL:             rawURL,
		MaxConns:        4,
		MinConns:        0,
		MaxConnLifetime: time.Minute,
	}
}

// resetTestSchema removes only objects created by these tests. The caller must
// already have passed testDatabaseURL's safety check.
func resetTestSchema(rawURL string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pool, err := New(ctx, testConfig(rawURL))
	if err != nil {
		return err
	}
	defer pool.Close()

	if _, err := pool.Exec(ctx, `
		DROP TRIGGER IF EXISTS invitation_outbox_cap_check ON public.invitation_outbox;
		DROP TRIGGER IF EXISTS invitation_outbox_transition_check ON public.invitation_outbox;
		DROP TRIGGER IF EXISTS invitation_outbox_cancel_check ON public.organisation_invitations;
	`); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `
		DROP TABLE IF EXISTS
			invitation_outbox,
			setu_rollback_canary,
			setu_migration_probe,
			setu_tenant_probe,
			email_verification_tokens,
			user_sessions,
			organisation_invitations,
			organisation_memberships,
			organisations,
			users,
			schema_migrations
	`); err != nil {
		return err
	}
	_, err = pool.Exec(ctx, `
		DROP FUNCTION IF EXISTS public.setu_accept_invitation(bytea);
		DROP FUNCTION IF EXISTS public.setu_transfer_ownership(uuid);
		DROP FUNCTION IF EXISTS public.setu_remove_membership(uuid);
		DROP FUNCTION IF EXISTS public.setu_reactivate_membership(uuid);
		DROP FUNCTION IF EXISTS public.setu_suspend_membership(uuid);
		DROP FUNCTION IF EXISTS public.setu_update_membership_role(uuid, text);
		DROP FUNCTION IF EXISTS public.setu_revoke_invitation(uuid);
		DROP FUNCTION IF EXISTS public.setu_reserve_invitation(text, text, bytea, integer, uuid, uuid, text);
		DROP FUNCTION IF EXISTS public.setu_insert_invitation_outbox(uuid, uuid, text, bytea);
		DROP FUNCTION IF EXISTS public.setu_create_invitation(text, text, bytea, integer);
		DROP FUNCTION IF EXISTS public.setu_check_invitation_outbox_transition();
		DROP FUNCTION IF EXISTS public.setu_enforce_invitation_outbox_cap();
		DROP FUNCTION IF EXISTS public.setu_cancel_invitation_outbox(uuid, text);
		DROP FUNCTION IF EXISTS public.setu_cancel_outbox_on_invitation_close();
		DROP FUNCTION IF EXISTS public.setu_claim_invitation_outbox(integer, integer, text);
		DROP FUNCTION IF EXISTS public.setu_worker_validate_delivery(uuid, uuid);
		DROP FUNCTION IF EXISTS public.setu_complete_invitation_outbox(uuid, uuid, text);
		DROP FUNCTION IF EXISTS public.setu_fail_invitation_outbox(uuid, uuid, text, boolean, integer);
		DROP FUNCTION IF EXISTS public.setu_release_invitation_outbox(uuid, uuid);
		DROP FUNCTION IF EXISTS public.setu_expire_invitation_outbox();
		DROP FUNCTION IF EXISTS public.setu_purge_invitation_outbox(integer);
		DROP FUNCTION IF EXISTS public.setu_list_organisation_members();
		DROP FUNCTION IF EXISTS public.setu_current_organisation_role(uuid);
		DROP FUNCTION IF EXISTS public.setu_create_organisation(text, text);
		DROP FUNCTION IF EXISTS public.setu_has_active_membership(uuid);
		DROP FUNCTION IF EXISTS public.setu_current_organisation_id();
		DROP FUNCTION IF EXISTS public.setu_current_user_id();
		DROP FUNCTION IF EXISTS public.setu_assert_organisation_has_active_owner();
	`)
	return err
}

func TestNewIntegration(t *testing.T) {
	rawURL := testDatabaseURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := testConfig(rawURL)
	cfg.MaxConns = 3
	cfg.MinConns = 1
	cfg.MaxConnLifetime = 2 * time.Minute

	pool, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	t.Cleanup(pool.Close)

	if got := pool.Config().MaxConns; got != 3 {
		t.Errorf("MaxConns = %d, want 3", got)
	}
	if got := pool.Config().MinConns; got != 1 {
		t.Errorf("MinConns = %d, want 1", got)
	}
	if got := pool.Config().MaxConnLifetime; got != 2*time.Minute {
		t.Errorf("MaxConnLifetime = %v, want 2m", got)
	}

	var one int
	if err := pool.QueryRow(ctx, "select 1").Scan(&one); err != nil {
		t.Fatalf("select 1: %v", err)
	}
	if one != 1 {
		t.Errorf("select 1 = %d, want 1", one)
	}
	if err := pool.Ping(ctx); err != nil {
		t.Fatalf("Ping() error = %v", err)
	}

	pool.Close()
	if err := pool.Ping(context.Background()); err == nil {
		t.Error("Ping() after Close() = nil, want error")
	}
}

func TestNewIntegrationUnknownDatabase(t *testing.T) {
	rawURL := testDatabaseURL(t)
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal("SETU_TEST_DATABASE_URL is not a valid URL")
	}
	u.Path = "/setu_missing_" + time.Now().Format("150405") + "_test"
	q := u.Query()
	q.Set("connect_timeout", "2")
	u.RawQuery = q.Encode()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// The database does not exist, so connecting must fail without leaking
	// any credential from the URL.
	pool, err := New(ctx, testConfig(u.String()))
	if err == nil {
		pool.Close()
		t.Fatal("New() error = nil, want error for missing database")
	}
	if pool != nil {
		t.Errorf("New() pool = %v, want nil", pool)
	}
	if pw := passwordOf(u); pw != "" && strings.Contains(err.Error(), pw) {
		t.Errorf("error leaks password: %q", err)
	}
}

func passwordOf(u *url.URL) string {
	if u == nil || u.User == nil {
		return ""
	}
	pw, _ := u.User.Password()
	return pw
}

func TestMigratorBaselineIntegration(t *testing.T) {
	rawURL := testDatabaseURL(t)
	if err := resetTestSchema(rawURL); err != nil {
		t.Fatalf("reset test schema: %v", err)
	}
	t.Cleanup(func() {
		if err := resetTestSchema(rawURL); err != nil {
			t.Errorf("clean up test schema: %v", err)
		}
	})

	cfg := testConfig(rawURL)
	m, err := NewMigrator(cfg, filepath.Join("..", "..", "..", "migrations"))
	if err != nil {
		t.Fatalf("NewMigrator() error = %v", err)
	}
	defer closeMigrator(t, m)

	if err := m.Up(); err != nil {
		t.Fatalf("Up() error = %v", err)
	}
	assertMigrationVersion(t, m, 7, false)

	if err := m.Up(); !errors.Is(err, migrate.ErrNoChange) {
		t.Errorf("second Up() error = %v, want migrate.ErrNoChange", err)
	}

	if err := m.Steps(-1); err != nil {
		t.Fatalf("Steps(-1) to 000006 error = %v", err)
	}
	assertMigrationVersion(t, m, 6, false)

	if err := m.Steps(-1); err != nil {
		t.Fatalf("Steps(-1) to 000005 error = %v", err)
	}
	assertMigrationVersion(t, m, 5, false)

	if err := m.Steps(-1); err != nil {
		t.Fatalf("Steps(-1) to 000004 error = %v", err)
	}
	assertMigrationVersion(t, m, 4, false)

	if err := m.Steps(-1); err != nil {
		t.Fatalf("third Steps(-1) error = %v", err)
	}
	assertMigrationVersion(t, m, 3, false)

	if err := m.Steps(-1); err != nil {
		t.Fatalf("fourth Steps(-1) error = %v", err)
	}
	assertMigrationVersion(t, m, 2, false)

	if err := m.Steps(-1); err != nil {
		t.Fatalf("fifth Steps(-1) error = %v", err)
	}
	assertMigrationVersion(t, m, 1, false)

	if err := m.Steps(-1); err != nil {
		t.Fatalf("seventh Steps(-1) error = %v", err)
	}
	v, dirty, err := m.Version()
	if !errors.Is(err, migrate.ErrNilVersion) {
		t.Errorf("Version() after down = (%d, %v, %v), want migrate.ErrNilVersion", v, dirty, err)
	}
}

func TestMigratorExecutesSQLIntegration(t *testing.T) {
	rawURL := testDatabaseURL(t)
	if err := resetTestSchema(rawURL); err != nil {
		t.Fatalf("reset test schema: %v", err)
	}
	t.Cleanup(func() {
		if err := resetTestSchema(rawURL); err != nil {
			t.Errorf("clean up test schema: %v", err)
		}
	})

	dir := t.TempDir()
	writeMigrationFile(t, filepath.Join(dir, "000001_probe.up.sql"), "CREATE TABLE setu_migration_probe (id integer PRIMARY KEY);\n")
	writeMigrationFile(t, filepath.Join(dir, "000001_probe.down.sql"), "DROP TABLE setu_migration_probe;\n")

	m, err := NewMigrator(testConfig(rawURL), dir)
	if err != nil {
		t.Fatalf("NewMigrator() error = %v", err)
	}
	defer closeMigrator(t, m)

	if err := m.Up(); err != nil {
		t.Fatalf("Up() error = %v", err)
	}
	assertMigrationVersion(t, m, 1, false)
	if exists := probeTableExists(t, rawURL); !exists {
		t.Error("probe table missing after Up()")
	}

	if err := m.Steps(-1); err != nil {
		t.Fatalf("Steps(-1) error = %v", err)
	}
	if v, dirty, err := m.Version(); !errors.Is(err, migrate.ErrNilVersion) {
		t.Errorf("Version() after down = (%d, %v, %v), want migrate.ErrNilVersion", v, dirty, err)
	}
	if exists := probeTableExists(t, rawURL); exists {
		t.Error("probe table still present after down migration")
	}
}

func writeMigrationFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write migration file: %v", err)
	}
}

func closeMigrator(t *testing.T, m *migrate.Migrate) {
	t.Helper()
	srcErr, dbErr := m.Close()
	if srcErr != nil || dbErr != nil {
		t.Errorf("Close() = (source %v, database %v), want nil errors", srcErr, dbErr)
	}
}

func assertMigrationVersion(t *testing.T, m *migrate.Migrate, want uint, wantDirty bool) {
	t.Helper()
	v, dirty, err := m.Version()
	if err != nil {
		t.Fatalf("Version() error = %v", err)
	}
	if v != want || dirty != wantDirty {
		t.Fatalf("Version() = (%d, %v), want (%d, %v)", v, dirty, want, wantDirty)
	}
}

func probeTableExists(t *testing.T, rawURL string) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	pool, err := New(ctx, testConfig(rawURL))
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	defer pool.Close()

	var exists bool
	if err := pool.QueryRow(ctx, "select to_regclass('public.setu_migration_probe') is not null").Scan(&exists); err != nil {
		t.Fatalf("check probe table: %v", err)
	}
	return exists
}
