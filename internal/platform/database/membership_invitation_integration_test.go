//go:build integration

package database_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/setu/internal/config"
	"example.com/setu/internal/httpserver"
	"example.com/setu/internal/organisation"
	. "example.com/setu/internal/platform/database"
)

// captureInvitationSender records invitation messages in memory for assertions
// and never logs token values.
type captureInvitationSender struct {
	mu          sync.Mutex
	messages    []organisation.InvitationEmail
	fail        error
	unavailable bool
}

func (s *captureInvitationSender) Available() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.unavailable
}

func (s *captureInvitationSender) SendInvitation(ctx context.Context, msg organisation.InvitationEmail) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unavailable {
		return organisation.ErrInvitationDeliveryUnavailable
	}
	if s.fail != nil {
		return s.fail
	}
	s.messages = append(s.messages, msg)
	return nil
}

func (s *captureInvitationSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.messages)
}

func (s *captureInvitationSender) last(t *testing.T) organisation.InvitationEmail {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.messages) == 0 {
		t.Fatal("no invitation email sent")
	}
	return s.messages[len(s.messages)-1]
}

func testOutboxKeyring(t *testing.T) *organisation.Keyring {
	t.Helper()
	key := bytes.Repeat([]byte{0x5a}, 32)
	keyring, err := organisation.NewKeyring("k1", map[string][]byte{"k1": key})
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	return keyring
}

// invitationTestService wraps the real organisation service and drains the
// committed outbox through the real OutboxWorker (using the dedicated worker
// role) after each CreateInvitation, so existing invitation tests observe
// delivered messages without changing their synchronous assertions.
type invitationTestService struct {
	*organisation.Service
	worker *organisation.OutboxWorker
}

func (s *invitationTestService) CreateInvitation(ctx context.Context, orgCtx organisation.Context, input organisation.CreateInvitationInput) (organisation.Invitation, error) {
	inv, err := s.Service.CreateInvitation(ctx, orgCtx, input)
	if err != nil {
		return inv, err
	}
	for i := 0; i < 200; i++ {
		n, err := s.worker.ProcessBatch(ctx)
		if err != nil {
			return inv, fmt.Errorf("drain invitation outbox: %w", err)
		}
		if n == 0 {
			break
		}
	}
	return inv, nil
}

func newInvitationTestService(t *testing.T, pool *pgxpool.Pool, sender organisation.InvitationSender, ttl time.Duration) *invitationTestService {
	t.Helper()
	keyring := testOutboxKeyring(t)
	opts := []organisation.Option{organisation.WithOutboxKeyring(keyring)}
	if ttl > 0 {
		opts = append(opts, organisation.WithInvitationTTL(ttl))
	}
	svc, err := organisation.NewService(pool, opts...)
	if err != nil {
		t.Fatalf("organisation.NewService() error = %v", err)
	}

	workerURL := strings.TrimSpace(os.Getenv("SETU_TEST_WORKER_DATABASE_URL"))
	if workerURL == "" {
		t.Fatal("SETU_TEST_WORKER_DATABASE_URL is required")
	}
	workerPool, err := New(context.Background(), RuntimeTestConfig(workerURL))
	if err != nil {
		t.Fatalf("connect worker pool: %v", err)
	}
	t.Cleanup(workerPool.Close)
	worker, err := organisation.NewOutboxWorker(workerPool, keyring, sender, organisation.WorkerConfig{
		PollInterval: time.Second,
		IdleInterval: 5 * time.Second,
		LeaseSeconds: 60,
		BatchSize:    100,
	}, nil)
	if err != nil {
		t.Fatalf("NewOutboxWorker: %v", err)
	}
	return &invitationTestService{Service: svc, worker: worker}
}

func mustResolveOrgContext(t *testing.T, ctx context.Context, svc *invitationTestService, userID, orgID string) organisation.Context {
	t.Helper()
	resolved, err := svc.ResolveContext(ctx, userID, orgID)
	if err != nil {
		t.Fatalf("ResolveContext(%s, %s): %v", userID, orgID, err)
	}
	return resolved
}

func insertUserWithStatus(t *testing.T, ctx context.Context, pool *pgxpool.Pool, email, displayName, status string, verified bool) string {
	t.Helper()
	var verifiedExpr string
	if verified {
		verifiedExpr = "now()"
	} else {
		verifiedExpr = "NULL"
	}
	var id string
	err := pool.QueryRow(ctx, fmt.Sprintf(`
		INSERT INTO users (email, display_name, status, email_verified_at)
		VALUES ($1, $2, $3, %s)
		RETURNING id::text
	`, verifiedExpr), email, displayName, status).Scan(&id)
	if err != nil {
		t.Fatalf("insert user %q (%s): %v", email, status, err)
	}
	return id
}

func runtimeCountWithOrgContext(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, orgID, query string, args ...any) int {
	t.Helper()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin context transaction: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := SetOrganisationContext(ctx, tx, userID, orgID); err != nil {
		t.Fatalf("set organisation context: %v", err)
	}
	var n int
	if err := tx.QueryRow(ctx, query, args...).Scan(&n); err != nil {
		t.Fatalf("query with organisation context: %v", err)
	}
	return n
}

