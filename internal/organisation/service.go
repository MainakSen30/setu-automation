package organisation

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/setu/internal/platform/database"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Option configures optional organisation service behaviour.
type Option func(*Service)

// WithInvitationTTL sets the lifetime of newly created invitations.
func WithInvitationTTL(ttl time.Duration) Option {
	return func(s *Service) { s.invitationTTL = ttl }
}

// WithInvitationSender sets the invitation delivery boundary used by the worker.
func WithInvitationSender(sender InvitationSender) Option {
	return func(s *Service) {
		if sender != nil {
			s.invitationSender = sender
		}
	}
}

// WithOutboxKeyring supplies the versioned AES-256-GCM keyring used to encrypt
// invitation tokens before they are persisted in the outbox.
func WithOutboxKeyring(keyring *Keyring) Option {
	return func(s *Service) { s.outboxKeyring = keyring }
}

// Service implements organisation lifecycle, membership management and
// invitations against PostgreSQL.
type Service struct {
	db               *pgxpool.Pool
	invitationTTL    time.Duration
	invitationSender InvitationSender
	outboxKeyring    *Keyring
}

// NewService constructs an organisation service using an existing pool.
func NewService(db *pgxpool.Pool, opts ...Option) (*Service, error) {
	if db == nil {
		return nil, errors.New("database pool is required")
	}
	svc := &Service{
		db:               db,
		invitationTTL:    DefaultInvitationTTL,
		invitationSender: UnavailableInvitationSender{},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(svc)
		}
	}
	if err := validateInvitationTTL(svc.invitationTTL); err != nil {
		return nil, err
	}
	return svc, nil
}

// Create inserts an organisation and its initial active owner membership in
// one transaction under the global user context. The SECURITY DEFINER creation
// function performs both inserts atomically and the deferred ownership trigger
// verifies the invariant at commit.
func (s *Service) Create(ctx context.Context, userID string, input CreateInput) (CreateResult, error) {
	name, err := normaliseName(input.Name)
	if err != nil {
		return CreateResult{}, err
	}
	slug, err := canonicaliseSlug(input.Slug)
	if err != nil {
		return CreateResult{}, err
	}

	var result CreateResult
	err = database.WithUserContext(ctx, s.db, userID, func(tx pgx.Tx) error {
		var role string
		err := tx.QueryRow(ctx, `
			SELECT organisation_id::text,
			       organisation_name,
			       organisation_slug,
			       organisation_status,
			       membership_id::text,
			       membership_role,
			       membership_status
			FROM public.setu_create_organisation($1, $2)
		`, name, slug).Scan(
			&result.Organisation.ID,
			&result.Organisation.Name,
			&result.Organisation.Slug,
			&result.Organisation.Status,
			&result.Membership.ID,
			&role,
			&result.Membership.Status,
		)
		if err != nil {
			return err
		}
		result.Membership.Role = Role(role)
		return nil
	})
	if err != nil {
		if isUniqueViolation(err, "organisations_slug_key") {
			return CreateResult{}, ErrSlugTaken
		}
		return CreateResult{}, fmt.Errorf("create organisation: %w", err)
	}
	return result, nil
}

// ListForUser returns only active organisations in which the user has an
// active membership, in deterministic order, inside a user-scoped transaction.
func (s *Service) ListForUser(ctx context.Context, userID string) ([]Listing, error) {
	items := make([]Listing, 0)
	err := database.WithUserContext(ctx, s.db, userID, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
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
			return fmt.Errorf("list organisations: %w", err)
		}
		defer rows.Close()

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
				return fmt.Errorf("scan organisation: %w", err)
			}
			item.Membership.Role = Role(role)
			items = append(items, item)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("iterate organisations: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list organisations: %w", err)
	}
	return items, nil
}

// ResolveContext validates the supplied organisation ID and resolves an active
// membership in an active organisation for the authenticated user. It starts
// in global user context, validates the membership, then switches to the
// organisation context before committing. Unknown, inactive and other-user
// organisations all return ErrAccessDenied.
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
	err := database.WithUserContext(ctx, s.db, userID, func(tx pgx.Tx) error {
		var role string
		err := tx.QueryRow(ctx, `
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
			return ErrAccessDenied
		}
		if err != nil {
			return fmt.Errorf("resolve organisation context: %w", err)
		}
		if err := database.SetOrganisationContext(ctx, tx, userID, organisationID); err != nil {
			return fmt.Errorf("set organisation context: %w", err)
		}
		result.UserID = userID
		result.Membership.Role = Role(role)
		return nil
	})
	if err != nil {
		if errors.Is(err, ErrAccessDenied) {
			return Context{}, ErrAccessDenied
		}
		return Context{}, err
	}
	return result, nil
}

func isUniqueViolation(err error, constraint string) bool {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		return false
	}
	return constraint == "" || pgErr.ConstraintName == constraint
}
