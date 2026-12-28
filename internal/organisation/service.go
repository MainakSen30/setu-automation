package organisation

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Service implements organisation creation, listing and request-scoped
// membership validation against PostgreSQL.
type Service struct {
	db *pgxpool.Pool
}

// NewService constructs an organisation service using an existing pool.
func NewService(db *pgxpool.Pool) (*Service, error) {
	if db == nil {
		return nil, errors.New("database pool is required")
	}
	return &Service{db: db}, nil
}

// Create inserts an organisation and its initial active owner membership in
// one transaction. The deferred ownership trigger runs at commit, so the
// organisation cannot exist without its owner.
func (s *Service) Create(ctx context.Context, userID string, input CreateInput) (CreateResult, error) {
	name, err := normaliseName(input.Name)
	if err != nil {
		return CreateResult{}, err
	}
	slug, err := canonicaliseSlug(input.Slug)
	if err != nil {
		return CreateResult{}, err
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return CreateResult{}, fmt.Errorf("begin organisation transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var result CreateResult
	var role string
	err = tx.QueryRow(ctx, `
		INSERT INTO organisations (name, slug)
		VALUES ($1, $2)
		RETURNING id::text, name, slug, status
	`, name, slug).Scan(
		&result.Organisation.ID,
		&result.Organisation.Name,
		&result.Organisation.Slug,
		&result.Organisation.Status,
	)
	if err != nil {
		if isUniqueViolation(err, "organisations_slug_key") {
			return CreateResult{}, ErrSlugTaken
		}
		return CreateResult{}, fmt.Errorf("insert organisation: %w", err)
	}

	err = tx.QueryRow(ctx, `
		INSERT INTO organisation_memberships (organisation_id, user_id, role, status)
		VALUES ($1, $2, 'owner', 'active')
		RETURNING id::text, role, status
	`, result.Organisation.ID, userID).Scan(
		&result.Membership.ID,
		&role,
		&result.Membership.Status,
	)
	if err != nil {
		return CreateResult{}, fmt.Errorf("insert owner membership: %w", err)
	}
	result.Membership.Role = Role(role)

	if err := tx.Commit(ctx); err != nil {
		if isUniqueViolation(err, "organisations_slug_key") {
			return CreateResult{}, ErrSlugTaken
		}
		return CreateResult{}, fmt.Errorf("commit organisation: %w", err)
	}
	return result, nil
}

// ListForUser returns only active organisations in which the user has an
// active membership, in deterministic order. It uses a single joined query.
func (s *Service) ListForUser(ctx context.Context, userID string) ([]Listing, error) {
	rows, err := s.db.Query(ctx, `
		SELECT o.id::text, o.name, o.slug, o.status,
		       m.id::text, m.role, m.status
		FROM organisation_memberships m
		JOIN organisations o ON o.id = m.organisation_id
		WHERE m.user_id = $1
		  AND m.status = 'active'
		  AND o.status = 'active'
		ORDER BY o.created_at, o.id
	`, userID)
	if err != nil {
		return nil, fmt.Errorf("list organisations: %w", err)
	}
	defer rows.Close()

	items := make([]Listing, 0)
	for rows.Next() {
		var item Listing
		var role string
		if err := rows.Scan(
			&item.Organisation.ID,
			&item.Organisation.Name,
			&item.Organisation.Slug,
			&item.Organisation.Status,
			&item.Membership.ID,
			&role,
			&item.Membership.Status,
		); err != nil {
			return nil, fmt.Errorf("scan organisation: %w", err)
		}
		item.Membership.Role = Role(role)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate organisations: %w", err)
	}
	return items, nil
}

// ResolveContext validates the supplied organisation ID and resolves an active
// membership in an active organisation for the authenticated user. Unknown,
// inactive and other-user organisations all return ErrAccessDenied.
func (s *Service) ResolveContext(ctx context.Context, userID, rawOrganisationID string) (Context, error) {
	raw := strings.TrimSpace(rawOrganisationID)
	if raw == "" {
		return Context{}, validationError("organisation id is required")
	}
	if !uuidPattern.MatchString(raw) {
		return Context{}, validationError("organisation id is invalid")
	}
	organisationID := strings.ToLower(raw)

	var result Context
	var role string
	err := s.db.QueryRow(ctx, `
		SELECT o.id::text, o.name, o.slug, o.status,
		       m.id::text, m.role, m.status
		FROM organisations o
		JOIN organisation_memberships m ON m.organisation_id = o.id
		WHERE o.id = $1
		  AND m.user_id = $2
		  AND o.status = 'active'
		  AND m.status = 'active'
	`, organisationID, userID).Scan(
		&result.Organisation.ID,
		&result.Organisation.Name,
		&result.Organisation.Slug,
		&result.Organisation.Status,
		&result.Membership.ID,
		&role,
		&result.Membership.Status,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return Context{}, ErrAccessDenied
	}
	if err != nil {
		return Context{}, fmt.Errorf("resolve organisation context: %w", err)
	}
	result.UserID = userID
	result.Membership.Role = Role(role)
	return result, nil
}

func isUniqueViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		return false
	}
	return constraint == "" || pgErr.ConstraintName == constraint
}