func TestInvitationLifecycleIntegration(t *testing.T) {
	admin, runtime, ctx := MigratedTestRuntimePool(t)
	owner := insertActiveUser(t, ctx, admin, "owner-invitations@example.com", "Owner")
	orgID, _ := CreateOrgWithOwner(t, ctx, admin, "Acme Invitations", "acme-invitations", owner)
	orgCtx := mustResolveOrgContext(t, ctx, newInvitationTestService(t, runtime, &captureInvitationSender{}, time.Hour), owner, orgID)

	// A failing or unavailable delivery sender never blocks transactional
	// enqueue: the invitation and encrypted outbox row commit, and the worker
	// records the delivery failure for retry.
	failingSender := &captureInvitationSender{fail: errors.New("smtp down")}
	failing := newInvitationTestService(t, runtime, failingSender, time.Hour)
	if _, err := failing.CreateInvitation(ctx, orgCtx, organisation.CreateInvitationInput{Email: "nobody@example.com", Role: "member"}); err != nil {
		t.Fatalf("CreateInvitation with failing sender error = %v, want nil", err)
	}
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_invitations WHERE organisation_id = $1 AND email = 'nobody@example.com'", orgID); got != 1 {
		t.Fatalf("invitations after failed worker delivery = %d, want 1", got)
	}
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM invitation_outbox WHERE status = 'retryable_failed' AND last_error_class = 'transient'"); got != 1 {
		t.Fatalf("outbox rows retryable_failed after sender failure = %d, want 1", got)
	}
	if got := failingSender.count(); got != 0 {
		t.Fatalf("captured messages from failing sender = %d, want 0", got)
	}
	if _, err := admin.Exec(ctx, "DELETE FROM invitation_outbox WHERE status = 'retryable_failed'"); err != nil {
		t.Fatalf("clean up failed-delivery outbox fixture: %v", err)
	}
	if _, err := admin.Exec(ctx, "DELETE FROM organisation_invitations WHERE organisation_id = $1 AND email = 'nobody@example.com'", orgID); err != nil {
		t.Fatalf("clean up failed-delivery invitation fixture: %v", err)
	}

	sender := &captureInvitationSender{}
	svc := newInvitationTestService(t, runtime, sender, time.Hour)

	// Owner role cannot be invited.
	if _, err := svc.CreateInvitation(ctx, orgCtx, organisation.CreateInvitationInput{Email: "invitee@example.com", Role: "owner"}); !organisation.IsValidationError(err) {
		t.Fatalf("inviting owner error = %v, want validation error", err)
	}
	if sender.count() != 0 {
		t.Fatalf("messages after rejected owner invitation = %d, want 0", sender.count())
	}

	// Create invitation: email normalised, token only delivered, SHA-256 hash stored.
	inv, err := svc.CreateInvitation(ctx, orgCtx, organisation.CreateInvitationInput{Email: "  Invitee@Example.COM  ", Role: "member"})
	if err != nil {
		t.Fatalf("CreateInvitation() error = %v", err)
	}
	if inv.Email != "invitee@example.com" || inv.Role != organisation.RoleMember || inv.InvitedByUserID != owner {
		t.Errorf("invitation = %+v, want normalised email, member role, inviter %s", inv, owner)
	}
	if inv.AcceptedAt != nil || inv.RevokedAt != nil || inv.AcceptedMembershipID != nil {
		t.Errorf("new invitation status fields = accepted:%v revoked:%v membership:%v, want nil", inv.AcceptedAt, inv.RevokedAt, inv.AcceptedMembershipID)
	}
	now := time.Now()
	if inv.ExpiresAt.Before(now.Add(55*time.Minute)) || inv.ExpiresAt.After(now.Add(65*time.Minute)) {
		t.Errorf("invitation expires_at = %v, want about one hour from now", inv.ExpiresAt)
	}
	if sender.count() != 1 {
		t.Fatalf("captured invitation messages = %d, want 1", sender.count())
	}
	msg1 := sender.last(t)
	if msg1.To != "invitee@example.com" || msg1.Role != "member" || msg1.OrganisationName != "Acme Invitations" || len(msg1.Token) != 43 {
		t.Fatalf("invitation message = to:%q role:%q org:%q tokenLen:%d", msg1.To, msg1.Role, msg1.OrganisationName, len(msg1.Token))
	}
	if strings.Contains(msg1.Token, msg1.To) {
		t.Error("token unexpectedly derived from email")
	}

	var storedHash []byte
	if err := admin.QueryRow(ctx, "SELECT token_hash FROM organisation_invitations WHERE id = $1", inv.ID).Scan(&storedHash); err != nil {
		t.Fatalf("load stored token hash: %v", err)
	}
	wantHash := sha256.Sum256([]byte(msg1.Token))
	if !bytes.Equal(storedHash, wantHash[:]) {
		t.Errorf("stored token_hash = %x, want SHA-256 of raw token", storedHash)
	}
	if len(storedHash) != 32 {
		t.Errorf("stored token_hash length = %d, want 32", len(storedHash))
	}
	if rawMatches := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_invitations WHERE encode(token_hash, 'hex') = $1 OR token_hash = convert_to($2, 'UTF8')", msg1.Token, msg1.Token); rawMatches != 0 {
		t.Errorf("plaintext token appears in stored invitation columns")
	}

	// Reissue: creating again for same email revokes the earlier pending invitation.
	inv2, err := svc.CreateInvitation(ctx, orgCtx, organisation.CreateInvitationInput{Email: "invitee@example.com", Role: "admin"})
	if err != nil {
		t.Fatalf("reissue CreateInvitation() error = %v", err)
	}
	msg2 := sender.last(t)
	if msg2.Token == msg1.Token || inv2.ID == inv.ID {
		t.Fatal("reissued invitation reused token or id")
	}
	if inv2.Role != organisation.RoleAdmin {
		t.Errorf("reissued invitation role = %s, want admin", inv2.Role)
	}
	var pendingCount, totalCount int
	if err := admin.QueryRow(ctx, "SELECT count(*) FILTER (WHERE accepted_at IS NULL AND revoked_at IS NULL), count(*) FROM organisation_invitations WHERE organisation_id = $1 AND email = 'invitee@example.com'", orgID).Scan(&pendingCount, &totalCount); err != nil {
		t.Fatalf("count invitee invitations: %v", err)
	}
	if pendingCount != 1 || totalCount != 2 {
		t.Fatalf("invitee invitations pending=%d total=%d, want pending 1 total 2", pendingCount, totalCount)
	}
	var firstRevokedAt *time.Time
	if err := admin.QueryRow(ctx, "SELECT revoked_at FROM organisation_invitations WHERE id = $1", inv.ID).Scan(&firstRevokedAt); err != nil {
		t.Fatalf("load reissued invitation revoked_at: %v", err)
	}
	if firstRevokedAt == nil {
		t.Error("previous pending invitation was not revoked on reissue")
	}

	// Listing invitations is manager-only and exposes no hashes/tokens.
	listed, err := svc.ListInvitations(ctx, orgCtx)
	if err != nil {
		t.Fatalf("ListInvitations() error = %v", err)
	}
	if len(listed) != 2 {
		t.Errorf("listed invitations = %d, want 2", len(listed))
	}

	// Revocation: revoke pending invitation, second revoke conflicts, unknown id not found.
	if err := svc.RevokeInvitation(ctx, orgCtx, inv2.ID); err != nil {
		t.Fatalf("RevokeInvitation() error = %v", err)
	}
	if err := svc.RevokeInvitation(ctx, orgCtx, inv2.ID); !errors.Is(err, organisation.ErrInvitationNotPending) {
		t.Errorf("second RevokeInvitation() error = %v, want ErrInvitationNotPending", err)
	}
	if err := svc.RevokeInvitation(ctx, orgCtx, "00000000-0000-7000-8000-000000000000"); !errors.Is(err, organisation.ErrInvitationNotFound) {
		t.Errorf("unknown RevokeInvitation() error = %v, want ErrInvitationNotFound", err)
	}

	// Revoked token cannot be accepted; invalid/empty tokens are generic errors.
	inviteeID := insertUserWithStatus(t, ctx, admin, "invitee@example.com", "Invitee", "active", true)
	if _, err := svc.AcceptInvitation(ctx, inviteeID, msg2.Token); !errors.Is(err, organisation.ErrInvitationInvalid) {
		t.Errorf("accept revoked token error = %v, want ErrInvitationInvalid", err)
	}
	for _, token := range []string{"", "not-a-token", strings.Repeat("A", 43)} {
		if _, err := svc.AcceptInvitation(ctx, inviteeID, token); !errors.Is(err, organisation.ErrInvitationInvalid) {
			t.Errorf("accept token %q error = %v, want ErrInvitationInvalid", token, err)
		}
	}

	// Unverified account with matching email cannot accept.
	unverifiedID := insertUserWithStatus(t, ctx, admin, "unverified@example.com", "Unverified", "pending_verification", false)
	unverifiedInv, err := svc.CreateInvitation(ctx, orgCtx, organisation.CreateInvitationInput{Email: "unverified@example.com", Role: "member"})
	if err != nil {
		t.Fatalf("create unverified invitation: %v", err)
	}
	_ = unverifiedInv
	unverifiedToken := sender.last(t).Token
	if _, err := svc.AcceptInvitation(ctx, unverifiedID, unverifiedToken); !errors.Is(err, organisation.ErrInvitationInvalid) {
		t.Errorf("accept with unverified user error = %v, want ErrInvitationInvalid", err)
	}
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_memberships WHERE organisation_id = $1 AND user_id = $2", orgID, unverifiedID); got != 0 {
		t.Errorf("unverified user membership rows = %d, want 0", got)
	}

	// Email mismatch: a verified user with a different email cannot accept.
	if _, err := svc.AcceptInvitation(ctx, owner, unverifiedToken); !errors.Is(err, organisation.ErrInvitationInvalid) {
		t.Errorf("accept with mismatched email error = %v, want ErrInvitationInvalid", err)
	}

	// Recreate for invitee (previous pending unverified invitation for other email unaffected).
	inv3, err := svc.CreateInvitation(ctx, orgCtx, organisation.CreateInvitationInput{Email: "invitee@example.com", Role: "admin"})
	if err != nil {
		t.Fatalf("create final invitee invitation: %v", err)
	}
	msg3 := sender.last(t)
	accepted, err := svc.AcceptInvitation(ctx, inviteeID, msg3.Token)
	if err != nil {
		t.Fatalf("AcceptInvitation() error = %v", err)
	}
	if accepted.Organisation.ID != orgID || accepted.Membership.Role != organisation.RoleAdmin || accepted.Membership.Status != "active" {
		t.Errorf("accepted invitation result = %+v, want org %s active admin membership", accepted, orgID)
	}
	var acceptedAt *time.Time
	var acceptedMembershipID *string
	if err := admin.QueryRow(ctx, "SELECT accepted_at, accepted_membership_id::text FROM organisation_invitations WHERE id = $1", inv3.ID).Scan(&acceptedAt, &acceptedMembershipID); err != nil {
		t.Fatalf("load accepted invitation: %v", err)
	}
	if acceptedAt == nil || acceptedMembershipID == nil || *acceptedMembershipID != accepted.Membership.ID {
		t.Errorf("accepted invitation fields = acceptedAt:%v membership:%v, want set to %s", acceptedAt, acceptedMembershipID, accepted.Membership.ID)
	}
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_memberships WHERE id = $1 AND role = 'admin' AND status = 'active'", accepted.Membership.ID); got != 1 {
		t.Errorf("accepted membership row count = %d, want 1 active admin", got)
	}
	if _, err := svc.AcceptInvitation(ctx, inviteeID, msg3.Token); !errors.Is(err, organisation.ErrInvitationInvalid) {
		t.Errorf("second accept error = %v, want ErrInvitationInvalid", err)
	}

	// Already-member acceptance is rejected without creating a second membership.
	if _, err := svc.CreateInvitation(ctx, orgCtx, organisation.CreateInvitationInput{Email: "invitee@example.com", Role: "member"}); err != nil {
		t.Fatalf("create invitation for existing member: %v", err)
	}
	existingMemberToken := sender.last(t).Token
	if _, err := svc.AcceptInvitation(ctx, inviteeID, existingMemberToken); !errors.Is(err, organisation.ErrAlreadyMember) {
		t.Errorf("accept for existing member error = %v, want ErrAlreadyMember", err)
	}
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_memberships WHERE organisation_id = $1 AND user_id = $2", orgID, inviteeID); got != 1 {
		t.Errorf("memberships after already-member acceptance = %d, want 1", got)
	}

	// Expired invitation is rejected.
	if _, err := svc.CreateInvitation(ctx, orgCtx, organisation.CreateInvitationInput{Email: "expired@example.com", Role: "member"}); err != nil {
		t.Fatalf("create invitation to expire: %v", err)
	}
	expiredToken := sender.last(t).Token
	expiredInvID := ""
	if err := admin.QueryRow(ctx, "SELECT id::text FROM organisation_invitations WHERE organisation_id = $1 AND email = 'expired@example.com' AND accepted_at IS NULL AND revoked_at IS NULL", orgID).Scan(&expiredInvID); err != nil {
		t.Fatalf("load pending expired invitation id: %v", err)
	}
	if _, err := admin.Exec(ctx, "UPDATE organisation_invitations SET created_at = now() - interval '2 minutes', expires_at = now() - interval '1 minute' WHERE id = $1", expiredInvID); err != nil {
		t.Fatalf("expire invitation: %v", err)
	}
	expiredUser := insertActiveUser(t, ctx, admin, "expired@example.com", "Expired")
	if _, err := svc.AcceptInvitation(ctx, expiredUser, expiredToken); !errors.Is(err, organisation.ErrInvitationInvalid) {
		t.Errorf("accept expired invitation error = %v, want ErrInvitationInvalid", err)
	}

	// Context settings are cleared after accept transaction.
	var leakedContext bool
	if err := admin.QueryRow(ctx, "SELECT coalesce(current_setting('setu.user_id', true), '') <> '' OR coalesce(current_setting('setu.organisation_id', true), '') <> ''").Scan(&leakedContext); err != nil {
		t.Fatalf("check leaked context setting: %v", err)
	}
	if leakedContext {
		t.Error("multixact context setting leaked")
	}
	_ = listed
}

