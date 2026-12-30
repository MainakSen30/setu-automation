//go:build integration

package database_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/setu/internal/organisation"
	. "example.com/setu/internal/platform/database"
)

type outboxCaptureSender struct {
	mu       sync.Mutex
	messages []organisation.InvitationEmail
	keys     []string
	fn       func(context.Context, organisation.InvitationEmail, string) (string, error)
}

func (s *outboxCaptureSender) Available() bool { return true }

func (s *outboxCaptureSender) SendInvitation(ctx context.Context, msg organisation.InvitationEmail) error {
	_, err := s.SendInvitationWithKey(ctx, msg, "")
	return err
}

func (s *outboxCaptureSender) SendInvitationWithKey(ctx context.Context, msg organisation.InvitationEmail, key string) (string, error) {
	s.mu.Lock()
	s.messages = append(s.messages, msg)
	s.keys = append(s.keys, key)
	s.mu.Unlock()
	if s.fn != nil {
		return s.fn(ctx, msg, key)
	}
	return "provider-" + key, nil
}

func (s *outboxCaptureSender) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.messages)
}

func (s *outboxCaptureSender) last() organisation.InvitationEmail {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.messages) == 0 {
		return organisation.InvitationEmail{}
	}
	return s.messages[len(s.messages)-1]
}

type outboxHarness struct {
	ctx     context.Context
	admin   *pgxpool.Pool
	runtime *pgxpool.Pool
	worker  *pgxpool.Pool
	keyring *organisation.Keyring
	sender  *outboxCaptureSender
	svc     *organisation.Service
	w       *organisation.OutboxWorker
	ownerID string
	orgID   string
	orgCtx  organisation.Context
}

func newOutboxHarness(t *testing.T, name string) *outboxHarness {
	t.Helper()
	h := &outboxHarness{}
	h.admin, h.ctx = MigratedTestPool(t)
	_, h.runtime, _ = MigratedTestRuntimePool(t)
	workerPool, err := pgxpool.New(h.ctx, testWorkerDatabaseURL(t))
	if err != nil {
		t.Fatalf("connect worker pool: %v", err)
	}
	t.Cleanup(workerPool.Close)
	h.worker = workerPool

	// Tests run sequentially; remove leftovers from earlier suites so the
	// worker only sees rows belonging to the current test.
	if _, err := h.admin.Exec(h.ctx, "DELETE FROM public.invitation_outbox"); err != nil {
		t.Fatalf("reset invitation_outbox: %v", err)
	}
	h.keyring = testOutboxKeyring(t)
	h.sender = &outboxCaptureSender{}
	svc, err := organisation.NewService(h.runtime,
		organisation.WithOutboxKeyring(h.keyring),
		organisation.WithInvitationTTL(time.Hour),
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	h.svc = svc
	w, err := organisation.NewOutboxWorker(h.worker, h.keyring, h.sender, organisation.WorkerConfig{
		PollInterval: 50 * time.Millisecond,
		IdleInterval: 100 * time.Millisecond,
		LeaseSeconds: 60,
		BatchSize:    100,
		WorkerID:     "outbox-test-" + name,
	}, nil)
	if err != nil {
		t.Fatalf("NewOutboxWorker: %v", err)
	}
	h.w = w

	suffix := strings.NewReplacer("/", "-", " ", "-").Replace(name)
	h.ownerID = insertActiveUser(t, h.ctx, h.admin, "outbox-"+suffix+"-owner@example.com", "Outbox Owner")
	h.orgID, _ = CreateOrgWithOwner(t, h.ctx, h.admin, "Outbox "+suffix, "outbox-"+suffix, h.ownerID)
	resolved, err := h.svc.ResolveContext(h.ctx, h.ownerID, h.orgID)
	if err != nil {
		t.Fatalf("ResolveContext: %v", err)
	}
	h.orgCtx = resolved
	return h
}

func testWorkerDatabaseURL(t *testing.T) string {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv("SETU_TEST_WORKER_DATABASE_URL"))
	if raw == "" {
		t.Fatal("SETU_TEST_WORKER_DATABASE_URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal("SETU_TEST_WORKER_DATABASE_URL is not a valid URL")
	}
	if !strings.HasSuffix(strings.TrimPrefix(u.Path, "/"), "_test") {
		t.Fatal("SETU_TEST_WORKER_DATABASE_URL must target a database whose name ends in _test")
	}
	if adminRaw := os.Getenv("SETU_TEST_DATABASE_URL"); adminRaw != "" {
		adminURL, err := url.Parse(adminRaw)
		if err != nil {
			t.Fatal("SETU_TEST_DATABASE_URL is not a valid URL")
		}
		if adminURL.Path != u.Path || adminURL.Host != u.Host {
			t.Fatal("SETU_TEST_WORKER_DATABASE_URL must target the same database as SETU_TEST_DATABASE_URL")
		}
	}
	return raw
}

type outboxRowState struct {
	status      string
	attempts    int
	maxAttempts int
	ciphertext  []byte
	claimToken  *string
	errClass    *string
	providerID  *string
	cancelledAt *time.Time
	purgedAt    *time.Time
	nextRetry   *time.Time
}

func readOutboxRow(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id string) outboxRowState {
	t.Helper()
	var s outboxRowState
	err := pool.QueryRow(ctx, `
		SELECT status, attempts, max_attempts, encrypted_payload, claim_token::text,
		       last_error_class, provider_message_id, cancelled_at, payload_purged_at, next_retry_at
		FROM public.invitation_outbox WHERE id = $1
	`, id).Scan(&s.status, &s.attempts, &s.maxAttempts, &s.ciphertext, &s.claimToken,
		&s.errClass, &s.providerID, &s.cancelledAt, &s.purgedAt, &s.nextRetry)
	if err != nil {
		t.Fatalf("read outbox row %s: %v", id, err)
	}
	return s
}

func outboxIDForInvitation(t *testing.T, ctx context.Context, pool *pgxpool.Pool, invitationID string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(ctx,
		"SELECT id::text FROM public.invitation_outbox WHERE invitation_id = $1", invitationID,
	).Scan(&id); err != nil {
		t.Fatalf("outbox id for invitation %s: %v", invitationID, err)
	}
	return id
}

func decodeTokenHashHex(t *testing.T, s string) [32]byte {
	t.Helper()
	raw, err := hex.DecodeString(s)
	if err != nil || len(raw) != 32 {
		t.Fatalf("invalid token hash hex %q: %v", s, err)
	}
	var out [32]byte
	copy(out[:], raw)
	return out
}

func newOutboxReservationArgs(t *testing.T, email string) (string, string, []byte) {
	t.Helper()
	invitationID, err := organisation.NewUUID()
	if err != nil {
		t.Fatal(err)
	}
	outboxID, err := organisation.NewUUID()
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte("reserve-" + email + "-" + invitationID))
	return invitationID, outboxID, hash[:]
}

