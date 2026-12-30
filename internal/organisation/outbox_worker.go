package organisation

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// DeliveryError lets an InvitationSender classify failures without leaking
// provider or recipient details into outbox state or logs.
type DeliveryError struct {
	Class     string
	Retryable bool
}

func (e *DeliveryError) Error() string { return "invitation delivery failed: " + e.Class }

// IdempotentInvitationSender is an optional capability for senders that can
// deduplicate using the outbox's stable idempotency_key and return a provider
// message identifier.
type IdempotentInvitationSender interface {
	SendInvitationWithKey(ctx context.Context, msg InvitationEmail, idempotencyKey string) (string, error)
}

type claimedOutboxRow struct {
	outboxID         string
	invitationID     string
	organisationID   string
	organisationName string
	email            string
	role             string
	expiresAt        time.Time
	createdAt        time.Time
	tokenHash        []byte
	keyVersion       string
	encryptedPayload []byte
	idempotencyKey   string
	claimToken       string
	attempts         int
	maxAttempts      int
}

func (r claimedOutboxRow) aad() (AAD, error) {
	if len(r.tokenHash) != 32 {
		return AAD{}, ErrOutboxPayloadInvalid
	}
	var hash [32]byte
	copy(hash[:], r.tokenHash)
	return AAD{
		KeyVersion:     r.keyVersion,
		OutboxID:       r.outboxID,
		InvitationID:   r.invitationID,
		OrganisationID: r.organisationID,
		TokenHash:      hash,
		Email:          r.email,
		Role:           r.role,
		CreatedAt:      r.createdAt,
		ExpiresAt:      r.expiresAt,
	}, nil
}

// OutboxWorker delivers committed encrypted invitation outbox rows in the
// background. It uses only the dedicated setu_worker definer functions and
// never reads tenant tables directly.
type OutboxWorker struct {
	pool    *pgxpool.Pool
	keyring *Keyring
	sender  InvitationSender
	cfg     WorkerConfig
	log     *slog.Logger
}