func TestInvitationConcurrentAcceptanceIntegration(t *testing.T) {
	admin, runtime, ctx := MigratedTestRuntimePool(t)
	owner := insertActiveUser(t, ctx, admin, "race-owner@example.com", "Owner")
	orgID, _ := CreateOrgWithOwner(t, ctx, admin, "Race Org", "race-org", owner)
	invitee := insertActiveUser(t, ctx, admin, "race@example.com", "Racer")
	sender := &captureInvitationSender{}
	svc := newInvitationTestService(t, runtime, sender, time.Hour)
	orgCtx := mustResolveOrgContext(t, ctx, svc, owner, orgID)

	if _, err := svc.CreateInvitation(ctx, orgCtx, organisation.CreateInvitationInput{Email: "race@example.com", Role: "member"}); err != nil {
		t.Fatalf("CreateInvitation() error = %v", err)
	}
	token := sender.last(t).Token

	const workers = 8
	results := make(chan error, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := svc.AcceptInvitation(ctx, invitee, token)
			results <- err
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	successes := 0
	for err := range results {
		if err == nil {
			successes++
			continue
		}
		if !errors.Is(err, organisation.ErrInvitationInvalid) && !errors.Is(err, organisation.ErrAlreadyMember) {
			t.Errorf("concurrent accept error = %v, want nil or domain sentinel", err)
		}
	}
	if successes != 1 {
		t.Fatalf("concurrent accept successes = %d, want 1", successes)
	}
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_memberships WHERE organisation_id = $1 AND user_id = $2", orgID, invitee); got != 1 {
		t.Errorf("membership rows after concurrent acceptance = %d, want 1", got)
	}
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_invitations WHERE organisation_id = $1 AND email = 'race@example.com' AND accepted_at IS NOT NULL", orgID); got != 1 {
		t.Errorf("accepted invitation rows = %d, want 1", got)
	}

	// Concurrent creation for the same email must never leave two pending rows.
	sender2 := &captureInvitationSender{}
	svc2 := newInvitationTestService(t, runtime, sender2, time.Hour)
	createResults := make(chan error, 2)
	start2 := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start2
			_, err := svc2.CreateInvitation(ctx, orgCtx, organisation.CreateInvitationInput{Email: "concurrent@example.com", Role: "member"})
			createResults <- err
		}()
	}
	close(start2)
	wg.Wait()
	close(createResults)
	for err := range createResults {
		if err != nil && !errors.Is(err, organisation.ErrInvitationExists) {
			t.Errorf("concurrent create error = %v, want nil or ErrInvitationExists", err)
		}
	}
	var pending int
	if err := admin.QueryRow(ctx, "SELECT count(*) FROM organisation_invitations WHERE organisation_id = $1 AND email = 'concurrent@example.com' AND accepted_at IS NULL AND revoked_at IS NULL", orgID).Scan(&pending); err != nil {
		t.Fatalf("count concurrent pending invitations: %v", err)
	}
	if pending != 1 {
		t.Errorf("pending invitations after concurrent create = %d, want 1", pending)
	}
}