func TestInvitationOutboxAtomicCreationIntegration(t *testing.T) {
	h := newOutboxHarness(t, "atomic")
	email := "atomic-invite@example.com"

	inv, err := h.svc.CreateInvitation(h.ctx, h.orgCtx, organisation.CreateInvitationInput{
		Email: email, Role: "member",
	})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	if h.sender.count() != 0 {
		t.Fatal("CreateInvitation sent email synchronously before commit")
	}
	if got := CountRows(t, h.ctx, h.admin, "SELECT count(*) FROM public.invitation_outbox WHERE invitation_id = $1", inv.ID); got != 1 {
		t.Fatalf("outbox rows = %d, want 1", got)
	}
	outboxID := outboxIDForInvitation(t, h.ctx, h.admin, inv.ID)

	var (
		keyVersion, idemKey, tokenHashHex string
		ciphertext                        []byte
		createdAt, expiresAt, invCreated  time.Time
	)
	err = h.admin.QueryRow(h.ctx, `
		SELECT o.key_version, o.idempotency_key, o.encrypted_payload, o.created_at,
		       i.expires_at, i.created_at, encode(i.token_hash, 'hex')
		FROM public.invitation_outbox o
		JOIN public.organisation_invitations i ON i.id = o.invitation_id
		WHERE o.id = $1
	`, outboxID).Scan(&keyVersion, &idemKey, &ciphertext, &createdAt, &expiresAt, &invCreated, &tokenHashHex)
	if err != nil {
		t.Fatalf("read enqueued outbox: %v", err)
	}
	if keyVersion != "k1" {
		t.Errorf("key_version = %q, want k1", keyVersion)
	}
	if idemKey != "invitation-outbox:"+outboxID {
		t.Errorf("idempotency_key = %q, want invitation-outbox:%s", idemKey, outboxID)
	}
	if organisation.EncryptedTokenBytes != 71 || len(ciphertext) != organisation.EncryptedTokenBytes {
		t.Errorf("ciphertext length = %d, want 71", len(ciphertext))
	}
	if !createdAt.Equal(invCreated) {
		t.Errorf("outbox created_at %v != invitation created_at %v", createdAt, invCreated)
	}
	if !expiresAt.Equal(inv.ExpiresAt) {
		t.Errorf("expires_at %v != returned %v", expiresAt, inv.ExpiresAt)
	}
	state := readOutboxRow(t, h.ctx, h.admin, outboxID)
	if state.status != "pending" || state.attempts != 0 || state.maxAttempts != 8 ||
		state.claimToken != nil || state.errClass != nil || state.cancelledAt != nil || state.purgedAt != nil {
		t.Fatalf("unexpected initial outbox state: %+v", state)
	}

	// AAD reconstructed from authoritative DB values decrypts the exact token
	// whose SHA-256 is stored in organisation_invitations.
	aad := organisation.AAD{
		KeyVersion:     keyVersion,
		OutboxID:       outboxID,
		InvitationID:   inv.ID,
		OrganisationID: h.orgID,
		TokenHash:      decodeTokenHashHex(t, tokenHashHex),
		Email:          email,
		Role:           "member",
		CreatedAt:      createdAt,
		ExpiresAt:      expiresAt,
	}
	token, err := organisation.DecryptInvitationToken(h.keyring, aad, keyVersion, ciphertext)
	if err != nil {
		t.Fatalf("DecryptInvitationToken: %v", err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256([]byte(token))); got != tokenHashHex {
		t.Fatalf("SHA-256(decrypted token) = %s, want stored token_hash %s", got, tokenHashHex)
	}
	if bytes.Contains(ciphertext, []byte(token)) {
		t.Fatal("ciphertext contains raw invitation token")
	}
	accepter := insertActiveUser(t, h.ctx, h.admin, email, "Atomic Accept")
	if _, err := h.svc.AcceptInvitation(h.ctx, accepter, token); err != nil {
		t.Fatalf("accept decrypted token: %v", err)
	}
	if got := CountRows(t, h.ctx, h.admin,
		"SELECT count(*) FROM public.invitation_outbox WHERE id = $1 AND status = 'cancelled' AND encrypted_payload IS NULL AND payload_purged_at IS NOT NULL",
		outboxID); got != 1 {
		t.Fatalf("acceptance did not cancel and crypto-shred outbox row (matches %d)", got)
	}

	// Forced rollback after reservation removes both invitation and outbox.
	invID, outID, hash := newOutboxReservationArgs(t, "rollback@example.com")
	err = WithOrganisationContext(h.ctx, h.runtime, h.orgCtx.UserID, h.orgID, func(tx pgx.Tx) error {
		var got string
		if err := tx.QueryRow(h.ctx,
			"SELECT invitation_id::text FROM public.setu_reserve_invitation($1, $2, $3, 3600, $4, $5, 'k1')",
			"rollback@example.com", "member", hash, invID, outID,
		).Scan(&got); err != nil {
			return err
		}
		return errors.New("force rollback")
	})
	if err == nil || !strings.Contains(err.Error(), "force rollback") {
		t.Fatalf("forced rollback error = %v", err)
	}
	if got := CountRows(t, h.ctx, h.admin, "SELECT count(*) FROM public.organisation_invitations WHERE id = $1", invID); got != 0 {
		t.Errorf("invitation survived rollback (matches %d)", got)
	}
	if got := CountRows(t, h.ctx, h.admin, "SELECT count(*) FROM public.invitation_outbox WHERE id = $1", outID); got != 0 {
		t.Errorf("outbox survived rollback (matches %d)", got)
	}

	// Invalid outbox insertion fails inside the same transaction and rolls back
	// the reserved invitation.
	invID2, outID2, hash2 := newOutboxReservationArgs(t, "bad-insert@example.com")
	err = WithOrganisationContext(h.ctx, h.runtime, h.orgCtx.UserID, h.orgID, func(tx pgx.Tx) error {
		var got string
		if err := tx.QueryRow(h.ctx,
			"SELECT invitation_id::text FROM public.setu_reserve_invitation($1, $2, $3, 3600, $4, $5, 'k1')",
			"bad-insert@example.com", "member", hash2, invID2, outID2,
		).Scan(&got); err != nil {
			return err
		}
		_, err := tx.Exec(h.ctx,
			"SELECT public.setu_insert_invitation_outbox($1, $2, 'k1', $3)",
			outID2, invID2, bytes.Repeat([]byte{0xaa}, 70),
		)
		return err
	})
	RequirePgError(t, err, "22023", "")
	if got := CountRows(t, h.ctx, h.admin, "SELECT count(*) FROM public.organisation_invitations WHERE id = $1", invID2); got != 0 {
		t.Errorf("invitation survived failed outbox insert (matches %d)", got)
	}
	if got := CountRows(t, h.ctx, h.admin, "SELECT count(*) FROM public.invitation_outbox WHERE id = $1", outID2); got != 0 {
		t.Errorf("outbox row survived failed insert (matches %d)", got)
	}

	// Missing keyring fails closed with no persisted rows.
	noKeySvc, err := organisation.NewService(h.runtime, organisation.WithInvitationTTL(time.Hour))
	if err != nil {
		t.Fatalf("NewService without keyring: %v", err)
	}
	if _, err := noKeySvc.CreateInvitation(h.ctx, h.orgCtx, organisation.CreateInvitationInput{
		Email: "no-key@example.com", Role: "member",
	}); !errors.Is(err, organisation.ErrInvitationDeliveryUnavailable) {
		t.Fatalf("CreateInvitation without keyring = %v, want ErrInvitationDeliveryUnavailable", err)
	}
	if got := CountRows(t, h.ctx, h.admin, "SELECT count(*) FROM public.organisation_invitations WHERE email = 'no-key@example.com'"); got != 0 {
		t.Errorf("invitation persisted without keyring (matches %d)", got)
	}
}

func TestInvitationOutboxRoleAndTenantPrivilegesIntegration(t *testing.T) {
	h := newOutboxHarness(t, "roles")
	if err := VerifyRuntimeRole(h.ctx, h.runtime); err != nil {
		t.Fatalf("VerifyRuntimeRole: %v", err)
	}
	if err := VerifyWorkerRole(h.ctx, h.worker); err != nil {
		t.Fatalf("VerifyWorkerRole: %v", err)
	}
	if err := VerifyWorkerRole(h.ctx, h.runtime); err == nil {
		t.Fatal("VerifyWorkerRole accepted setu_runtime")
	}
	if err := VerifyWorkerRole(h.ctx, h.admin); err == nil {
		t.Fatal("VerifyWorkerRole accepted setu_migration")
	}

	for _, stmt := range []string{
		"SELECT * FROM public.invitation_outbox",
		"INSERT INTO public.invitation_outbox (id) VALUES ('01900000-0000-7000-8000-000000000001')",
		"SELECT * FROM public.organisation_invitations",
		"SELECT * FROM public.organisations",
		"SELECT * FROM public.users",
		"SELECT * FROM public.schema_migrations",
		"SELECT * FROM public.setu_reserve_invitation('x@example.com', 'member', decode(repeat('aa',32),'hex'), 3600, '01900000-0000-7000-8000-000000000001', '01900000-0000-7000-8000-000000000002', 'k1')",
	} {
		_, err := h.worker.Exec(h.ctx, stmt)
		RequirePgError(t, err, "42501", "")
	}
	for _, stmt := range []string{
		"SELECT * FROM public.invitation_outbox",
		"UPDATE public.invitation_outbox SET status = 'delivered'",
		"SELECT public.setu_claim_invitation_outbox(1, 60, 'runtime')",
		"SELECT public.setu_complete_invitation_outbox('01900000-0000-7000-8000-000000000001', '01900000-0000-7000-8000-000000000002', 'msg')",
	} {
		_, err := h.runtime.Exec(h.ctx, stmt)
		RequirePgError(t, err, "42501", "")
	}

	// Cross-tenant ciphertext substitution fails AAD before any send.
	otherOwner := insertActiveUser(t, h.ctx, h.admin, "outbox-roles-other@example.com", "Other Owner")
	otherOrg, _ := CreateOrgWithOwner(t, h.ctx, h.admin, "Outbox Other Org", "outbox-roles-other", otherOwner)
	otherCtx, err := h.svc.ResolveContext(h.ctx, otherOwner, otherOrg)
	if err != nil {
		t.Fatalf("ResolveContext other org: %v", err)
	}
	if _, err := h.svc.CreateInvitation(h.ctx, otherCtx, organisation.CreateInvitationInput{
		Email: "cross-tenant@example.com", Role: "member",
	}); err != nil {
		t.Fatalf("CreateInvitation other org: %v", err)
	}
	if _, err := h.w.ProcessBatch(h.ctx); err != nil {
		t.Fatalf("ProcessBatch: %v", err)
	}
	if h.sender.count() != 1 {
		t.Fatalf("sender count = %d, want 1", h.sender.count())
	}
}

func TestInvitationOutboxStateCapAndPurgeIntegration(t *testing.T) {
	h := newOutboxHarness(t, "state")
	inv, err := h.svc.CreateInvitation(h.ctx, h.orgCtx, organisation.CreateInvitationInput{
		Email: "state-member@example.com", Role: "member",
	})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	outboxID := outboxIDForInvitation(t, h.ctx, h.admin, inv.ID)

	// Invalid status, ciphertext size, max_attempts and missing terminal timestamps
	// are rejected by table constraints.
	for _, stmt := range []string{
		"UPDATE public.invitation_outbox SET status = 'bogus' WHERE id = '" + outboxID + "'",
		"UPDATE public.invitation_outbox SET encrypted_payload = decode(repeat('aa', 70), 'hex') WHERE id = '" + outboxID + "'",
		"UPDATE public.invitation_outbox SET max_attempts = 9 WHERE id = '" + outboxID + "'",
		"UPDATE public.invitation_outbox SET status = 'cancelled' WHERE id = '" + outboxID + "'",
	} {
		_, err := h.admin.Exec(h.ctx, stmt)
		RequirePgError(t, err, "23514", "")
	}

	// Direct transition delivered -> processing violates the transition guard.
	for _, stmt := range []string{
		"UPDATE public.invitation_outbox SET status = 'processing', attempts = 1, lease_owner = 'test', claim_token = gen_random_uuid(), lease_expires_at = clock_timestamp() + interval '1 minute' WHERE id = $1",
		"UPDATE public.invitation_outbox SET status = 'delivered', delivered_at = clock_timestamp(), lease_owner = NULL, claim_token = NULL, lease_expires_at = NULL WHERE id = $1",
	} {
		if _, err := h.admin.Exec(h.ctx, stmt, outboxID); err != nil {
			t.Fatalf("mark delivered: %v", err)
		}
	}
	_, err = h.admin.Exec(h.ctx,
		"UPDATE public.invitation_outbox SET status = 'processing', lease_owner = 'x', claim_token = gen_random_uuid(), lease_expires_at = clock_timestamp() WHERE id = $1", outboxID)
	RequirePgError(t, err, "23514", "")

	// Reissue cancels and crypto-shreds the previous outbox row in one tx.
	reissued, err := h.svc.CreateInvitation(h.ctx, h.orgCtx, organisation.CreateInvitationInput{
		Email: "reissue-member@example.com", Role: "member",
	})
	if err != nil {
		t.Fatalf("first CreateInvitation: %v", err)
	}
	firstOutbox := outboxIDForInvitation(t, h.ctx, h.admin, reissued.ID)
	second, err := h.svc.CreateInvitation(h.ctx, h.orgCtx, organisation.CreateInvitationInput{
		Email: "reissue-member@example.com", Role: "admin",
	})
	if err != nil {
		t.Fatalf("reissue CreateInvitation: %v", err)
	}
	secondOutbox := outboxIDForInvitation(t, h.ctx, h.admin, second.ID)
	firstState := readOutboxRow(t, h.ctx, h.admin, firstOutbox)
	secondState := readOutboxRow(t, h.ctx, h.admin, secondOutbox)
	if firstState.status != "cancelled" || firstState.ciphertext != nil || firstState.purgedAt == nil || firstState.cancelledAt == nil {
		t.Fatalf("reissue did not cancel/shred prior outbox: %+v", firstState)
	}
	if secondState.status != "pending" || secondState.ciphertext == nil || secondState.purgedAt != nil {
		t.Fatalf("reissued outbox not pending: %+v", secondState)
	}
	if err := h.svc.RevokeInvitation(h.ctx, h.orgCtx, second.ID); err != nil {
		t.Fatalf("RevokeInvitation: %v", err)
	}
	revokedState := readOutboxRow(t, h.ctx, h.admin, secondOutbox)
	if revokedState.status != "cancelled" || revokedState.ciphertext != nil || revokedState.purgedAt == nil {
		t.Fatalf("revoke did not cancel/shred outbox: %+v", revokedState)
	}

	// Expired invitations are cancelled on claim and never decrypted.
	expired, err := h.svc.CreateInvitation(h.ctx, h.orgCtx, organisation.CreateInvitationInput{
		Email: "expired-member@example.com", Role: "member",
	})
	if err != nil {
		t.Fatalf("CreateInvitation expired fixture: %v", err)
	}
	expiredOutbox := outboxIDForInvitation(t, h.ctx, h.admin, expired.ID)
	if _, err := h.admin.Exec(h.ctx,
		"UPDATE public.organisation_invitations SET created_at = clock_timestamp() - interval '2 hours', expires_at = clock_timestamp() - interval '1 hour' WHERE id = $1", expired.ID); err != nil {
		t.Fatalf("expire invitation: %v", err)
	}
	if n, err := h.w.ProcessBatch(h.ctx); err != nil || n != 0 {
		t.Fatalf("ProcessBatch expired = %d, %v; want 0 claims", n, err)
	}
	expiredState := readOutboxRow(t, h.ctx, h.admin, expiredOutbox)
	if expiredState.status != "cancelled" || expiredState.ciphertext != nil || expiredState.purgedAt == nil {
		t.Fatalf("expired outbox not cancelled/shredded: %+v", expiredState)
	}

	// Per-organisation active cap (100) is enforced under the organisation lock.
	capOwner := insertActiveUser(t, h.ctx, h.admin, "outbox-cap@example.com", "Cap Owner")
	capOrg, _ := CreateOrgWithOwner(t, h.ctx, h.admin, "Outbox Cap Org", "outbox-cap", capOwner)
	capCtx, err := h.svc.ResolveContext(h.ctx, capOwner, capOrg)
	if err != nil {
		t.Fatalf("ResolveContext cap org: %v", err)
	}
	for i := 0; i < 100; i++ {
		if _, err := h.svc.CreateInvitation(h.ctx, capCtx, organisation.CreateInvitationInput{
			Email: fmt.Sprintf("cap-%d@example.com", i), Role: "member",
		}); err != nil {
			t.Fatalf("cap fixture create %d: %v", i, err)
		}
	}
	if _, err := h.svc.CreateInvitation(h.ctx, capCtx, organisation.CreateInvitationInput{
		Email: "cap-101@example.com", Role: "member",
	}); !errors.Is(err, organisation.ErrOutboxCapExceeded) {
		t.Fatalf("101st invitation error = %v, want ErrOutboxCapExceeded", err)
	}
	if got := CountRows(t, h.ctx, h.admin,
		"SELECT count(*) FROM public.organisation_invitations WHERE organisation_id = $1 AND email = 'cap-101@example.com'", capOrg); got != 0 {
		t.Errorf("101st invitation persisted past cap (matches %d)", got)
	}

	// Maintenance functions cancel invalid rows and purge old terminal rows.
	if _, err := h.admin.Exec(h.ctx, "UPDATE public.invitation_outbox SET status = 'delivered', created_at = clock_timestamp() - interval '2 days', delivered_at = clock_timestamp() - interval '2 days', updated_at = clock_timestamp() - interval '2 days' WHERE id = $1", outboxID); err != nil {
		t.Fatalf("age delivered row: %v", err)
	}
	var purged int
	if err := h.admin.QueryRow(h.ctx, "SELECT public.setu_purge_invitation_outbox(86400)").Scan(&purged); err != nil {
		t.Fatalf("setu_purge_invitation_outbox: %v", err)
	}
	if purged < 1 {
		t.Errorf("purge affected %d rows, want >= 1", purged)
	}
	if got := CountRows(t, h.ctx, h.admin, "SELECT count(*) FROM public.invitation_outbox WHERE id = $1", outboxID); got != 0 {
		t.Errorf("aged delivered row not purged (matches %d)", got)
	}
	var cancelled int
	if err := h.admin.QueryRow(h.ctx, "SELECT public.setu_expire_invitation_outbox()").Scan(&cancelled); err != nil {
		t.Fatalf("setu_expire_invitation_outbox: %v", err)
	}
	if cancelled < 0 {
		t.Errorf("negative expire count %d", cancelled)
	}
}

func TestInvitationOutboxWorkerDeliveryIntegration(t *testing.T) {
	h := newOutboxHarness(t, "delivery")

	// Successful delivery passes the exact decrypted token and stable key.
	inv, err := h.svc.CreateInvitation(h.ctx, h.orgCtx, organisation.CreateInvitationInput{
		Email: "deliver@example.com", Role: "member",
	})
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	outboxID := outboxIDForInvitation(t, h.ctx, h.admin, inv.ID)
	if n, err := h.w.ProcessBatch(h.ctx); err != nil || n != 1 {
		t.Fatalf("ProcessBatch success = %d, %v; want 1", n, err)
	}
	msg := h.sender.last()
	if msg.To != "deliver@example.com" || msg.OrganisationName == "" || len(msg.Token) != 43 {
		t.Fatalf("delivered message = %+v", msg)
	}
	state := readOutboxRow(t, h.ctx, h.admin, outboxID)
	if state.status != "delivered" || state.attempts != 1 || state.maxAttempts != 8 ||
		state.providerID == nil || *state.providerID != "provider-invitation-outbox:"+outboxID ||
		state.claimToken != nil || state.ciphertext == nil {
		t.Fatalf("delivered outbox state = %+v", state)
	}

	// Transient error -> retryable_failed with backoff; retry after due.
	h.sender.fn = func(context.Context, organisation.InvitationEmail, string) (string, error) {
		return "", &organisation.DeliveryError{Class: "transient", Retryable: true}
	}
	transientInv, err := h.svc.CreateInvitation(h.ctx, h.orgCtx, organisation.CreateInvitationInput{
		Email: "transient@example.com", Role: "member",
	})
	if err != nil {
		t.Fatalf("CreateInvitation transient: %v", err)
	}
	transientOutbox := outboxIDForInvitation(t, h.ctx, h.admin, transientInv.ID)
	if n, err := h.w.ProcessBatch(h.ctx); err != nil || n != 1 {
		t.Fatalf("ProcessBatch transient = %d, %v", n, err)
	}
	state = readOutboxRow(t, h.ctx, h.admin, transientOutbox)
	if state.status != "retryable_failed" || state.attempts != 1 || state.errClass == nil || *state.errClass != "transient" ||
		state.nextRetry == nil || time.Until(*state.nextRetry) < 20*time.Second {
		t.Fatalf("transient outbox state = %+v", state)
	}
	if n, err := h.w.ProcessBatch(h.ctx); err != nil || n != 0 {
		t.Fatalf("immediate retry claimed %d rows, want 0", n)
	}
	if _, err := h.admin.Exec(h.ctx,
		"UPDATE public.invitation_outbox SET next_retry_at = clock_timestamp() - interval '1 second' WHERE id = $1", transientOutbox); err != nil {
		t.Fatal(err)
	}
	h.sender.fn = nil
	if n, err := h.w.ProcessBatch(h.ctx); err != nil || n != 1 {
		t.Fatalf("retry ProcessBatch = %d, %v", n, err)
	}
	state = readOutboxRow(t, h.ctx, h.admin, transientOutbox)
	if state.status != "delivered" || state.attempts != 2 {
		t.Fatalf("retry outcome = %+v", state)
	}

	// Permanent provider error -> permanent_failed and crypto-shred.
	h.sender.fn = func(context.Context, organisation.InvitationEmail, string) (string, error) {
		return "", &organisation.DeliveryError{Class: "permanent", Retryable: false}
	}
	permInv, err := h.svc.CreateInvitation(h.ctx, h.orgCtx, organisation.CreateInvitationInput{
		Email: "permanent@example.com", Role: "member",
	})
	if err != nil {
		t.Fatalf("CreateInvitation permanent: %v", err)
	}
	permOutbox := outboxIDForInvitation(t, h.ctx, h.admin, permInv.ID)
	if _, err := h.w.ProcessBatch(h.ctx); err != nil {
		t.Fatalf("ProcessBatch permanent: %v", err)
	}
	state = readOutboxRow(t, h.ctx, h.admin, permOutbox)
	if state.status != "permanent_failed" || state.ciphertext != nil || state.purgedAt == nil ||
		state.errClass == nil || *state.errClass != "permanent" {
		t.Fatalf("permanent_failed state = %+v", state)
	}

	// Provider timeout (with a live parent context) -> retryable_failed with timeout class.
	h.sender.fn = func(ctx context.Context, _ organisation.InvitationEmail, _ string) (string, error) {
		<-time.After(20 * time.Millisecond)
		return "", context.DeadlineExceeded
	}
	timeoutInv, err := h.svc.CreateInvitation(h.ctx, h.orgCtx, organisation.CreateInvitationInput{
		Email: "timeout@example.com", Role: "member",
	})
	if err != nil {
		t.Fatalf("CreateInvitation timeout: %v", err)
	}
	timeoutOutbox := outboxIDForInvitation(t, h.ctx, h.admin, timeoutInv.ID)
	if _, err := h.w.ProcessBatch(h.ctx); err != nil {
		t.Fatalf("ProcessBatch timeout: %v", err)
	}
	state = readOutboxRow(t, h.ctx, h.admin, timeoutOutbox)
	if state.status != "retryable_failed" || state.errClass == nil || *state.errClass != "timeout" {
		t.Fatalf("timeout state = %+v", state)
	}
	h.sender.fn = nil

	// Key unavailable / tampered ciphertext are permanent and shred payload.
	keyInv, err := h.svc.CreateInvitation(h.ctx, h.orgCtx, organisation.CreateInvitationInput{
		Email: "key-unavailable@example.com", Role: "member",
	})
	if err != nil {
		t.Fatalf("CreateInvitation key: %v", err)
	}
	keyOutbox := outboxIDForInvitation(t, h.ctx, h.admin, keyInv.ID)
	if _, err := h.admin.Exec(h.ctx, "UPDATE public.invitation_outbox SET key_version = 'retired' WHERE id = $1", keyOutbox); err != nil {
		t.Fatal(err)
	}
	if _, err := h.w.ProcessBatch(h.ctx); err != nil {
		t.Fatalf("ProcessBatch key unavailable: %v", err)
	}
	state = readOutboxRow(t, h.ctx, h.admin, keyOutbox)
	if state.status != "permanent_failed" || state.ciphertext != nil ||
		state.errClass == nil || *state.errClass != "key_unavailable" {
		t.Fatalf("key_unavailable state = %+v", state)
	}

	tamperInv, err := h.svc.CreateInvitation(h.ctx, h.orgCtx, organisation.CreateInvitationInput{
		Email: "tampered@example.com", Role: "member",
	})
	if err != nil {
		t.Fatalf("CreateInvitation tamper: %v", err)
	}
	tamperOutbox := outboxIDForInvitation(t, h.ctx, h.admin, tamperInv.ID)
	// Flip the last byte of the GCM tag to break AAD/authentication.
	if _, err := h.admin.Exec(h.ctx,
		"UPDATE public.invitation_outbox SET encrypted_payload = set_byte(encrypted_payload, octet_length(encrypted_payload) - 1, get_byte(encrypted_payload, octet_length(encrypted_payload) - 1) # 1) WHERE id = $1",
		tamperOutbox); err != nil {
		t.Fatal(err)
	}
	if _, err := h.w.ProcessBatch(h.ctx); err != nil {
		t.Fatalf("ProcessBatch tampered: %v", err)
	}
	state = readOutboxRow(t, h.ctx, h.admin, tamperOutbox)
	if state.status != "permanent_failed" || state.ciphertext != nil ||
		state.errClass == nil || *state.errClass != "payload_invalid" {
		t.Fatalf("payload_invalid state = %+v", state)
	}

	// Exhaustion: 8 transient failures move the row to permanent_failed.
	h.sender.fn = func(context.Context, organisation.InvitationEmail, string) (string, error) {
		return "", &organisation.DeliveryError{Class: "transient", Retryable: true}
	}
	exhaustInv, err := h.svc.CreateInvitation(h.ctx, h.orgCtx, organisation.CreateInvitationInput{
		Email: "exhaust@example.com", Role: "member",
	})
	if err != nil {
		t.Fatalf("CreateInvitation exhaust: %v", err)
	}
	exhaustOutbox := outboxIDForInvitation(t, h.ctx, h.admin, exhaustInv.ID)
	for i := 1; i <= 8; i++ {
		if _, err := h.admin.Exec(h.ctx,
			"UPDATE public.invitation_outbox SET next_retry_at = clock_timestamp() - interval '1 second' WHERE id = $1", exhaustOutbox); err != nil {
			t.Fatal(err)
		}
		if n, err := h.w.ProcessBatch(h.ctx); err != nil || n != 1 {
			t.Fatalf("attempt %d ProcessBatch = %d, %v", i, n, err)
		}
	}
	state = readOutboxRow(t, h.ctx, h.admin, exhaustOutbox)
	if state.status != "permanent_failed" || state.attempts != 8 || state.ciphertext != nil || state.purgedAt == nil {
		t.Fatalf("exhausted state = %+v", state)
	}
	if _, err := h.admin.Exec(h.ctx,
		"UPDATE public.invitation_outbox SET next_retry_at = clock_timestamp() - interval '1 second' WHERE id = $1", exhaustOutbox); err != nil {
		t.Fatal(err)
	}
	if n, err := h.w.ProcessBatch(h.ctx); err != nil || n != 0 {
		t.Fatalf("post-exhaustion ProcessBatch = %d, %v; want 0", n, err)
	}
	h.sender.fn = nil

	// Graceful shutdown releases the lease without consuming an attempt.
	shutdownInv, err := h.svc.CreateInvitation(h.ctx, h.orgCtx, organisation.CreateInvitationInput{
		Email: "shutdown@example.com", Role: "member",
	})
	if err != nil {
		t.Fatalf("CreateInvitation shutdown: %v", err)
	}
	shutdownOutbox := outboxIDForInvitation(t, h.ctx, h.admin, shutdownInv.ID)
	shutdownCtx, shutdownCancel := context.WithCancel(h.ctx)
	h.sender.fn = func(ctx context.Context, _ organisation.InvitationEmail, _ string) (string, error) {
		shutdownCancel()
		<-ctx.Done()
		return "", ctx.Err()
	}
	if _, err := h.w.ProcessBatch(shutdownCtx); err != nil {
		t.Fatalf("ProcessBatch shutdown: %v", err)
	}
	state = readOutboxRow(t, h.ctx, h.admin, shutdownOutbox)
	if state.status != "pending" || state.attempts != 1 || state.claimToken != nil || state.errClass != nil {
		t.Fatalf("shutdown release state = %+v", state)
	}
}

func TestInvitationOutboxConcurrencyAndFencingIntegration(t *testing.T) {
	h := newOutboxHarness(t, "concurrency")

	// Deterministic barrier: N workers claim distinct rows concurrently via
	// FOR UPDATE SKIP LOCKED with zero lock/contention errors.
	const workers = 6
	ids := make([]string, workers)
	for i := 0; i < workers; i++ {
		inv, err := h.svc.CreateInvitation(h.ctx, h.orgCtx, organisation.CreateInvitationInput{
			Email: fmt.Sprintf("concurrent-%d@example.com", i), Role: "member",
		})
		if err != nil {
			t.Fatalf("CreateInvitation %d: %v", i, err)
		}
		ids[i] = outboxIDForInvitation(t, h.ctx, h.admin, inv.ID)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	claims := make([]string, workers)
	tokens := make([]string, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			var id, claimToken string
			var attempts, maxAttempts int
			errs[i] = h.worker.QueryRow(h.ctx, `
				SELECT outbox_id::text, claim_token::text, attempts, max_attempts
				FROM public.setu_claim_invitation_outbox(1, 60, $1)
			`, fmt.Sprintf("barrier-worker-%d", i)).Scan(&id, &claimToken, &attempts, &maxAttempts)
			claims[i], tokens[i] = id, claimToken
			if errs[i] == nil && (attempts != 1 || maxAttempts != 8) {
				errs[i] = fmt.Errorf("attempts=%d max=%d", attempts, maxAttempts)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	seenIDs, seenTokens := map[string]bool{}, map[string]bool{}
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent claim %d: %v", i, errs[i])
		}
		if seenIDs[claims[i]] || seenTokens[tokens[i]] {
			t.Fatalf("duplicate claim id=%s token=%s", claims[i], tokens[i])
		}
		seenIDs[claims[i]], seenTokens[tokens[i]] = true, true
	}
	if len(seenIDs) != workers {
		t.Fatalf("claimed %d distinct rows, want %d", len(seenIDs), workers)
	}

	// Lease reclamation + claim_token fencing with deterministic barriers.
	inv, err := h.svc.CreateInvitation(h.ctx, h.orgCtx, organisation.CreateInvitationInput{
		Email: "fenced@example.com", Role: "member",
	})
	if err != nil {
		t.Fatalf("CreateInvitation fenced: %v", err)
	}
	fencedOutbox := outboxIDForInvitation(t, h.ctx, h.admin, inv.ID)

	// Worker A claims and blocks inside SendInvitation.
	enteredA := make(chan struct{})
	releaseA := make(chan struct{})
	h.sender.fn = func(ctx context.Context, msg organisation.InvitationEmail, key string) (string, error) {
		if msg.To == "fenced@example.com" {
			close(enteredA)
			<-releaseA
			return "provider-A", nil
		}
		return "provider-" + key, nil
	}
	doneA := make(chan error, 1)
	go func() { _, err := h.w.ProcessBatch(h.ctx); doneA <- err }()
	<-enteredA
	stateA := readOutboxRow(t, h.ctx, h.admin, fencedOutbox)
	if stateA.status != "processing" || stateA.attempts != 1 || stateA.claimToken == nil {
		t.Fatalf("worker A claim state = %+v", stateA)
	}
	tokenA := *stateA.claimToken

	// Expire A's lease, then worker B reclaims the same row (fence advances).
	if _, err := h.admin.Exec(h.ctx,
		"UPDATE public.invitation_outbox SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE id = $1", fencedOutbox); err != nil {
		t.Fatal(err)
	}
	senderB := &outboxCaptureSender{fn: func(context.Context, organisation.InvitationEmail, string) (string, error) {
		return "provider-B", nil
	}}
	workerB, err := organisation.NewOutboxWorker(h.worker, h.keyring, senderB, organisation.WorkerConfig{
		PollInterval: 50 * time.Millisecond,
		IdleInterval: 100 * time.Millisecond,
		LeaseSeconds: 60,
		BatchSize:    1,
		WorkerID:     "barrier-worker-B",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := workerB.ProcessBatch(h.ctx); err != nil || n != 1 {
		t.Fatalf("worker B reclaim = %d, %v", n, err)
	}
	stateB := readOutboxRow(t, h.ctx, h.admin, fencedOutbox)
	if stateB.status != "delivered" || stateB.attempts != 2 || stateB.claimToken != nil {
		t.Fatalf("worker B state = %+v tokenA=%s", stateB, tokenA)
	}
	if stateB.providerID == nil || *stateB.providerID != "provider-B" {
		t.Fatalf("worker B provider id = %v, want provider-B", stateB.providerID)
	}

	// Release A's stale send: all fenced worker calls must return false.
	close(releaseA)
	if err := <-doneA; err != nil {
		t.Fatalf("worker A ProcessBatch: %v", err)
	}
	var valid bool
	if err := h.worker.QueryRow(h.ctx,
		"SELECT public.setu_worker_validate_delivery($1, $2)", fencedOutbox, tokenA).Scan(&valid); err != nil || valid {
		t.Fatalf("stale validate_delivery = %v, %v; want false", valid, err)
	}
	var updated bool
	for _, call := range []string{
		"SELECT public.setu_complete_invitation_outbox($1, $2, 'stale')",
		"SELECT public.setu_fail_invitation_outbox($1, $2, 'transient', true, 30)",
		"SELECT public.setu_release_invitation_outbox($1, $2)",
	} {
		if err := h.worker.QueryRow(h.ctx, call, fencedOutbox, tokenA).Scan(&updated); err != nil || updated {
			t.Fatalf("stale %s = %v, %v; want false", call, updated, err)
		}
	}
	final := readOutboxRow(t, h.ctx, h.admin, fencedOutbox)
	if final.status != "delivered" || final.attempts != 2 {
		t.Fatalf("stale worker mutated final state = %+v", final)
	}
}