// NewOutboxWorker creates a worker with a validated keyring, sender and pool.
func NewOutboxWorker(pool *pgxpool.Pool, keyring *Keyring, sender InvitationSender, cfg WorkerConfig, logger *slog.Logger) (*OutboxWorker, error) {
	if pool == nil {
		return nil, errors.New("database pool is required")
	}
	if keyring == nil {
		return nil, errors.New("outbox keyring is required")
	}
	if sender == nil {
		sender = UnavailableInvitationSender{}
	}
	if cfg.Concurrency == 0 {
		cfg.Concurrency = defaultConcurrency
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.WorkerID == "" {
		host, err := os.Hostname()
		if err != nil {
			host = "unknown"
		}
		cfg.WorkerID = fmt.Sprintf("%s-%d", strings.ToLower(host), os.Getpid())
		if len(cfg.WorkerID) > 128 {
			cfg.WorkerID = cfg.WorkerID[:128]
		}
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &OutboxWorker{pool: pool, keyring: keyring, sender: sender, cfg: cfg, log: logger}, nil
}

// Run polls and delivers outbox rows until ctx is cancelled. Shutdown releases
// active leases without consuming attempts where possible.
func (w *OutboxWorker) Run(ctx context.Context) error {
	for {
		processed, err := w.ProcessBatch(ctx)
		if err != nil && ctx.Err() == nil {
			w.log.Error("invitation outbox batch failed", "error", err)
		}
		interval := w.cfg.IdleInterval
		if processed > 0 {
			interval = w.cfg.PollInterval
		}
		if jitterMax := interval / 10; jitterMax > 0 {
			if n, err := rand.Int(rand.Reader, big.NewInt(int64(jitterMax))); err == nil {
				interval += time.Duration(n.Int64())
			}
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return nil
		case <-timer.C:
		}
	}
}

// ProcessBatch claims up to BatchSize due rows and processes each one. It
// returns the number of rows claimed so Run can adapt its poll interval.
func (w *OutboxWorker) ProcessBatch(ctx context.Context) (int, error) {
	rows, err := w.pool.Query(ctx, `
		SELECT outbox_id::text, invitation_id::text, organisation_id::text,
		       organisation_name, email, role, expires_at, created_at,
		       token_hash, key_version, encrypted_payload, idempotency_key,
		       claim_token::text, attempts, max_attempts
		FROM public.setu_claim_invitation_outbox($1, $2, $3)
	`, w.cfg.BatchSize, w.cfg.LeaseSeconds, w.cfg.WorkerID)
	if err != nil {
		return 0, fmt.Errorf("claim invitation outbox: %w", err)
	}
	defer rows.Close()

	claimed := make([]claimedOutboxRow, 0, w.cfg.BatchSize)
	for rows.Next() {
		var row claimedOutboxRow
		if err := rows.Scan(
			&row.outboxID, &row.invitationID, &row.organisationID,
			&row.organisationName, &row.email, &row.role, &row.expiresAt, &row.createdAt,
			&row.tokenHash, &row.keyVersion, &row.encryptedPayload, &row.idempotencyKey,
			&row.claimToken, &row.attempts, &row.maxAttempts,
		); err != nil {
			return 0, fmt.Errorf("scan claimed outbox row: %w", err)
		}
		claimed = append(claimed, row)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate claimed outbox rows: %w", err)
	}
	rows.Close()

	// Bounded parallel delivery: each claim is fenced by its own claim token,
	// so concurrent processing of distinct rows is safe. Provider calls run
	// under the batch context; cancellation releases leases without consuming
	// attempts.
	limit := w.cfg.Concurrency
	if limit > len(claimed) {
		limit = len(claimed)
	}
	if limit < 1 {
		limit = 1
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for _, row := range claimed {
		wg.Add(1)
		go func(row claimedOutboxRow) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				// No slot acquired; processClaimed still releases the lease.
			}
			w.processClaimed(ctx, row)
		}(row)
	}
	wg.Wait()
	return len(claimed), nil
}

func (w *OutboxWorker) processClaimed(ctx context.Context, row claimedOutboxRow) {
	// A cancelled context releases the lease without consuming an attempt; do
	// not start any provider call during shutdown.
	if err := ctx.Err(); err != nil {
		w.release(ctx, row)
		return
	}

	aad, err := row.aad()
	if err != nil {
		w.fail(ctx, row, "payload_invalid", false)
		return
	}
	token, err := DecryptInvitationToken(w.keyring, aad, row.keyVersion, row.encryptedPayload)
	if err != nil {
		if errors.Is(err, ErrOutboxKeyUnavailable) {
			w.fail(ctx, row, "key_unavailable", false)
		} else {
			w.fail(ctx, row, "payload_invalid", false)
		}
		return
	}

	var valid bool
	if err := w.pool.QueryRow(ctx,
		"SELECT public.setu_worker_validate_delivery($1, $2)",
		row.outboxID, row.claimToken,
	).Scan(&valid); err != nil {
		w.fail(ctx, row, "transient", true)
		return
	}
	if !valid {
		return // Row was cancelled or reclaimed; never deliver.
	}

	sendCtx, cancel := context.WithTimeout(ctx, providerTimeout)
	defer cancel()

	msg := InvitationEmail{
		To:               row.email,
		OrganisationName: row.organisationName,
		Role:             row.role,
		Token:            token,
		ExpiresAt:        row.expiresAt,
	}
	var providerMessageID string
	if idempotent, ok := w.sender.(IdempotentInvitationSender); ok {
		providerMessageID, err = idempotent.SendInvitationWithKey(sendCtx, msg, row.idempotencyKey)
	} else {
		err = w.sender.SendInvitation(sendCtx, msg)
		if err == nil {
			providerMessageID = fmt.Sprintf("invitation-outbox:%s:%d", row.outboxID, row.attempts)
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			w.release(ctx, row)
			return
		}
		class, retryable := classifyDeliveryError(err)
		w.fail(ctx, row, class, retryable)
		return
	}
	if strings.TrimSpace(providerMessageID) == "" {
		providerMessageID = fmt.Sprintf("invitation-outbox:%s:%d", row.outboxID, row.attempts)
	}
	if len(providerMessageID) > 256 {
		providerMessageID = providerMessageID[:256]
	}

	var updated bool
	if err := w.pool.QueryRow(ctx,
		"SELECT public.setu_complete_invitation_outbox($1, $2, $3)",
		row.outboxID, row.claimToken, providerMessageID,
	).Scan(&updated); err != nil {
		w.log.Error("complete invitation outbox failed", "error_class", "transient")
		return
	}
}

func classifyDeliveryError(err error) (string, bool) {
	var delivery *DeliveryError
	if errors.As(err, &delivery) {
		switch delivery.Class {
		case "transient", "rate_limited", "timeout", "auth", "invalid_recipient", "permanent":
			return delivery.Class, delivery.Retryable && delivery.Class != "auth" &&
				delivery.Class != "invalid_recipient" && delivery.Class != "permanent"
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout", true
	}
	return "transient", true
}

func backoffSeconds(attempts int) int {
	delay := 30
	for i := 1; i < attempts && delay < 3600; i++ {
		delay *= 2
	}
	if delay > 3600 {
		delay = 3600
	}
	// Up to 25% jitter avoids synchronised retry storms.
	if n, err := rand.Int(rand.Reader, big.NewInt(int64(delay/4)+1)); err == nil {
		delay += int(n.Int64())
	}
	return delay
}

func (w *OutboxWorker) fail(ctx context.Context, row claimedOutboxRow, class string, retryable bool) {
	delay := 0
	if retryable {
		delay = backoffSeconds(row.attempts)
	}
	failCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var updated bool
	if err := w.pool.QueryRow(failCtx,
		"SELECT public.setu_fail_invitation_outbox($1, $2, $3, $4, $5)",
		row.outboxID, row.claimToken, class, retryable, delay,
	).Scan(&updated); err != nil {
		w.log.Error("record outbox failure failed", "error_class", class, "fenced", !updated)
	}
}

func (w *OutboxWorker) release(ctx context.Context, row claimedOutboxRow) {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var updated bool
	if err := w.pool.QueryRow(releaseCtx,
		"SELECT public.setu_release_invitation_outbox($1, $2)",
		row.outboxID, row.claimToken,
	).Scan(&updated); err != nil {
		w.log.Error("release outbox lease failed", "fenced", !updated)
	}
}