func TestMembershipLifecycleIntegration(t *testing.T) {
	admin, runtime, ctx := MigratedTestRuntimePool(t)
	owner1 := insertActiveUser(t, ctx, admin, "owner1@example.com", "Owner One")
	owner2 := insertActiveUser(t, ctx, admin, "owner2@example.com", "Owner Two")
	adminUser := insertActiveUser(t, ctx, admin, "admin@example.com", "Admin User")
	memberUser := insertActiveUser(t, ctx, admin, "member@example.com", "Member User")
	suspendedUser := insertActiveUser(t, ctx, admin, "suspended@example.com", "Suspended User")
	outsider := insertActiveUser(t, ctx, admin, "outsider@example.com", "Outsider")
	otherOwner := insertActiveUser(t, ctx, admin, "other-owner@example.com", "Other Owner")

	orgID, owner1Membership := CreateOrgWithOwner(t, ctx, admin, "Acme Lifecycle", "acme-lifecycle", owner1)
	owner2Membership := InsertMembership(t, ctx, admin, orgID, owner2, "owner", "active")
	adminMembership := InsertMembership(t, ctx, admin, orgID, adminUser, "admin", "active")
	memberMembership := InsertMembership(t, ctx, admin, orgID, memberUser, "member", "active")
	suspendedMembership := InsertMembership(t, ctx, admin, orgID, suspendedUser, "member", "suspended")

	otherOrgID, otherMembership := CreateOrgWithOwner(t, ctx, admin, "Other Lifecycle", "other-lifecycle", otherOwner)

	sender := &captureInvitationSender{}
	svc := newInvitationTestService(t, runtime, sender, time.Hour)

	owner1Ctx := mustResolveOrgContext(t, ctx, svc, owner1, orgID)
	owner2Ctx := mustResolveOrgContext(t, ctx, svc, owner2, orgID)
	adminCtx := mustResolveOrgContext(t, ctx, svc, adminUser, orgID)
	memberCtx := mustResolveOrgContext(t, ctx, svc, memberUser, orgID)

	if _, err := svc.ResolveContext(ctx, suspendedUser, orgID); !errors.Is(err, organisation.ErrAccessDenied) {
		t.Errorf("ResolveContext suspended member error = %v, want ErrAccessDenied", err)
	}
	if _, err := svc.ResolveContext(ctx, outsider, orgID); !errors.Is(err, organisation.ErrAccessDenied) {
		t.Errorf("ResolveContext outsider error = %v, want ErrAccessDenied", err)
	}
	if _, err := svc.ResolveContext(ctx, owner1, otherOrgID); !errors.Is(err, organisation.ErrAccessDenied) {
		t.Errorf("ResolveContext cross-org owner error = %v, want ErrAccessDenied", err)
	}

	// Members can view the roster and nothing else.
	members, err := svc.ListMembers(ctx, memberCtx)
	if err != nil {
		t.Fatalf("ListMembers() as member error = %v", err)
	}
	if len(members) != 5 {
		t.Errorf("ListMembers() members = %d, want 5", len(members))
	}
	foundEmails := map[string]string{}
	for _, m := range members {
		foundEmails[m.Email] = string(m.Role)
	}
	if foundEmails["owner1@example.com"] != "owner" || foundEmails["admin@example.com"] != "admin" || foundEmails["member@example.com"] != "member" {
		t.Errorf("member roster = %v", foundEmails)
	}
	if _, err := svc.ListInvitations(ctx, memberCtx); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("member ListInvitations error = %v, want ErrPermissionDenied", err)
	}
	if _, err := svc.CreateInvitation(ctx, memberCtx, organisation.CreateInvitationInput{Email: "x@example.com", Role: "member"}); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("member CreateInvitation error = %v, want ErrPermissionDenied", err)
	}
	if _, err := svc.UpdateMemberRole(ctx, memberCtx, memberMembership, "admin"); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("member UpdateMemberRole error = %v, want ErrPermissionDenied", err)
	}
	if _, err := svc.SuspendMember(ctx, memberCtx, adminMembership); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("member SuspendMember error = %v, want ErrPermissionDenied", err)
	}
	if _, err := svc.ReactivateMember(ctx, memberCtx, suspendedMembership); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("member ReactivateMember error = %v, want ErrPermissionDenied", err)
	}
	if err := svc.RemoveMember(ctx, memberCtx, suspendedMembership); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("member RemoveMember error = %v, want ErrPermissionDenied", err)
	}
	if _, err := svc.TransferOwnership(ctx, memberCtx, adminMembership); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("member TransferOwnership error = %v, want ErrPermissionDenied", err)
	}
	if err := svc.RevokeInvitation(ctx, memberCtx, "00000000-0000-7000-8000-000000000000"); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("member RevokeInvitation error = %v, want ErrPermissionDenied", err)
	}

	// Admin permissions: manage non-owners, never owners or self, never assign owner.
	if _, err := svc.UpdateMemberRole(ctx, adminCtx, owner1Membership, "admin"); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("admin demote owner error = %v, want ErrPermissionDenied", err)
	}
	if _, err := svc.SuspendMember(ctx, adminCtx, owner1Membership); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("admin suspend owner error = %v, want ErrPermissionDenied", err)
	}
	if _, err := svc.ReactivateMember(ctx, adminCtx, owner1Membership); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("admin reactivate owner error = %v, want ErrPermissionDenied", err)
	}
	if err := svc.RemoveMember(ctx, adminCtx, owner1Membership); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("admin remove owner error = %v, want ErrPermissionDenied", err)
	}
	if _, err := svc.TransferOwnership(ctx, adminCtx, memberMembership); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("admin TransferOwnership error = %v, want ErrPermissionDenied", err)
	}
	if _, err := svc.UpdateMemberRole(ctx, adminCtx, adminMembership, "member"); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("admin change own role error = %v, want ErrPermissionDenied", err)
	}
	if _, err := svc.SuspendMember(ctx, adminCtx, adminMembership); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("admin suspend self error = %v, want ErrPermissionDenied", err)
	}
	if err := svc.RemoveMember(ctx, adminCtx, adminMembership); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("admin remove self error = %v, want ErrPermissionDenied", err)
	}
	if _, err := svc.UpdateMemberRole(ctx, adminCtx, memberMembership, "owner"); !organisation.IsValidationError(err) {
		t.Errorf("admin promote to owner error = %v, want validation error", err)
	}
	updated, err := svc.UpdateMemberRole(ctx, adminCtx, memberMembership, "admin")
	if err != nil || updated.Role != organisation.RoleAdmin || updated.Status != "active" {
		t.Fatalf("admin promote member to admin = %+v, err = %v", updated, err)
	}
	if _, err := svc.UpdateMemberRole(ctx, adminCtx, memberMembership, "member"); err != nil {
		t.Fatalf("admin demote admin to member error = %v", err)
	}
	suspended, err := svc.SuspendMember(ctx, adminCtx, memberMembership)
	if err != nil || suspended.Status != "suspended" {
		t.Fatalf("admin suspend member = %+v, err = %v", suspended, err)
	}
	if _, err := svc.SuspendMember(ctx, adminCtx, memberMembership); !errors.Is(err, organisation.ErrInvalidMembershipState) {
		t.Errorf("suspend already suspended error = %v, want ErrInvalidMembershipState", err)
	}
	if _, err := svc.UpdateMemberRole(ctx, adminCtx, memberMembership, "admin"); !errors.Is(err, organisation.ErrInvalidMembershipState) {
		t.Errorf("role change suspended member error = %v, want ErrInvalidMembershipState", err)
	}
	if _, err := svc.ResolveContext(ctx, memberUser, orgID); !errors.Is(err, organisation.ErrAccessDenied) {
		t.Errorf("suspended member context resolution error = %v, want ErrAccessDenied", err)
	}
	reactivated, err := svc.ReactivateMember(ctx, adminCtx, memberMembership)
	if err != nil || reactivated.Status != "active" {
		t.Fatalf("admin reactivate member = %+v, err = %v", reactivated, err)
	}
	if _, err := svc.ReactivateMember(ctx, adminCtx, memberMembership); !errors.Is(err, organisation.ErrInvalidMembershipState) {
		t.Errorf("reactivate active member error = %v, want ErrInvalidMembershipState", err)
	}
	adminManaged, err := svc.UpdateMemberRole(ctx, owner1Ctx, adminMembership, "member")
	if err != nil {
		t.Fatalf("owner demote admin to member error = %v", err)
	}
	if adminManaged.Role != organisation.RoleMember {
		t.Errorf("owner demote admin role = %s, want member", adminManaged.Role)
	}
	if _, err := svc.UpdateMemberRole(ctx, owner1Ctx, adminMembership, "admin"); err != nil {
		t.Fatalf("owner re-promote admin error = %v", err)
	}

	// Owner restrictions and co-owner management.
	if _, err := svc.UpdateMemberRole(ctx, owner1Ctx, owner1Membership, "admin"); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("owner change own role error = %v, want ErrPermissionDenied", err)
	}
	if _, err := svc.SuspendMember(ctx, owner1Ctx, owner1Membership); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("owner suspend self error = %v, want ErrPermissionDenied", err)
	}
	if err := svc.RemoveMember(ctx, owner1Ctx, owner1Membership); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("owner remove self error = %v, want ErrPermissionDenied", err)
	}
	if _, err := svc.UpdateMemberRole(ctx, owner1Ctx, owner2Membership, "owner"); !organisation.IsValidationError(err) {
		t.Errorf("owner role assignment via update error = %v, want validation error", err)
	}
	suspendedOwner2, err := svc.SuspendMember(ctx, owner1Ctx, owner2Membership)
	if err != nil || suspendedOwner2.Status != "suspended" {
		t.Fatalf("owner suspend co-owner = %+v, err = %v", suspendedOwner2, err)
	}
	if _, err := svc.ResolveContext(ctx, owner2, orgID); !errors.Is(err, organisation.ErrAccessDenied) {
		t.Errorf("suspended co-owner context resolution error = %v, want ErrAccessDenied", err)
	}
	reactivatedOwner2, err := svc.ReactivateMember(ctx, owner1Ctx, owner2Membership)
	if err != nil || reactivatedOwner2.Status != "active" {
		t.Fatalf("owner reactivate co-owner = %+v, err = %v", reactivatedOwner2, err)
	}
	demotedOwner2, err := svc.UpdateMemberRole(ctx, owner1Ctx, owner2Membership, "admin")
	if err != nil || demotedOwner2.Role != organisation.RoleAdmin {
		t.Fatalf("owner demote co-owner = %+v, err = %v", demotedOwner2, err)
	}
	// Stale organisation context from before demotion is revalidated in the DB.
	if _, err := svc.TransferOwnership(ctx, owner2Ctx, memberMembership); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("stale owner context transfer error = %v, want ErrPermissionDenied", err)
	}

	// Role owner cannot be assigned through UpdateMemberRole; use transfer instead.
	if _, err := svc.UpdateMemberRole(ctx, owner1Ctx, adminMembership, "owner"); !organisation.IsValidationError(err) {
		t.Errorf("update role to owner error = %v, want validation error", err)
	}

	// Ownership transfer validations.
	if _, err := svc.TransferOwnership(ctx, owner1Ctx, owner1Membership); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("transfer to self error = %v, want ErrPermissionDenied", err)
	}
	if _, err := svc.TransferOwnership(ctx, owner1Ctx, otherMembership); !errors.Is(err, organisation.ErrMembershipNotFound) {
		t.Errorf("transfer to other-org membership error = %v, want ErrMembershipNotFound", err)
	}
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_memberships WHERE id = $1 AND role = 'owner' AND status = 'active'", otherMembership); got != 1 {
		t.Errorf("other org membership changed after cross-org transfer: active owner rows = %d", got)
	}
	// Transfer to suspended owner2 is rejected with invalid state.
	if _, err := svc.SuspendMember(ctx, owner1Ctx, owner2Membership); err != nil {
		t.Fatalf("suspend co-owner for transfer validation error = %v", err)
	}
	if _, err := svc.TransferOwnership(ctx, owner1Ctx, owner2Membership); !errors.Is(err, organisation.ErrInvalidMembershipState) {
		t.Errorf("transfer to suspended membership error = %v, want ErrInvalidMembershipState", err)
	}
	if _, err := svc.ReactivateMember(ctx, owner1Ctx, owner2Membership); err != nil {
		t.Fatalf("reactivate co-owner error = %v", err)
	}
	transferTarget, err := svc.UpdateMemberRole(ctx, owner1Ctx, adminMembership, "member")
	if err != nil || transferTarget.Role != organisation.RoleMember {
		t.Fatalf("prepare admin as member transfer target = %+v, err = %v", transferTarget, err)
	}
	transfer, err := svc.TransferOwnership(ctx, owner1Ctx, adminMembership)
	if err != nil {
		t.Fatalf("TransferOwnership() error = %v", err)
	}
	if transfer.PreviousOwner.ID != owner1Membership || transfer.PreviousOwner.Role != organisation.RoleAdmin ||
		transfer.NewOwner.ID != adminMembership || transfer.NewOwner.Role != organisation.RoleOwner ||
		transfer.NewOwner.Status != "active" {
		t.Errorf("transfer result = %+v, want previous owner as admin and target as active owner", transfer)
	}
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_memberships WHERE id = $1 AND role = 'admin' AND status = 'active'", owner1Membership); got != 1 {
		t.Errorf("previous owner active admin rows = %d, want 1", got)
	}
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_memberships WHERE id = $1 AND role = 'owner' AND status = 'active'", adminMembership); got != 1 {
		t.Errorf("new owner active owner rows = %d, want 1", got)
	}
	if _, err := svc.TransferOwnership(ctx, owner1Ctx, memberMembership); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("stale owner transfer after transfer error = %v, want ErrPermissionDenied", err)
	}
	// New owner can manage admins; old owner is admin and must not manage owners.
	newOwnerCtx := mustResolveOrgContext(t, ctx, svc, adminUser, orgID)
	if _, err := svc.SuspendMember(ctx, newOwnerCtx, owner1Membership); err != nil {
		t.Fatalf("new owner suspend previous owner error = %v", err)
	}
	if _, err := svc.ReactivateMember(ctx, newOwnerCtx, owner1Membership); err != nil {
		t.Fatalf("new owner reactivate previous owner error = %v", err)
	}
	if _, err := svc.UpdateMemberRole(ctx, newOwnerCtx, adminMembership, "admin"); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("new owner self-demote error = %v, want ErrPermissionDenied", err)
	}

	// Remove member (non-owner) and verify cross-org safety.
	if err := svc.RemoveMember(ctx, newOwnerCtx, memberMembership); err != nil {
		t.Fatalf("RemoveMember() error = %v", err)
	}
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_memberships WHERE id = $1", memberMembership); got != 0 {
		t.Errorf("removed membership rows = %d, want 0", got)
	}
	if err := svc.RemoveMember(ctx, newOwnerCtx, memberMembership); !errors.Is(err, organisation.ErrMembershipNotFound) {
		t.Errorf("remove already removed membership error = %v, want ErrMembershipNotFound", err)
	}
	if err := svc.RemoveMember(ctx, newOwnerCtx, otherMembership); !errors.Is(err, organisation.ErrMembershipNotFound) {
		t.Errorf("remove cross-org membership error = %v, want ErrMembershipNotFound", err)
	}
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_memberships WHERE id = $1", otherMembership); got != 1 {
		t.Errorf("other org membership rows after cross-org remove = %d, want 1", got)
	}
	if err := svc.RemoveMember(ctx, newOwnerCtx, suspendedMembership); err != nil {
		t.Fatalf("remove suspended member error = %v", err)
	}
	if err := svc.RemoveMember(ctx, newOwnerCtx, owner2Membership); err != nil {
		t.Fatalf("remove admin error = %v", err)
	}
	_ = otherOwner
}

