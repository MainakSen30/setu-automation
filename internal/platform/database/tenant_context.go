package database

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	userContextSetting         = "setu.user_id"
	organisationContextSetting = "setu.organisation_id"
)

var contextUUIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// WithUserContext runs fn in a transaction with the global user context set
// via set_config(..., true). Organisation context is cleared. The settings
// disappear when the transaction commits or rolls back, so pooled connections
// never retain identity.
func WithUserContext(ctx context.Context, pool *pgxpool.Pool, userID string, fn func(pgx.Tx) error) error {
	if fn == nil {
		return errors.New("transaction callback is required")
	}
	if pool == nil {
		return errors.New("database pool is required")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin user-context transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := SetUserContext(ctx, tx, userID); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit user-context transaction: %w", err)
	}
	return nil
}

// WithOrganisationContext runs fn in a transaction with both user and
// organisation context set via set_config(..., true). Both IDs must be valid
// UUIDs. Callers must validate active membership before calling; RLS policies
// independently require an active membership for the organisation.
func WithOrganisationContext(ctx context.Context, pool *pgxpool.Pool, userID, organisationID string, fn func(pgx.Tx) error) error {
	if fn == nil {
		return errors.New("transaction callback is required")
	}
	if pool == nil {
		return errors.New("database pool is required")
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin organisation-context transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := SetOrganisationContext(ctx, tx, userID, organisationID); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit organisation-context transaction: %w", err)
	}
	return nil
}

// SetUserContext sets the transaction-local global user context and clears any
// organisation context. It must be called inside a transaction.
func SetUserContext(ctx context.Context, tx pgx.Tx, userID string) error {
	if tx == nil {
		return errors.New("transaction is required")
	}
	normalisedUserID, err := normaliseContextUUID(userID, "user id")
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		SELECT pg_catalog.set_config($1, $2, true),
		       pg_catalog.set_config($3, '', true)
	`, userContextSetting, normalisedUserID, organisationContextSetting); err != nil {
		return fmt.Errorf("set user context: %w", err)
	}
	return nil
}

// SetOrganisationContext sets both the transaction-local user and organisation
// contexts. Callers must validate the user's active membership before setting
// the organisation context. It must be called inside a transaction.
func SetOrganisationContext(ctx context.Context, tx pgx.Tx, userID, organisationID string) error {
	if tx == nil {
		return errors.New("transaction is required")
	}
	normalisedUserID, err := normaliseContextUUID(userID, "user id")
	if err != nil {
		return err
	}
	normalisedOrganisationID, err := normaliseContextUUID(organisationID, "organisation id")
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		SELECT pg_catalog.set_config($1, $2, true),
		       pg_catalog.set_config($3, $4, true)
	`, userContextSetting, normalisedUserID, organisationContextSetting, normalisedOrganisationID); err != nil {
		return fmt.Errorf("set organisation context: %w", err)
	}
	return nil
}

func normaliseContextUUID(raw, what string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if !contextUUIDPattern.MatchString(trimmed) {
		return "", fmt.Errorf("%s must be a valid UUID", what)
	}
	return strings.ToLower(trimmed), nil
}
