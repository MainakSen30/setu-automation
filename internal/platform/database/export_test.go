//go:build integration

package database

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func MigratedTestPool(t *testing.T) (*pgxpool.Pool, context.Context) {
	t.Helper()
	return migratedTestPool(t)
}

func MigratedTestRuntimePool(t *testing.T) (*pgxpool.Pool, *pgxpool.Pool, context.Context) {
	t.Helper()
	return migratedTestRuntimePool(t)
}

func RuntimeTestDatabaseURL(t *testing.T) string { t.Helper(); return testRuntimeDatabaseURL(t) }

func RuntimeTestConfig(rawURL string) Config { return testConfig(rawURL) }

func CreateOrgWithOwner(t *testing.T, ctx context.Context, pool *pgxpool.Pool, name, slug, ownerID string) (string, string) {
	t.Helper()
	return createOrgWithOwner(t, ctx, pool, name, slug, ownerID)
}

func InsertMembership(t *testing.T, ctx context.Context, pool *pgxpool.Pool, organisationID, userID, role, status string) string {
	t.Helper()
	return insertMembership(t, ctx, pool, organisationID, userID, role, status)
}

func CountRows(t *testing.T, ctx context.Context, pool *pgxpool.Pool, query string, args ...any) int {
	t.Helper()
	return countRows(t, ctx, pool, query, args...)
}

func RequirePgError(t *testing.T, err error, code, constraint string) *pgconn.PgError {
	t.Helper()
	return requirePgError(t, err, code, constraint)
}

func Assert000004Schema(t *testing.T, ctx context.Context, pool *pgxpool.Pool) {
	t.Helper()
	assert000004Schema(t, ctx, pool)
}