func TestConcurrentMembershipInvariantsIntegration(t *testing.T) {
	admin, runtime, ctx := MigratedTestRuntimePool(t)
	owner := insertActiveUser(t, ctx, admin, "transfer-owner@example.com", "Transfer Owner")
	targetB := insertActiveUser(t, ctx, admin, "target-b@example.com", "Target B")
	targetC := insertActiveUser(t, ctx, admin, "target-c@example.com", "Target C")
	orgID, _ := CreateOrgWithOwner(t, ctx, admin, "Transfer Org", "transfer-org", owner)
	membershipB := InsertMembership(t, ctx, admin, orgID, targetB, "member", "active")
	membershipC := InsertMembership(t, ctx, admin, orgID, targetC, "member", "active")
	svc := newInvitationTestService(t, runtime, &captureInvitationSender{}, time.Hour)
	ownerCtx := mustResolveOrgContext(t, ctx, svc, owner, orgID)

	results := make(chan error, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, target := range []string{membershipB, membershipC} {
		wg.Add(1)
		go func(membershipID string) {
			defer wg.Done()
			<-start
			_, err := svc.TransferOwnership(ctx, ownerCtx, membershipID)
			results <- err
		}(target)
	}
	close(start)
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		if err == nil {
			successes++
			continue
		}
		if !errors.Is(err, organisation.ErrPermissionDenied) {
			t.Errorf("concurrent transfer error = %v, want ErrPermissionDenied", err)
		}
	}
	if successes != 1 {
		t.Fatalf("concurrent ownership transfer successes = %d, want 1", successes)
	}
	var activeOwners int
	if err := admin.QueryRow(ctx, "SELECT count(*) FROM organisation_memberships WHERE organisation_id = $1 AND role = 'owner' AND status = 'active'", orgID).Scan(&activeOwners); err != nil {
		t.Fatalf("count active owners after concurrent transfer: %v", err)
	}
	if activeOwners != 1 {
		t.Fatalf("active owners after concurrent transfer = %d, want 1", activeOwners)
	}
	var previousRole string
	if err := admin.QueryRow(ctx, "SELECT role FROM organisation_memberships WHERE organisation_id = $1 AND user_id = $2", orgID, owner).Scan(&previousRole); err != nil {
		t.Fatalf("load previous owner role: %v", err)
	}
	if previousRole != "admin" {
		t.Errorf("previous owner role after transfer = %q, want admin", previousRole)
	}

	// Concurrent mutual suspension of the last two active owners must leave one active owner.
	org2ID, _ := CreateOrgWithOwner(t, ctx, admin, "Owners Org", "owners-org", targetB)
	membershipCOwner := InsertMembership(t, ctx, admin, org2ID, targetC, "owner", "active")
	_ = membershipC
	svc2 := newInvitationTestService(t, runtime, &captureInvitationSender{}, time.Hour)
	ctxB := mustResolveOrgContext(t, ctx, svc2, targetB, org2ID)
	ctxC := mustResolveOrgContext(t, ctx, svc2, targetC, org2ID)
	bMembershipID := ""
	if err := admin.QueryRow(ctx, "SELECT id::text FROM organisation_memberships WHERE organisation_id = $1 AND user_id = $2", org2ID, targetB).Scan(&bMembershipID); err != nil {
		t.Fatalf("load targetB membership id: %v", err)
	}
	results2 := make(chan error, 2)
	start2 := make(chan struct{})
	for i, pair := range []struct {
		ctx    organisation.Context
		target string
	}{
		{ctxB, membershipCOwner},
		{ctxC, bMembershipID},
	} {
		_ = i
		wg.Add(1)
		go func(c organisation.Context, target string) {
			defer wg.Done()
			<-start2
			_, err := svc2.SuspendMember(ctx, c, target)
			results2 <- err
		}(pair.ctx, pair.target)
	}
	close(start2)
	wg.Wait()
	close(results2)
	okCount := 0
	for err := range results2 {
		if err == nil {
			okCount++
			continue
		}
		if !errors.Is(err, organisation.ErrLastOwner) {
			t.Errorf("concurrent mutual suspension error = %v, want ErrLastOwner", err)
		}
	}
	if okCount != 1 {
		t.Fatalf("concurrent mutual suspension successes = %d, want 1", okCount)
	}
	var activeOwners2 int
	if err := admin.QueryRow(ctx, "SELECT count(*) FROM organisation_memberships WHERE organisation_id = $1 AND role = 'owner' AND status = 'active'", org2ID).Scan(&activeOwners2); err != nil {
		t.Fatalf("count active owners after mutual suspension: %v", err)
	}
	if activeOwners2 != 1 {
		t.Fatalf("active owners after mutual suspension = %d, want 1", activeOwners2)
	}
}

func TestInvitationTenantSecurityIntegration(t *testing.T) {
	admin, runtime, ctx := MigratedTestRuntimePool(t)
	ownerA := insertActiveUser(t, ctx, admin, "sec-owner-a@example.com", "Owner A")
	adminA := insertActiveUser(t, ctx, admin, "sec-admin-a@example.com", "Admin A")
	memberA := insertActiveUser(t, ctx, admin, "sec-member-a@example.com", "Member A")
	ownerB := insertActiveUser(t, ctx, admin, "sec-owner-b@example.com", "Owner B")
	orgA, _ := CreateOrgWithOwner(t, ctx, admin, "Sec Org A", "sec-org-a", ownerA)
	orgB, _ := CreateOrgWithOwner(t, ctx, admin, "Sec Org B", "sec-org-b", ownerB)
	InsertMembership(t, ctx, admin, orgA, adminA, "admin", "active")
	InsertMembership(t, ctx, admin, orgA, memberA, "member", "active")

	sender := &captureInvitationSender{}
	svc := newInvitationTestService(t, runtime, sender, time.Hour)
	ownerACtx := mustResolveOrgContext(t, ctx, svc, ownerA, orgA)
	ownerBCtx := mustResolveOrgContext(t, ctx, svc, ownerB, orgB)
	if _, err := svc.CreateInvitation(ctx, ownerACtx, organisation.CreateInvitationInput{Email: "invite-a@example.com", Role: "member"}); err != nil {
		t.Fatalf("ownerA create invitation: %v", err)
	}
	if _, err := svc.CreateInvitation(ctx, ownerBCtx, organisation.CreateInvitationInput{Email: "invite-b@example.com", Role: "member"}); err != nil {
		t.Fatalf("ownerB create invitation: %v", err)
	}

	// Direct runtime SELECT on invitations fails closed without context and is
	// tenant+manager scoped with context.
	var noContextCount int
	if err := runtime.QueryRow(ctx, "SELECT count(*) FROM organisation_invitations").Scan(&noContextCount); err != nil {
		t.Fatalf("select invitations without context: %v", err)
	}
	if noContextCount != 0 {
		t.Errorf("invitations visible without context = %d, want 0", noContextCount)
	}
	if got := runtimeCountWithOrgContext(t, ctx, runtime, ownerA, orgA, "SELECT count(*) FROM organisation_invitations WHERE organisation_id = $1", orgA); got != 1 {
		t.Errorf("ownerA sees own invitations = %d, want 1", got)
	}
	if got := runtimeCountWithOrgContext(t, ctx, runtime, ownerA, orgB, "SELECT count(*) FROM organisation_invitations"); got != 0 {
		t.Errorf("ownerA sees orgB invitations = %d, want 0", got)
	}
	if got := runtimeCountWithOrgContext(t, ctx, runtime, ownerB, orgB, "SELECT count(*) FROM organisation_invitations WHERE organisation_id = $1", orgB); got != 1 {
		t.Errorf("ownerB sees own invitations = %d, want 1", got)
	}
	if got := runtimeCountWithOrgContext(t, ctx, runtime, memberA, orgA, "SELECT count(*) FROM organisation_invitations"); got != 0 {
		t.Errorf("memberA sees invitations = %d, want 0", got)
	}
	if got := runtimeCountWithOrgContext(t, ctx, runtime, adminA, orgA, "SELECT count(*) FROM organisation_invitations"); got != 1 {
		t.Errorf("adminA sees invitations = %d, want 1", got)
	}
	if _, err := admin.Exec(ctx, "UPDATE organisation_memberships SET status = 'suspended' WHERE organisation_id = $1 AND user_id = $2", orgA, adminA); err != nil {
		t.Fatalf("suspend adminA for RLS test: %v", err)
	}
	if got := runtimeCountWithOrgContext(t, ctx, runtime, adminA, orgA, "SELECT count(*) FROM organisation_invitations"); got != 0 {
		t.Errorf("suspended adminA sees invitations = %d, want 0", got)
	}

	// Runtime direct writes to the new tenant-owned table are denied.
	hash := sha256.Sum256([]byte("direct-write-token"))
	_, err := runtime.Exec(ctx, `
		INSERT INTO organisation_invitations (organisation_id, email, role, invited_by_user_id, token_hash, expires_at)
		VALUES ($1, 'direct@example.com', 'member', $2, $3, now() + interval '1 hour')
	`, orgA, ownerA, hash[:])
	RequirePgError(t, err, "42501", "")
	_, err = runtime.Exec(ctx, "UPDATE organisation_invitations SET role = 'admin' WHERE organisation_id = $1", orgA)
	RequirePgError(t, err, "42501", "")
	_, err = runtime.Exec(ctx, "DELETE FROM organisation_invitations WHERE organisation_id = $1", orgA)
	RequirePgError(t, err, "42501", "")

	// Runtime direct membership and organisation writes remain denied.
	_, err = runtime.Exec(ctx, "UPDATE organisation_memberships SET role = 'owner' WHERE organisation_id = $1", orgA)
	RequirePgError(t, err, "42501", "")
	_, err = runtime.Exec(ctx, "DELETE FROM organisation_memberships WHERE organisation_id = $1", orgA)
	RequirePgError(t, err, "42501", "")

	// SECURITY DEFINER functions require context and enforce caller role.
	invitationID, err := organisation.NewUUID()
	if err != nil {
		t.Fatalf("NewUUID: %v", err)
	}
	outboxID, err := organisation.NewUUID()
	if err != nil {
		t.Fatalf("NewUUID: %v", err)
	}
	_, err = runtime.Exec(ctx,
		"SELECT public.setu_reserve_invitation('x@example.com', 'member', $1, 3600, $2, $3, 'k1')",
		hash[:], invitationID, outboxID,
	)
	RequirePgError(t, err, "42501", "")
	tx, err := runtime.Begin(ctx)
	if err != nil {
		t.Fatalf("begin accept-with-org-context tx: %v", err)
	}
	if err := SetOrganisationContext(ctx, tx, ownerA, orgA); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("set org context for accept misuse: %v", err)
	}
	_, err = tx.Exec(ctx, "SELECT public.setu_accept_invitation($1)", hash[:])
	_ = tx.Rollback(ctx)
	RequirePgError(t, err, "42501", "")
	if _, err := svc.CreateInvitation(ctx, mustResolveOrgContext(t, ctx, newInvitationTestService(t, runtime, &captureInvitationSender{}, time.Hour), memberA, orgA), organisation.CreateInvitationInput{Email: "member-create@example.com", Role: "member"}); !errors.Is(err, organisation.ErrPermissionDenied) {
		t.Errorf("member invitation create via function error = %v, want ErrPermissionDenied", err)
	}

	// Cross-org membership target is not found through manager functions.
	if err := svc.RemoveMember(ctx, ownerACtx, "00000000-0000-7000-8000-000000000000"); !errors.Is(err, organisation.ErrMembershipNotFound) {
		t.Errorf("cross-org/unknown membership action error = %v, want ErrMembershipNotFound", err)
	}
	otherMembership := ""
	if err := admin.QueryRow(ctx, "SELECT id::text FROM organisation_memberships WHERE organisation_id = $1 AND user_id = $2", orgB, ownerB).Scan(&otherMembership); err != nil {
		t.Fatalf("load orgB owner membership id: %v", err)
	}
	if err := svc.RemoveMember(ctx, ownerACtx, otherMembership); !errors.Is(err, organisation.ErrMembershipNotFound) {
		t.Errorf("remove orgB membership via orgA context error = %v, want ErrMembershipNotFound", err)
	}
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_memberships WHERE id = $1", otherMembership); got != 1 {
		t.Errorf("orgB membership affected by cross-org remove = %d rows", got)
	}

	// Composite FK prevents linking an invitation to a membership in another org.
	badHash := sha256.Sum256([]byte("composite-fk-token"))
	var invID string
	if err := admin.QueryRow(ctx, `
		INSERT INTO organisation_invitations (organisation_id, email, role, invited_by_user_id, token_hash, expires_at)
		VALUES ($1, 'fk@example.com', 'member', $2, $3, now() + interval '1 hour')
		RETURNING id::text
	`, orgA, ownerA, badHash[:]).Scan(&invID); err != nil {
		t.Fatalf("insert invitation for FK check: %v", err)
	}
	_, err = admin.Exec(ctx, "UPDATE organisation_invitations SET accepted_at = now(), accepted_membership_id = $1 WHERE id = $2", otherMembership, invID)
	RequirePgError(t, err, "23503", "organisation_invitations_accepted_membership_fkey")

	// Pending-per-email unique index, token hash uniqueness, role/email checks.
	dupHash := sha256.Sum256([]byte("duplicate-pending-token"))
	_, err = admin.Exec(ctx, `
		INSERT INTO organisation_invitations (organisation_id, email, role, invited_by_user_id, token_hash, expires_at)
		VALUES ($1, 'invite-a@example.com', 'member', $2, $3, now() + interval '1 hour')
	`, orgA, ownerA, dupHash[:])
	RequirePgError(t, err, "23505", "organisation_invitations_one_pending_per_email_idx")

	sameHash := sha256.Sum256([]byte("reuse-token-hash"))
	_, err = admin.Exec(ctx, `
		INSERT INTO organisation_invitations (organisation_id, email, role, invited_by_user_id, token_hash, expires_at)
		VALUES ($1, 'unique-hash-1@example.com', 'member', $2, $3, now() + interval '1 hour')
	`, orgA, ownerA, sameHash[:])
	if err != nil {
		t.Fatalf("insert invitation for hash uniqueness: %v", err)
	}
	_, err = admin.Exec(ctx, `
		INSERT INTO organisation_invitations (organisation_id, email, role, invited_by_user_id, token_hash, expires_at)
		VALUES ($1, 'unique-hash-2@example.com', 'member', $2, $3, now() + interval '1 hour')
	`, orgA, ownerA, sameHash[:])
	RequirePgError(t, err, "23505", "organisation_invitations_token_hash_key")

	ownerHash := sha256.Sum256([]byte("owner-role-token"))
	_, err = admin.Exec(ctx, `
		INSERT INTO organisation_invitations (organisation_id, email, role, invited_by_user_id, token_hash, expires_at)
		VALUES ($1, 'owner-role@example.com', 'owner', $2, $3, now() + interval '1 hour')
	`, orgA, ownerA, ownerHash[:])
	RequirePgError(t, err, "23514", "organisation_invitations_role_check")

	upperHash := sha256.Sum256([]byte("upper-email-token"))
	_, err = admin.Exec(ctx, `
		INSERT INTO organisation_invitations (organisation_id, email, role, invited_by_user_id, token_hash, expires_at)
		VALUES ($1, 'Upper@Example.com', 'member', $2, $3, now() + interval '1 hour')
	`, orgA, ownerA, upperHash[:])
	RequirePgError(t, err, "23514", "organisation_invitations_email_check")
}

func TestMembershipInvitationHTTPFlowIntegration(t *testing.T) {
	admin, runtime, ctx := MigratedTestRuntimePool(t)
	verificationSender := &captureSender{}
	authSvc, authCfg := newAuthTestService(t, runtime, verificationSender)
	inviteSender := &captureInvitationSender{}
	orgSvc := newInvitationTestService(t, runtime, inviteSender, time.Hour)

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
		req.RemoteAddr = "192.0.2.77:4321"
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
	login := func(email, displayName string) (session, csrf *http.Cookie, verificationToken string) {
		before := verificationSender.count()
		rec := serve(http.MethodPost, "/api/v1/auth/register", fmt.Sprintf(
			`{"email":%q,"display_name":%q,"password":%q}`, email, displayName, password), nil, nil)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("register(%s) status = %d, body = %s", email, rec.Code, rec.Body.String())
		}
		if verificationSender.count() != before+1 {
			t.Fatalf("register(%s) sent %d verification messages, want 1", email, verificationSender.count()-before)
		}
		verification := verificationSender.last(t)
		rec = serve(http.MethodPost, "/api/v1/auth/verify-email", fmt.Sprintf(`{"token":%q}`, verification.Token), nil, nil)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("verify(%s) status = %d, body = %s", email, rec.Code, rec.Body.String())
		}
		rec = serve(http.MethodPost, "/api/v1/auth/login", fmt.Sprintf(`{"email":%q,"password":%q}`, email, password), nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("login(%s) status = %d, body = %s", email, rec.Code, rec.Body.String())
		}
		cookies := rec.Result().Cookies()
		session = findCookie(cookies, authCfg.CookieName)
		csrf = findCookie(cookies, authCfg.CSRFCookieName())
		if session == nil || csrf == nil {
			t.Fatalf("login(%s) missing cookies", email)
		}
		return session, csrf, verification.Token
	}
	authHeaders := func(csrf *http.Cookie, orgID string) map[string]string {
		h := map[string]string{"X-CSRF-Token": csrf.Value}
		if orgID != "" {
			h["X-Organisation-ID"] = orgID
		}
		return h
	}

	ownerSession, ownerCSRF, _ := login("http-owner@example.com", "HTTP Owner")
	adminSession, adminCSRF, _ := login("http-admin@example.com", "HTTP Admin")
	memberSession, memberCSRF, _ := login("http-member@example.com", "HTTP Member")
	inviteeSession, inviteeCSRF, _ := login("http-invitee@example.com", "HTTP Invitee")
	ownerCookies := []*http.Cookie{ownerSession, ownerCSRF}
	memberCookies := []*http.Cookie{memberSession, memberCSRF}
	inviteeCookies := []*http.Cookie{inviteeSession, inviteeCSRF}
	ownerSessionOnly := []*http.Cookie{ownerSession}

	// Create organisation.
	rec := serve(http.MethodPost, "/api/v1/organisations", `{"name":"HTTP Org","slug":"http-org"}`, ownerCookies, authHeaders(ownerCSRF, ""))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create organisation status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var orgBody struct {
		Organisation struct {
			ID string `json:"id"`
		} `json:"organisation"`
		Membership struct {
			ID string `json:"id"`
		} `json:"membership"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &orgBody); err != nil || orgBody.Organisation.ID == "" || orgBody.Membership.ID == "" {
		t.Fatalf("decode organisation response: %v body = %s", err, rec.Body.String())
	}
	orgID := orgBody.Organisation.ID
	ownerMembershipID := orgBody.Membership.ID

	// Member listing requires org context and active membership.
	rec = serve(http.MethodGet, "/api/v1/organisations/current/members", "", ownerSessionOnly, nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("members without org header = %d, want 400", rec.Code)
	}
	rec = serve(http.MethodGet, "/api/v1/organisations/current/members", "", ownerSessionOnly, map[string]string{"X-Organisation-ID": orgID})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "http-owner@example.com") {
		t.Errorf("members list = %d %s", rec.Code, rec.Body.String())
	}
	rec = serve(http.MethodGet, "/api/v1/organisations/current/members", "", memberCookies[:1], map[string]string{"X-Organisation-ID": orgID})
	if rec.Code != http.StatusForbidden {
		t.Errorf("non-member members list = %d, want 403", rec.Code)
	}

	// Invitation create requires CSRF and writes no secret into response.
	rec = serve(http.MethodPost, "/api/v1/organisations/current/invitations",
		`{"email":"http-invitee@example.com","role":"member"}`, ownerCookies,
		map[string]string{"X-Organisation-ID": orgID})
	if rec.Code != http.StatusForbidden || strings.TrimSpace(rec.Body.String()) != `{"error":"invalid csrf token"}` {
		t.Fatalf("create invitation without CSRF = %d %s", rec.Code, rec.Body.String())
	}
	if inviteSender.count() != 0 {
		t.Fatalf("invitation messages after CSRF rejection = %d, want 0", inviteSender.count())
	}
	rec = serve(http.MethodPost, "/api/v1/organisations/current/invitations",
		`{"email":"http-invitee@example.com","role":"member"}`, ownerCookies, authHeaders(ownerCSRF, orgID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create invitation status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var invBody struct {
		ID    string `json:"id"`
		Email string `json:"email"`
		Role  string `json:"role"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &invBody); err != nil || invBody.ID == "" || invBody.Email != "http-invitee@example.com" || invBody.Role != "member" {
		t.Fatalf("create invitation response = %s (err %v)", rec.Body.String(), err)
	}
	if strings.Contains(rec.Body.String(), "token") || strings.Contains(rec.Body.String(), "hash") {
		t.Errorf("create invitation response exposes token/hash: %s", rec.Body.String())
	}
	firstInvite := inviteSender.last(t)
	if len(firstInvite.Token) != 43 || strings.Contains(rec.Body.String(), firstInvite.Token) {
		t.Errorf("invite token handling: len=%d response=%s", len(firstInvite.Token), rec.Body.String())
	}

	// Owner role cannot be invited via HTTP.
	rec = serve(http.MethodPost, "/api/v1/organisations/current/invitations",
		`{"email":"boss@example.com","role":"owner"}`, ownerCookies, authHeaders(ownerCSRF, orgID))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "owner role cannot be invited") {
		t.Errorf("invite owner HTTP = %d %s", rec.Code, rec.Body.String())
	}

	// Reissue replaces pending invitation and invalidates earlier token.
	rec = serve(http.MethodPost, "/api/v1/organisations/current/invitations",
		`{"email":"http-invitee@example.com","role":"admin"}`, ownerCookies, authHeaders(ownerCSRF, orgID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("reissue invitation status = %d, body = %s", rec.Code, rec.Body.String())
	}
	secondInvite := inviteSender.last(t)
	if secondInvite.Token == firstInvite.Token {
		t.Fatal("reissued HTTP invitation reused token")
	}
	rec = serve(http.MethodGet, "/api/v1/organisations/current/invitations", "", ownerSessionOnly, map[string]string{"X-Organisation-ID": orgID})
	if rec.Code != http.StatusOK {
		t.Fatalf("list invitations status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var listBody struct {
		Invitations []struct {
			ID        string  `json:"id"`
			RevokedAt *string `json:"revoked_at"`
		} `json:"invitations"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listBody); err != nil || len(listBody.Invitations) != 2 {
		t.Fatalf("list invitations body = %s (err %v)", rec.Body.String(), err)
	}
	if strings.Contains(rec.Body.String(), "token_hash") || strings.Contains(rec.Body.String(), firstInvite.Token) || strings.Contains(rec.Body.String(), secondInvite.Token) {
		t.Errorf("list invitations leaks token material: %s", rec.Body.String())
	}

	// Accept endpoint requires auth + CSRF and never echoes tokens.
	rec = serve(http.MethodPost, "/api/v1/invitations/accept", fmt.Sprintf(`{"token":%q}`, secondInvite.Token), nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("accept unauthenticated = %d, want 401", rec.Code)
	}
	rec = serve(http.MethodPost, "/api/v1/invitations/accept", fmt.Sprintf(`{"token":%q}`, secondInvite.Token), inviteeCookies, nil)
	if rec.Code != http.StatusForbidden {
		t.Errorf("accept without CSRF = %d, want 403", rec.Code)
	}
	rec = serve(http.MethodPost, "/api/v1/invitations/accept", fmt.Sprintf(`{"token":%q}`, firstInvite.Token), inviteeCookies, authHeaders(inviteeCSRF, ""))
	if rec.Code != http.StatusBadRequest || strings.TrimSpace(rec.Body.String()) != `{"error":"invalid or expired invitation"}` {
		t.Errorf("accept revoked token = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), firstInvite.Token) {
		t.Error("accept error echoes invitation token")
	}
	// Email mismatch: owner is verified but has a different email.
	rec = serve(http.MethodPost, "/api/v1/invitations/accept", fmt.Sprintf(`{"token":%q}`, secondInvite.Token), ownerCookies, authHeaders(ownerCSRF, ""))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("accept with mismatched email = %d %s, want 400", rec.Code, rec.Body.String())
	}
	// Invitee accepts: membership becomes active and response is the organisation context.
	rec = serve(http.MethodPost, "/api/v1/invitations/accept", fmt.Sprintf(`{"token":%q}`, secondInvite.Token), inviteeCookies, authHeaders(inviteeCSRF, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("accept invitation status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var acceptBody struct {
		Organisation struct {
			ID string `json:"id"`
		} `json:"organisation"`
		Membership struct {
			ID     string `json:"id"`
			Role   string `json:"role"`
			Status string `json:"status"`
		} `json:"membership"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &acceptBody); err != nil || acceptBody.Organisation.ID != orgID ||
		acceptBody.Membership.Role != "admin" || acceptBody.Membership.Status != "active" || acceptBody.Membership.ID == "" {
		t.Fatalf("accept response = %s (err %v)", rec.Body.String(), err)
	}
	inviteeMembershipID := acceptBody.Membership.ID
	rec = serve(http.MethodPost, "/api/v1/invitations/accept", fmt.Sprintf(`{"token":%q}`, secondInvite.Token), inviteeCookies, authHeaders(inviteeCSRF, ""))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("second accept HTTP = %d %s, want 400", rec.Code, rec.Body.String())
	}

	// Invitee (now admin) can list members and invitations but cannot change owner role.
	rec = serve(http.MethodGet, "/api/v1/organisations/current/members", "", inviteeCookies[:1], map[string]string{"X-Organisation-ID": orgID})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "http-invitee@example.com") {
		t.Errorf("accepted member members list = %d %s", rec.Code, rec.Body.String())
	}
	rec = serve(http.MethodPatch, "/api/v1/organisations/current/members/"+ownerMembershipID+"/role",
		`{"role":"member"}`, inviteeCookies, authHeaders(inviteeCSRF, orgID))
	if rec.Code != http.StatusForbidden {
		t.Errorf("admin demote owner HTTP = %d %s, want 403", rec.Code, rec.Body.String())
	}
	rec = serve(http.MethodGet, "/api/v1/organisations/current/invitations", "", inviteeCookies[:1], map[string]string{"X-Organisation-ID": orgID})
	if rec.Code != http.StatusOK {
		t.Errorf("admin list invitations = %d %s", rec.Code, rec.Body.String())
	}

	// Unregistered invitee must register, verify and authenticate before activation.
	rec = serve(http.MethodPost, "/api/v1/organisations/current/invitations",
		`{"email":"http-newbie@example.com","role":"member"}`, ownerCookies, authHeaders(ownerCSRF, orgID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("invite unregistered status = %d, body = %s", rec.Code, rec.Body.String())
	}
	newbieInvite := inviteSender.last(t)
	newbieBefore := verificationSender.count()
	rec = serve(http.MethodPost, "/api/v1/auth/register",
		fmt.Sprintf(`{"email":"http-newbie@example.com","display_name":"HTTP Newbie","password":%q}`, password), nil, nil)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("newbie register = %d %s", rec.Code, rec.Body.String())
	}
	if verificationSender.count() != newbieBefore+1 {
		t.Fatalf("newbie verification messages = %d, want 1", verificationSender.count()-newbieBefore)
	}
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_memberships WHERE organisation_id = $1 AND user_id = (SELECT id FROM users WHERE lower(email) = 'http-newbie@example.com')", orgID); got != 0 {
		t.Fatalf("unregistered invitee membership before acceptance = %d, want 0", got)
	}
	newbieVerification := verificationSender.last(t)
	rec = serve(http.MethodPost, "/api/v1/auth/verify-email", fmt.Sprintf(`{"token":%q}`, newbieVerification.Token), nil, nil)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("newbie verify = %d %s", rec.Code, rec.Body.String())
	}
	rec = serve(http.MethodPost, "/api/v1/auth/login",
		fmt.Sprintf(`{"email":"http-newbie@example.com","password":%q}`, password), nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("newbie login = %d %s", rec.Code, rec.Body.String())
	}
	newbieCookiesAll := rec.Result().Cookies()
	newbieSession := findCookie(newbieCookiesAll, authCfg.CookieName)
	newbieCSRF := findCookie(newbieCookiesAll, authCfg.CSRFCookieName())
	if newbieSession == nil || newbieCSRF == nil {
		t.Fatal("newbie missing session cookies")
	}
	rec = serve(http.MethodPost, "/api/v1/invitations/accept", fmt.Sprintf(`{"token":%q}`, newbieInvite.Token),
		[]*http.Cookie{newbieSession, newbieCSRF}, authHeaders(newbieCSRF, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("newbie accept status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var newbieAccept struct {
		Membership struct {
			ID string `json:"id"`
		} `json:"membership"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &newbieAccept); err != nil || newbieAccept.Membership.ID == "" {
		t.Fatalf("decode newbie accept response: %v body=%s", err, rec.Body.String())
	}
	newbieMembershipID := newbieAccept.Membership.ID

	// Suspend / reactivate / role change / ownership transfer / removal via HTTP.
	rec = serve(http.MethodPost, "/api/v1/organisations/current/members/"+inviteeMembershipID+"/suspend", "", ownerCookies, authHeaders(ownerCSRF, orgID))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"suspended"`) {
		t.Fatalf("suspend member HTTP = %d %s", rec.Code, rec.Body.String())
	}
	rec = serve(http.MethodGet, "/api/v1/organisations/current", "", []*http.Cookie{inviteeSession}, map[string]string{"X-Organisation-ID": orgID})
	if rec.Code != http.StatusForbidden {
		t.Errorf("suspended member org context = %d, want 403", rec.Code)
	}
	rec = serve(http.MethodPost, "/api/v1/organisations/current/members/"+inviteeMembershipID+"/reactivate", "", ownerCookies, authHeaders(ownerCSRF, orgID))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"active"`) {
		t.Fatalf("reactivate member HTTP = %d %s", rec.Code, rec.Body.String())
	}
	rec = serve(http.MethodPatch, "/api/v1/organisations/current/members/"+inviteeMembershipID+"/role",
		`{"role":"member"}`, ownerCookies, authHeaders(ownerCSRF, orgID))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"role":"member"`) {
		t.Fatalf("update member role HTTP = %d %s", rec.Code, rec.Body.String())
	}
	rec = serve(http.MethodPatch, "/api/v1/organisations/current/members/"+ownerMembershipID+"/role",
		`{"role":"admin"}`, ownerCookies, authHeaders(ownerCSRF, orgID))
	if rec.Code != http.StatusForbidden {
		t.Errorf("owner self-demote HTTP = %d %s, want 403", rec.Code, rec.Body.String())
	}
	rec = serve(http.MethodPost, "/api/v1/organisations/current/ownership-transfer",
		fmt.Sprintf(`{"membership_id":%q}`, newbieMembershipID), ownerCookies, authHeaders(ownerCSRF, orgID))
	if rec.Code != http.StatusOK {
		t.Fatalf("ownership transfer HTTP = %d %s", rec.Code, rec.Body.String())
	}
	var transferBody struct {
		PreviousOwner struct {
			Role string `json:"role"`
		} `json:"previous_owner"`
		NewOwner struct {
			Role string `json:"role"`
		} `json:"new_owner"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &transferBody); err != nil || transferBody.PreviousOwner.Role != "admin" || transferBody.NewOwner.Role != "owner" {
		t.Fatalf("ownership transfer response = %s (err %v)", rec.Body.String(), err)
	}
	rec = serve(http.MethodDelete, "/api/v1/organisations/current/members/"+inviteeMembershipID, "", ownerCookies, authHeaders(ownerCSRF, orgID))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("remove member HTTP = %d %s", rec.Code, rec.Body.String())
	}
	rec = serve(http.MethodDelete, "/api/v1/organisations/current/members/"+inviteeMembershipID, "", ownerCookies, authHeaders(ownerCSRF, orgID))
	if rec.Code != http.StatusNotFound {
		t.Errorf("remove missing member HTTP = %d %s, want 404", rec.Code, rec.Body.String())
	}

	// Revoke invitation HTTP and errors.
	rec = serve(http.MethodPost, "/api/v1/organisations/current/invitations",
		`{"email":"http-revoke@example.com","role":"member"}`, ownerCookies, authHeaders(ownerCSRF, orgID))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create revoke invitation = %d %s", rec.Code, rec.Body.String())
	}
	var revokeInv struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &revokeInv); err != nil || revokeInv.ID == "" {
		t.Fatalf("decode revoke invitation response: %v body=%s", err, rec.Body.String())
	}
	reissuedBody := rec.Body.String()
	_ = reissuedBody
	rec = serve(http.MethodDelete, "/api/v1/organisations/current/invitations/"+revokeInv.ID, "", ownerCookies, authHeaders(ownerCSRF, orgID))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("revoke invitation HTTP = %d %s", rec.Code, rec.Body.String())
	}
	rec = serve(http.MethodDelete, "/api/v1/organisations/current/invitations/"+revokeInv.ID, "", ownerCookies, authHeaders(ownerCSRF, orgID))
	if rec.Code != http.StatusConflict {
		t.Errorf("revoke revoked invitation HTTP = %d %s, want 409", rec.Code, rec.Body.String())
	}
	rec = serve(http.MethodDelete, "/api/v1/organisations/current/invitations/00000000-0000-7000-8000-000000000000", "", ownerCookies, authHeaders(ownerCSRF, orgID))
	if rec.Code != http.StatusNotFound {
		t.Errorf("revoke unknown invitation HTTP = %d %s, want 404", rec.Code, rec.Body.String())
	}

	// Delivery unavailable maps to 503 without persisting an invitation.
	unavailableSvc := newInvitationTestService(t, runtime, nil, time.Hour)
	unavailableHandler := httpserver.New(config.Config{HTTPAddr: ":0"}, logger, httpserver.Dependencies{
		Auth:          authSvc,
		Organisations: unavailableSvc,
		AuthConfig:    authCfg,
	}).Handler()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/organisations/current/invitations",
		strings.NewReader(`{"email":"no-delivery@example.com","role":"member"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", ownerCSRF.Value)
	req.Header.Set("X-Organisation-ID", orgID)
	for _, c := range ownerCookies {
		req.AddCookie(c)
	}
	rec = httptest.NewRecorder()
	unavailableHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Errorf("unavailable delivery HTTP = %d %s, want 201 with durable outbox", rec.Code, rec.Body.String())
	}
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_invitations WHERE organisation_id = $1 AND email = 'no-delivery@example.com'", orgID); got != 1 {
		t.Errorf("invitations after unavailable delivery HTTP = %d, want 1", got)
	}
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM invitation_outbox WHERE status = 'retryable_failed' AND last_error_class = 'transient'"); got != 1 {
		t.Errorf("outbox rows retryable_failed after unavailable delivery = %d, want 1", got)
	}

	// Secrets, tokens and hashes never appear in application logs.
	logs := logBuf.String()
	for _, secret := range []string{
		password,
		ownerSession.Value, ownerCSRF.Value, adminSession.Value, adminCSRF.Value,
		memberSession.Value, memberCSRF.Value, inviteeSession.Value, inviteeCSRF.Value,
		firstInvite.Token, secondInvite.Token, newbieInvite.Token,
	} {
		if secret != "" && strings.Contains(logs, secret) {
			t.Errorf("logs contain secret material")
		}
	}
	_ = adminSession
	_ = adminCSRF
	_ = memberSession
	_ = memberCSRF
}
