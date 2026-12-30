//go:build integration

package database_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/setu/internal/organisation"
	. "example.com/setu/internal/platform/database"
)

// invTsSession owns one dedicated backend connection and its open transaction
// so concurrent tests never depend on pool slot scheduling.
type invTsSession struct {
	conn *pgxpool.Conn
	tx   pgx.Tx
}

func (s *invTsSession) close() {
	_ = s.tx.Rollback(context.Background())
	s.conn.Release()
}

func invTsBeginSession(t *testing.T, ctx context.Context, pool *pgxpool.Pool, setContext func(context.Context, pgx.Tx) error) *invTsSession {
	t.Helper()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatalf("acquire runtime connection: %v", err)
	}
	tx, err := conn.Begin(ctx)
	if err != nil {
		conn.Release()
		t.Fatalf("begin transaction: %v", err)
	}
	if err := setContext(ctx, tx); err != nil {
		_ = tx.Rollback(ctx)
		conn.Release()
		t.Fatalf("set transaction context: %v", err)
	}
	s := &invTsSession{conn: conn, tx: tx}
	t.Cleanup(s.close)
	return s
}

func invTsBeginOrgSession(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID, orgID string) *invTsSession {
	t.Helper()
	return invTsBeginSession(t, ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return SetOrganisationContext(ctx, tx, userID, orgID)
	})
}

func invTsBeginUserSession(t *testing.T, ctx context.Context, pool *pgxpool.Pool, userID string) *invTsSession {
	t.Helper()
	return invTsBeginSession(t, ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		return SetUserContext(ctx, tx, userID)
	})
}

// invTsLockInvitation takes a plain FOR UPDATE row lock without changing the
// tuple, exercising PostgreSQL's non-EPQ (TM_Ok) lock-wait path where timestamp
// evaluation relative to lock acquisition is decisive.
func invTsLockInvitation(t *testing.T, ctx context.Context, admin *pgxpool.Pool, invitationID string) (pgx.Tx, int32) {
	t.Helper()
	tx, err := admin.Begin(ctx)
	if err != nil {
		t.Fatalf("begin lock holder tx: %v", err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	var lockedID string
	if err := tx.QueryRow(ctx, "SELECT id::text FROM organisation_invitations WHERE id = $1 FOR UPDATE", invitationID).Scan(&lockedID); err != nil {
		t.Fatalf("lock invitation row %s: %v", invitationID, err)
	}
	if lockedID != invitationID {
		t.Fatalf("locked invitation %s, want %s", lockedID, invitationID)
	}
	var pid int32
	if err := tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
		t.Fatalf("read lock holder pid: %v", err)
	}
	return tx, pid
}

// invTsWaitForLockWaiters is an explicit condition-based barrier: it returns
// only once want distinct backends are transitively blocked behind blockerPID,
// or fails on deadline. No blind sleeps are used for ordering. Two reasons for
// the exact query shape:
//   - pg_blocking_pids is used rather than wait_event_type because PostgreSQL
//     hides wait_event_type/state from non-superuser roles observing another
//     role's session, whereas pg_blocking_pids is visible cross-role.
//   - Blockers are walked transitively because concurrent writers form chains:
//     e.g. create's UPDATE waits on holder's xid lock while revoke's FOR UPDATE
//     queues behind create on the tuple lock, so revoke's direct blocker is
//     create, not holder. UNION deduplicates and guarantees cycle termination.
func invTsWaitForLockWaiters(t *testing.T, admin *pgxpool.Pool, blockerPID int32, want int, label string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()

	for {
		var n int
		if err := admin.QueryRow(ctx, `
			WITH RECURSIVE blockers AS (
				SELECT $1::integer AS pid
				UNION
				SELECT a.pid
				FROM pg_catalog.pg_stat_activity AS a
				JOIN blockers AS b ON b.pid = ANY(pg_catalog.pg_blocking_pids(a.pid))
				WHERE a.datname = current_database()
				  AND a.pid <> pg_backend_pid()
			)
			SELECT count(*) - 1 FROM blockers
		`, blockerPID).Scan(&n); err != nil {
			if ctx.Err() != nil {
				t.Fatalf("timed out waiting for %d lock waiters for %s (query error %v)", want, label, err)
			}
			t.Fatalf("query pg_stat_activity for %s: %v", label, err)
		}
		if n >= want {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %d lock waiters for %s (last count %d)", want, label, n)
		case <-ticker.C:
		}
	}
}

// invTsAssertOrgInvariants checks persisted database invariants directly.
func invTsAssertOrgInvariants(t *testing.T, ctx context.Context, admin *pgxpool.Pool, orgID string) {
	t.Helper()
	var badTimestamps, dupPending int
	if err := admin.QueryRow(ctx, `
		SELECT count(*) FROM organisation_invitations
		WHERE organisation_id = $1
		  AND (
		      updated_at < created_at
		      OR expires_at <= created_at
		      OR (revoked_at IS NOT NULL AND (revoked_at < created_at OR accepted_at IS NOT NULL))
		      OR (accepted_at IS NOT NULL AND accepted_at < created_at)
		      OR (accepted_membership_id IS NOT NULL AND accepted_at IS NULL)
		  )
	`, orgID).Scan(&badTimestamps); err != nil {
		t.Fatalf("check invitation timestamp invariants: %v", err)
	}
	if err := admin.QueryRow(ctx, `
		SELECT count(*) FROM (
			SELECT email
			FROM organisation_invitations
			WHERE organisation_id = $1 AND accepted_at IS NULL AND revoked_at IS NULL
			GROUP BY email
			HAVING count(*) > 1
		) AS d
	`, orgID).Scan(&dupPending); err != nil {
		t.Fatalf("check pending-per-email invariant: %v", err)
	}
	if badTimestamps != 0 || dupPending != 0 {
		t.Fatalf("invitation invariants violated: bad_timestamps=%d duplicate_pending_emails=%d", badTimestamps, dupPending)
	}
}

func invTsHash(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

func invTsCallCreate(ctx context.Context, tx pgx.Tx, email, role string, hash []byte, ttlSeconds int) (string, time.Time, time.Time, error) {
	var id string
	var expiresAt, createdAt time.Time
	invitationID, err := organisation.NewUUID()
	if err != nil {
		return "", time.Time{}, time.Time{}, err
	}
	outboxID, err := organisation.NewUUID()
	if err != nil {
		return "", time.Time{}, time.Time{}, err
	}
	payload := bytes.Repeat([]byte{0x42}, organisation.EncryptedTokenBytes)
	err = tx.QueryRow(ctx, `
		SELECT invitation_id::text, invitation_expires_at, invitation_created_at
		FROM public.setu_reserve_invitation($1, $2, $3, $4, $5, $6, 'k1')
	`, email, role, hash, ttlSeconds, invitationID, outboxID).Scan(&id, &expiresAt, &createdAt)
	if err != nil {
		return "", time.Time{}, time.Time{}, err
	}
	if _, err := tx.Exec(ctx,
		"SELECT public.setu_insert_invitation_outbox($1, $2, 'k1', $3)",
		outboxID, invitationID, payload,
	); err != nil {
		return "", time.Time{}, time.Time{}, err
	}
	return id, expiresAt, createdAt, nil
}

func TestInvitationTimestampCreateConcurrencyIntegration(t *testing.T) {
	admin, runtime, _ := MigratedTestRuntimePool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	t.Run("reissue from transaction begun before prior commit", func(t *testing.T) {
		owner := insertActiveUser(t, ctx, admin, "ts-prebegin-owner@example.com", "Owner")
		orgID, _ := CreateOrgWithOwner(t, ctx, admin, "TS Prebegin Org", "ts-prebegin-org", owner)
		sender := &captureInvitationSender{}
		svc := newInvitationTestService(t, runtime, sender, time.Hour)
		orgCtx := mustResolveOrgContext(t, ctx, svc, owner, orgID)
		const email = "ts-prebegin@example.com"

		// T2 begins first so its now() is strictly earlier than T1's commit and
		// earlier than the created_at of the invitation T1 is about to insert.
		t2 := invTsBeginOrgSession(t, ctx, runtime, owner, orgID)
		var nowT2 time.Time
		if err := t2.tx.QueryRow(ctx, "SELECT pg_catalog.now()").Scan(&nowT2); err != nil {
			t.Fatalf("read T2 now(): %v", err)
		}

		inv1, err := svc.CreateInvitation(ctx, orgCtx, organisation.CreateInvitationInput{Email: email, Role: "member"})
		if err != nil {
			t.Fatalf("T1 CreateInvitation() error = %v", err)
		}
		var rowCreatedAfterNowT2 bool
		if err := admin.QueryRow(ctx, "SELECT created_at > $2 FROM organisation_invitations WHERE id = $1", inv1.ID, nowT2).Scan(&rowCreatedAfterNowT2); err != nil {
			t.Fatalf("compare R1 created_at with T2 now(): %v", err)
		}
		if !rowCreatedAfterNowT2 {
			t.Fatal("precondition failed: R1 created_at must be after T2 transaction start")
		}

		// T2's UPDATE statement takes a fresh READ COMMITTED snapshot now and sees
		// R1 committed by T1. With now() it writes revoked_at = nowT2 < created_at.
		id2, expires2, created2, err := invTsCallCreate(ctx, t2.tx, email, "member", invTsHash("ts-prebegin-token-2"), 3600)
		if err != nil {
			t.Fatalf("T2 setu_create_invitation() error = %v (want no 23514)", err)
		}
		if err := t2.tx.Commit(ctx); err != nil {
			t.Fatalf("commit T2: %v", err)
		}

		var revokedAt, updatedAt, createdAt time.Time
		if err := admin.QueryRow(ctx, "SELECT revoked_at, updated_at, created_at FROM organisation_invitations WHERE id = $1", inv1.ID).Scan(&revokedAt, &updatedAt, &createdAt); err != nil {
			t.Fatalf("load R1 timestamps: %v", err)
		}
		if revokedAt.Before(createdAt) {
			t.Errorf("R1 revoked_at %v before created_at %v", revokedAt, createdAt)
		}
		if updatedAt.Before(createdAt) {
			t.Errorf("R1 updated_at %v before created_at %v", updatedAt, createdAt)
		}
		if created2.Before(revokedAt) || !created2.After(createdAt) {
			t.Errorf("R2 created_at %v must be >= R1 revoked_at %v and > R1 created_at %v", created2, revokedAt, createdAt)
		}
		if !expires2.After(created2) {
			t.Errorf("R2 expires_at %v not after created_at %v", expires2, created2)
		}
		if id2 == inv1.ID {
			t.Errorf("reissue returned same invitation id %s", id2)
		}
		if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_invitations WHERE organisation_id = $1 AND email = $2 AND accepted_at IS NULL AND revoked_at IS NULL", orgID, email); got != 1 {
			t.Errorf("pending rows = %d, want 1", got)
		}
		invTsAssertOrgInvariants(t, ctx, admin, orgID)
	})

	for _, tc := range []struct {
		name          string
		tag           string
		holderCommits bool
	}{
		{name: "organisation-row lock contention released by holder commit", tag: "commit", holderCommits: true},
		{name: "organisation-row lock contention released by holder rollback", tag: "rollback", holderCommits: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			email := "ts-uniq-" + tc.tag + "@example.com"
			owner := insertActiveUser(t, ctx, admin, "ts-uniq-owner-"+tc.tag+"@example.com", "Owner")
			orgID, _ := CreateOrgWithOwner(t, ctx, admin, "TS Unique Org "+tc.tag, "ts-uniq-org-"+tc.tag, owner)

			// Holder inserts an uncommitted pending row and keeps its tx open.
			holder := invTsBeginOrgSession(t, ctx, runtime, owner, orgID)
			holderID, _, _, err := invTsCallCreate(ctx, holder.tx, email, "member", invTsHash("holder-"+email), 3600)
			if err != nil {
				t.Fatalf("holder create: %v", err)
			}
			var holderPID int32
			if err := holder.tx.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&holderPID); err != nil {
				t.Fatalf("holder pid: %v", err)
			}

			type workerOut struct {
				id  string
				err error
			}
			started := make(chan struct{})
			done := make(chan workerOut, 1)
			go func() {
				conn, err := runtime.Acquire(context.Background())
				if err != nil {
					done <- workerOut{err: err}
					return
				}
				defer conn.Release()
				tx, err := conn.Begin(context.Background())
				if err != nil {
					done <- workerOut{err: err}
					return
				}
				defer func() { _ = tx.Rollback(context.Background()) }()
				if err := SetOrganisationContext(context.Background(), tx, owner, orgID); err != nil {
					done <- workerOut{err: err}
					return
				}
				close(started)
				id, _, _, callErr := invTsCallCreate(context.Background(), tx, email, "member", invTsHash("worker-"+email), 3600)
				if callErr != nil {
					done <- workerOut{err: callErr}
					return
				}
				if commitErr := tx.Commit(context.Background()); commitErr != nil {
					done <- workerOut{err: commitErr}
					return
				}
				done <- workerOut{id: id}
			}()
			<-started

			// Explicit lock-wait barrier: worker's INSERT is blocked on holder's
			// uncommitted partial unique index entry before holder resolves it.
			invTsWaitForLockWaiters(t, admin, holderPID, 1, "concurrent reservation blocked on organisation row lock")

			if tc.holderCommits {
				if err := holder.tx.Commit(ctx); err != nil {
					t.Fatalf("commit holder: %v", err)
				}
			} else {
				if err := holder.tx.Rollback(ctx); err != nil {
					t.Fatalf("rollback holder: %v", err)
				}
			}

			var out workerOut
			select {
			case out = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("worker did not finish within 10s after holder lock release")
			}

			if tc.holderCommits {
				if out.err != nil {
					t.Fatalf("worker reissue error after holder commit = %v, want nil", out.err)
				}
				if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_invitations WHERE organisation_id = $1 AND email = $2 AND accepted_at IS NULL AND revoked_at IS NULL", orgID, email); got != 1 {
					t.Errorf("pending rows after holder commit = %d, want 1", got)
				}
				if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_invitations WHERE id = $1 AND accepted_at IS NULL AND revoked_at IS NULL", holderID); got != 0 {
					t.Errorf("holder invitation %s not revoked after reissue", holderID)
				}
			} else {
				if out.err != nil {
					t.Fatalf("worker create error after holder rollback = %v, want nil", out.err)
				}
				if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_invitations WHERE organisation_id = $1 AND email = $2 AND accepted_at IS NULL AND revoked_at IS NULL", orgID, email); got != 1 {
					t.Errorf("pending rows after holder rollback = %d, want 1", got)
				}
				if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_invitations WHERE id = $1 AND organisation_id = $2 AND accepted_at IS NULL AND revoked_at IS NULL", out.id, orgID); got != 1 {
					t.Errorf("worker invitation %s not the single pending row", out.id)
				}
			}
			invTsAssertOrgInvariants(t, ctx, admin, orgID)
		})
	}

	t.Run("reissue UPDATE blocked on FOR UPDATE row lock", func(t *testing.T) {
		owner := insertActiveUser(t, ctx, admin, "ts-cuplock-owner@example.com", "Owner")
		orgID, _ := CreateOrgWithOwner(t, ctx, admin, "TS Create Lock Org", "ts-create-lock-org", owner)
		sender := &captureInvitationSender{}
		svc := newInvitationTestService(t, runtime, sender, time.Hour)
		orgCtx := mustResolveOrgContext(t, ctx, svc, owner, orgID)
		const email = "ts-cuplock-target@example.com"

		// T2 begins before R0 exists so now()_T2 < R0.created_at.
		t2 := invTsBeginOrgSession(t, ctx, runtime, owner, orgID)
		var nowT2 time.Time
		if err := t2.tx.QueryRow(ctx, "SELECT pg_catalog.now()").Scan(&nowT2); err != nil {
			t.Fatalf("read T2 now(): %v", err)
		}
		inv0, err := svc.CreateInvitation(ctx, orgCtx, organisation.CreateInvitationInput{Email: email, Role: "member"})
		if err != nil {
			t.Fatalf("CreateInvitation() error = %v", err)
		}
		var afterBegin bool
		if err := admin.QueryRow(ctx, "SELECT created_at > $2 FROM organisation_invitations WHERE id = $1", inv0.ID, nowT2).Scan(&afterBegin); err != nil {
			t.Fatalf("compare R0 created_at with T2 now(): %v", err)
		}
		if !afterBegin {
			t.Fatal("precondition failed: R0 created_at must be after T2 transaction start")
		}

		// Pure FOR UPDATE lock (no tuple change) forces the non-EPQ (TM_Ok) path
		// once released, so timestamps cannot rely on EPQ re-evaluation.
		holderTx, holderPID := invTsLockInvitation(t, ctx, admin, inv0.ID)

		type createOut struct {
			id        string
			expiresAt time.Time
			createdAt time.Time
			err       error
		}
		done := make(chan createOut, 1)
		go func() {
			id, exp, cre, callErr := invTsCallCreate(context.Background(), t2.tx, email, "member", invTsHash("ts-cuplock-token-2"), 3600)
			done <- createOut{id: id, expiresAt: exp, createdAt: cre, err: callErr}
		}()

		invTsWaitForLockWaiters(t, admin, holderPID, 1, "create UPDATE blocked on FOR UPDATE row lock")
		if err := holderTx.Commit(ctx); err != nil {
			t.Fatalf("commit lock holder: %v", err)
		}
		var out createOut
		select {
		case out = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("create UPDATE did not finish within 10s after lock release")
		}
		if out.err != nil {
			t.Fatalf("setu_create_invitation() under row lock error = %v (want no 23514)", out.err)
		}
		if err := t2.tx.Commit(ctx); err != nil {
			t.Fatalf("commit T2: %v", err)
		}

		var revokedAt, updatedAt, createdAt time.Time
		if err := admin.QueryRow(ctx, "SELECT revoked_at, updated_at, created_at FROM organisation_invitations WHERE id = $1", inv0.ID).Scan(&revokedAt, &updatedAt, &createdAt); err != nil {
			t.Fatalf("load R0 timestamps: %v", err)
		}
		if revokedAt.Before(createdAt) || updatedAt.Before(createdAt) {
			t.Errorf("R0 timestamps inverted: created=%v updated=%v revoked=%v", createdAt, updatedAt, revokedAt)
		}
		if out.createdAt.Before(revokedAt) || !out.createdAt.After(createdAt) {
			t.Errorf("R_new created_at %v must be >= R0 revoked_at %v and > R0 created_at %v", out.createdAt, revokedAt, createdAt)
		}
		if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_invitations WHERE organisation_id = $1 AND email = $2 AND accepted_at IS NULL AND revoked_at IS NULL", orgID, email); got != 1 {
			t.Errorf("pending rows = %d, want 1", got)
		}
		invTsAssertOrgInvariants(t, ctx, admin, orgID)
	})

	t.Run("service concurrent creation storm", func(t *testing.T) {
		owner := insertActiveUser(t, ctx, admin, "ts-storm-owner@example.com", "Owner")
		orgID, _ := CreateOrgWithOwner(t, ctx, admin, "TS Storm Org", "ts-storm-org", owner)
		sender := &captureInvitationSender{}
		svc := newInvitationTestService(t, runtime, sender, time.Hour)
		orgCtx := mustResolveOrgContext(t, ctx, svc, owner, orgID)

		const workers = 12
		for round := 0; round < 4; round++ {
			email := fmt.Sprintf("ts-storm-%d@example.com", round)
			var wg sync.WaitGroup
			start := make(chan struct{})
			errs := make(chan error, workers)
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_, err := svc.CreateInvitation(context.Background(), orgCtx, organisation.CreateInvitationInput{Email: email, Role: "member"})
					errs <- err
				}()
			}
			close(start)
			wg.Wait()
			close(errs)

			for err := range errs {
				if err != nil && !errors.Is(err, organisation.ErrInvitationExists) {
					t.Errorf("round %d concurrent create error = %v, want nil or ErrInvitationExists", round, err)
				}
			}
			if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_invitations WHERE organisation_id = $1 AND email = $2 AND accepted_at IS NULL AND revoked_at IS NULL", orgID, email); got != 1 {
				t.Errorf("round %d pending rows = %d, want 1", round, got)
			}
			invTsAssertOrgInvariants(t, ctx, admin, orgID)
		}
	})
}

func TestInvitationTimestampRevokeAndAcceptConcurrencyIntegration(t *testing.T) {
	admin, runtime, _ := MigratedTestRuntimePool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	t.Run("revoke under FOR UPDATE lock contention from transaction begun before invitation creation", func(t *testing.T) {
		owner := insertActiveUser(t, ctx, admin, "ts-rev-owner@example.com", "Owner")
		orgID, _ := CreateOrgWithOwner(t, ctx, admin, "TS Revoke Org", "ts-revoke-org", owner)
		sender := &captureInvitationSender{}
		svc := newInvitationTestService(t, runtime, sender, time.Hour)
		orgCtx := mustResolveOrgContext(t, ctx, svc, owner, orgID)
		const email = "ts-rev-target@example.com"

		// Revoker transaction begins before the invitation row exists.
		revTx := invTsBeginOrgSession(t, ctx, runtime, owner, orgID)
		var nowRev time.Time
		if err := revTx.tx.QueryRow(ctx, "SELECT pg_catalog.now()").Scan(&nowRev); err != nil {
			t.Fatalf("read revoker now(): %v", err)
		}
		inv, err := svc.CreateInvitation(ctx, orgCtx, organisation.CreateInvitationInput{Email: email, Role: "member"})
		if err != nil {
			t.Fatalf("CreateInvitation() error = %v", err)
		}
		var afterBegin bool
		if err := admin.QueryRow(ctx, "SELECT created_at > $2 FROM organisation_invitations WHERE id = $1", inv.ID, nowRev).Scan(&afterBegin); err != nil {
			t.Fatalf("compare invitation created_at with revoker now(): %v", err)
		}
		if !afterBegin {
			t.Fatal("precondition failed: invitation created_at must be after revoker transaction start")
		}

		// Holder takes a pure FOR UPDATE lock (no tuple change -> TM_Ok path).
		holderTx, holderPID := invTsLockInvitation(t, ctx, admin, inv.ID)

		type revokeOut struct {
			id  string
			ts  time.Time
			err error
		}
		done := make(chan revokeOut, 1)
		go func() {
			var out revokeOut
			out.err = revTx.tx.QueryRow(context.Background(), `
				SELECT invitation_id::text, revoked_at
				FROM public.setu_revoke_invitation($1)
			`, inv.ID).Scan(&out.id, &out.ts)
			done <- out
		}()

		invTsWaitForLockWaiters(t, admin, holderPID, 1, "revoke blocked on FOR UPDATE row lock")
		if err := holderTx.Commit(ctx); err != nil {
			t.Fatalf("commit lock holder: %v", err)
		}

		var out revokeOut
		select {
		case out = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("revoke did not finish within 10s after lock release")
		}
		if out.err != nil {
			t.Fatalf("setu_revoke_invitation() error = %v (want no 23514)", out.err)
		}
		if err := revTx.tx.Commit(ctx); err != nil {
			t.Fatalf("commit revoker tx: %v", err)
		}

		var dbRevokedAt, dbUpdatedAt, dbCreatedAt time.Time
		if err := admin.QueryRow(ctx, "SELECT revoked_at, updated_at, created_at FROM organisation_invitations WHERE id = $1", inv.ID).Scan(&dbRevokedAt, &dbUpdatedAt, &dbCreatedAt); err != nil {
			t.Fatalf("load revoked invitation row: %v", err)
		}
		if dbRevokedAt.Before(dbCreatedAt) {
			t.Errorf("revoked_at %v before created_at %v", dbRevokedAt, dbCreatedAt)
		}
		if !dbUpdatedAt.Equal(dbRevokedAt) || !out.ts.Equal(dbRevokedAt) {
			t.Errorf("revoke timestamps mismatch: db updated_at=%v db revoked_at=%v returned=%v", dbUpdatedAt, dbRevokedAt, out.ts)
		}
		if out.id != inv.ID {
			t.Errorf("revoke returned id %s, want %s", out.id, inv.ID)
		}
		// Revoking again must still report not-pending (single revocation contract).
		err = svc.RevokeInvitation(ctx, orgCtx, inv.ID)
		if !errors.Is(err, organisation.ErrInvitationNotPending) {
			t.Errorf("second RevokeInvitation() error = %v, want ErrInvitationNotPending", err)
		}
		invTsAssertOrgInvariants(t, ctx, admin, orgID)
	})

	t.Run("concurrent revoke vs create under shared row lock barrier", func(t *testing.T) {
		owner := insertActiveUser(t, ctx, admin, "ts-rvc-owner@example.com", "Owner")
		orgID, _ := CreateOrgWithOwner(t, ctx, admin, "TS RevCreate Org", "ts-revcreate-org", owner)
		sender := &captureInvitationSender{}
		svc := newInvitationTestService(t, runtime, sender, time.Hour)
		orgCtx := mustResolveOrgContext(t, ctx, svc, owner, orgID)

		for round := 0; round < 4; round++ {
			email := fmt.Sprintf("ts-rvc-%d@example.com", round)
			inv, err := svc.CreateInvitation(ctx, orgCtx, organisation.CreateInvitationInput{Email: email, Role: "member"})
			if err != nil {
				t.Fatalf("round %d initial CreateInvitation: %v", round, err)
			}
			holderTx, holderPID := invTsLockInvitation(t, ctx, admin, inv.ID)

			start := make(chan struct{})
			revokeErrCh := make(chan error, 1)
			createErrCh := make(chan error, 1)
			go func() {
				<-start
				revokeErrCh <- svc.RevokeInvitation(context.Background(), orgCtx, inv.ID)
			}()
			go func() {
				<-start
				_, err := svc.CreateInvitation(context.Background(), orgCtx, organisation.CreateInvitationInput{Email: email, Role: "member"})
				createErrCh <- err
			}()
			close(start)

			// Barrier: both callers are provably blocked on holder's row lock
			// simultaneously before holder releases it.
			invTsWaitForLockWaiters(t, admin, holderPID, 2, fmt.Sprintf("revoke+create round %d", round))
			if err := holderTx.Commit(ctx); err != nil {
				t.Fatalf("round %d commit lock holder: %v", round, err)
			}

			revokeErr := <-revokeErrCh
			createErr := <-createErrCh
			if createErr != nil {
				t.Errorf("round %d concurrent create error = %v, want nil", round, createErr)
			}
			if revokeErr != nil && !errors.Is(revokeErr, organisation.ErrInvitationNotPending) {
				t.Errorf("round %d concurrent revoke error = %v, want nil or ErrInvitationNotPending", round, revokeErr)
			}
			// Exactly one pending invitation must remain: revoke only targets the
			// old id and create atomically revokes old + inserts new.
			if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_invitations WHERE organisation_id = $1 AND email = $2 AND accepted_at IS NULL AND revoked_at IS NULL", orgID, email); got != 1 {
				t.Errorf("round %d pending rows = %d, want 1", round, got)
			}
			invTsAssertOrgInvariants(t, ctx, admin, orgID)
		}
	})

	t.Run("concurrent acceptance from transaction begun before invitation creation under lock contention", func(t *testing.T) {
		owner := insertActiveUser(t, ctx, admin, "ts-acc-owner@example.com", "Owner")
		orgID, _ := CreateOrgWithOwner(t, ctx, admin, "TS Accept Org", "ts-accept-org", owner)
		invitee := insertActiveUser(t, ctx, admin, "ts-acc-invitee@example.com", "Invitee")
		sender := &captureInvitationSender{}
		svc := newInvitationTestService(t, runtime, sender, time.Hour)
		orgCtx := mustResolveOrgContext(t, ctx, svc, owner, orgID)

		accTx := invTsBeginUserSession(t, ctx, runtime, invitee)
		var nowAcc time.Time
		if err := accTx.tx.QueryRow(ctx, "SELECT pg_catalog.now()").Scan(&nowAcc); err != nil {
			t.Fatalf("read acceptor now(): %v", err)
		}

		inv, err := svc.CreateInvitation(ctx, orgCtx, organisation.CreateInvitationInput{Email: "ts-acc-invitee@example.com", Role: "member"})
		if err != nil {
			t.Fatalf("CreateInvitation() error = %v", err)
		}
		token := sender.last(t).Token
		tokenHash := invTsHash(token)
		var afterBegin bool
		if err := admin.QueryRow(ctx, "SELECT created_at > $2 FROM organisation_invitations WHERE id = $1", inv.ID, nowAcc).Scan(&afterBegin); err != nil {
			t.Fatalf("compare invitation created_at with acceptor now(): %v", err)
		}
		if !afterBegin {
			t.Fatal("precondition failed: invitation created_at must be after acceptor transaction start")
		}

		holderTx, holderPID := invTsLockInvitation(t, ctx, admin, inv.ID)
		membershipCh := make(chan string, 1)
		errCh := make(chan error, 1)
		go func() {
			var membershipID string
			err := accTx.tx.QueryRow(context.Background(), `
				SELECT membership_id::text FROM public.setu_accept_invitation($1)
			`, tokenHash).Scan(&membershipID)
			membershipCh <- membershipID
			errCh <- err
		}()

		invTsWaitForLockWaiters(t, admin, holderPID, 1, "accept blocked on FOR UPDATE row lock")
		if err := holderTx.Commit(ctx); err != nil {
			t.Fatalf("commit lock holder: %v", err)
		}
		membershipID := <-membershipCh
		accErr := <-errCh
		if accErr != nil {
			t.Fatalf("setu_accept_invitation() error = %v (want no 23514)", accErr)
		}
		if err := accTx.tx.Commit(ctx); err != nil {
			t.Fatalf("commit acceptor tx: %v", err)
		}

		var acceptedAt, updatedAt, createdAt time.Time
		var acceptedMembershipID string
		if err := admin.QueryRow(ctx, "SELECT accepted_at, updated_at, created_at, accepted_membership_id::text FROM organisation_invitations WHERE id = $1", inv.ID).Scan(&acceptedAt, &updatedAt, &createdAt, &acceptedMembershipID); err != nil {
			t.Fatalf("load accepted invitation: %v", err)
		}
		if acceptedAt.Before(createdAt) {
			t.Errorf("accepted_at %v before created_at %v", acceptedAt, createdAt)
		}
		if updatedAt.Before(createdAt) || !updatedAt.Equal(acceptedAt) {
			t.Errorf("updated_at %v must equal accepted_at %v and be >= created_at %v", updatedAt, acceptedAt, createdAt)
		}
		if acceptedMembershipID != membershipID {
			t.Errorf("accepted_membership_id %s != returned membership_id %s", acceptedMembershipID, membershipID)
		}
		if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_memberships WHERE organisation_id = $1 AND user_id = $2", orgID, invitee); got != 1 {
			t.Errorf("membership count = %d, want 1", got)
		}
		invTsAssertOrgInvariants(t, ctx, admin, orgID)
	})

	t.Run("invitation expiring while blocked on row lock is rejected at lock-acquisition time", func(t *testing.T) {
		owner := insertActiveUser(t, ctx, admin, "ts-exp-owner@example.com", "Owner")
		orgID, _ := CreateOrgWithOwner(t, ctx, admin, "TS Expire Org", "ts-expire-org", owner)
		invitee := insertActiveUser(t, ctx, admin, "ts-exp-invitee@example.com", "Expire Invitee")
		sender := &captureInvitationSender{}
		svc := newInvitationTestService(t, runtime, sender, time.Hour)
		orgCtx := mustResolveOrgContext(t, ctx, svc, owner, orgID)

		inv, err := svc.CreateInvitation(ctx, orgCtx, organisation.CreateInvitationInput{Email: "ts-exp-invitee@example.com", Role: "member"})
		if err != nil {
			t.Fatalf("CreateInvitation() error = %v", err)
		}
		tokenHash := invTsHash(sender.last(t).Token)

		// Expiry 300ms in the future; transaction timestamp is still before it.
		if _, err := admin.Exec(ctx, "UPDATE organisation_invitations SET expires_at = pg_catalog.clock_timestamp() + interval '300 milliseconds' WHERE id = $1", inv.ID); err != nil {
			t.Fatalf("set short expiry: %v", err)
		}
		accTx := invTsBeginUserSession(t, ctx, runtime, invitee)
		var nowAcc, expiresAt time.Time
		if err := accTx.tx.QueryRow(ctx, "SELECT pg_catalog.now()").Scan(&nowAcc); err != nil {
			t.Fatalf("read acceptor now(): %v", err)
		}
		// Read expires_at via admin: setu_runtime has no organisation context in
		// an acceptor transaction, so RLS hides invitation rows from it.
		if err := admin.QueryRow(ctx, "SELECT expires_at FROM organisation_invitations WHERE id = $1", inv.ID).Scan(&expiresAt); err != nil {
			t.Fatalf("read invitation expires_at: %v", err)
		}
		if !nowAcc.Before(expiresAt) {
			t.Fatal("precondition failed: transaction now() must be before expires_at")
		}

		holderTx, holderPID := invTsLockInvitation(t, ctx, admin, inv.ID)
		errCh := make(chan error, 1)
		go func() {
			var membershipID string
			err := accTx.tx.QueryRow(context.Background(), `
				SELECT membership_id::text FROM public.setu_accept_invitation($1)
			`, tokenHash).Scan(&membershipID)
			errCh <- err
		}()

		invTsWaitForLockWaiters(t, admin, holderPID, 1, "expiring accept blocked on row lock")

		// Deterministic wall-clock predicate wait (not an arbitrary sleep): poll
		// PostgreSQL's clock until expires_at has actually passed.
		pollCtx, cancelPoll := context.WithTimeout(ctx, 5*time.Second)
		defer cancelPoll()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			var expired bool
			if err := admin.QueryRow(pollCtx, "SELECT pg_catalog.clock_timestamp() > (SELECT expires_at FROM organisation_invitations WHERE id = $1)", inv.ID).Scan(&expired); err != nil {
				t.Fatalf("poll wall-clock expiry: %v", err)
			}
			if expired {
				break
			}
			select {
			case <-pollCtx.Done():
				t.Fatal("timed out waiting for invitation wall-clock expiry")
			case <-ticker.C:
			}
		}

		if err := holderTx.Commit(ctx); err != nil {
			t.Fatalf("commit lock holder: %v", err)
		}
		accErr := <-errCh
		var pgErr *pgconn.PgError
		if !errors.As(accErr, &pgErr) || pgErr.Code != "P0001" || pgErr.Message != "setu_invalid_invitation" {
			t.Fatalf("accept after lock-wait expiry error = %v, want P0001 setu_invalid_invitation", accErr)
		}
		_ = accTx.tx.Rollback(ctx)

		if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_invitations WHERE id = $1 AND accepted_at IS NULL AND accepted_membership_id IS NULL", inv.ID); got != 1 {
			t.Errorf("invitation must remain unaccepted after expiry rejection (matched %d rows)", got)
		}
		if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_memberships WHERE organisation_id = $1 AND user_id = $2", orgID, invitee); got != 0 {
			t.Errorf("membership count after expired acceptance = %d, want 0", got)
		}
		invTsAssertOrgInvariants(t, ctx, admin, orgID)
	})

	t.Run("service concurrent acceptance storm preserves single membership", func(t *testing.T) {
		owner := insertActiveUser(t, ctx, admin, "ts-astorm-owner@example.com", "Owner")
		orgID, _ := CreateOrgWithOwner(t, ctx, admin, "TS Accept Storm Org", "ts-astorm-org", owner)
		sender := &captureInvitationSender{}
		svc := newInvitationTestService(t, runtime, sender, time.Hour)
		orgCtx := mustResolveOrgContext(t, ctx, svc, owner, orgID)

		const workers = 8
		for round := 0; round < 3; round++ {
			email := fmt.Sprintf("ts-astorm-%d@example.com", round)
			invitee := insertActiveUser(t, ctx, admin, email, "Storm Invitee")
			inv, err := svc.CreateInvitation(ctx, orgCtx, organisation.CreateInvitationInput{Email: email, Role: "member"})
			if err != nil {
				t.Fatalf("round %d CreateInvitation: %v", round, err)
			}
			token := sender.last(t).Token

			var wg sync.WaitGroup
			start := make(chan struct{})
			errs := make(chan error, workers)
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_, err := svc.AcceptInvitation(context.Background(), invitee, token)
					errs <- err
				}()
			}
			close(start)
			wg.Wait()
			close(errs)

			successes := 0
			for err := range errs {
				if err == nil {
					successes++
					continue
				}
				if !errors.Is(err, organisation.ErrInvitationInvalid) && !errors.Is(err, organisation.ErrAlreadyMember) {
					t.Errorf("round %d concurrent accept error = %v, want domain sentinel", round, err)
				}
			}
			if successes != 1 {
				t.Errorf("round %d accept successes = %d, want 1", round, successes)
			}
			var acceptedAt, createdAt, updatedAt time.Time
			if err := admin.QueryRow(ctx, "SELECT accepted_at, created_at, updated_at FROM organisation_invitations WHERE id = $1", inv.ID).Scan(&acceptedAt, &createdAt, &updatedAt); err != nil {
				t.Fatalf("load accepted invitation timestamps: %v", err)
			}
			if acceptedAt.Before(createdAt) || updatedAt.Before(createdAt) {
				t.Errorf("round %d accepted_at=%v updated_at=%v before created_at=%v", round, acceptedAt, updatedAt, createdAt)
			}
			if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_memberships WHERE organisation_id = $1 AND user_id = $2", orgID, invitee); got != 1 {
				t.Errorf("round %d memberships = %d, want 1", round, got)
			}
			invTsAssertOrgInvariants(t, ctx, admin, orgID)
		}
	})
}

func TestInvitationMigration000006ContractIntegration(t *testing.T) {
	admin, runtime, _ := MigratedTestRuntimePool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Exercise the 000006 contract in isolation by stepping back from 000007.
	contractMigrator, err := NewMigrator(RuntimeTestConfig(os.Getenv("SETU_TEST_DATABASE_URL")), filepath.Join("..", "..", "..", "migrations"))
	if err != nil {
		t.Fatalf("NewMigrator: %v", err)
	}
	t.Cleanup(func() { _, _ = contractMigrator.Close() })
	if err := contractMigrator.Steps(-1); err != nil {
		t.Fatalf("Steps(-1) 000007 down: %v", err)
	}
	t.Cleanup(func() {
		if err := contractMigrator.Up(); err != nil {
			t.Errorf("restore migration 000007: %v", err)
		}
	})

	functions := []string{
		"public.setu_create_invitation(text, text, bytea, integer)",
		"public.setu_revoke_invitation(uuid)",
		"public.setu_accept_invitation(bytea)",
	}
	assertFunctionAttributes := func(label string) {
		t.Helper()
		for _, sig := range functions {
			var definer, configOK, runtimeExec, publicExec, sameOwner bool
			if err := admin.QueryRow(ctx, `
				SELECT p.prosecdef,
				       COALESCE(p.proconfig @> ARRAY['search_path=""'], false),
				       pg_catalog.has_function_privilege('setu_runtime', p.oid, 'EXECUTE'),
				       EXISTS (
				           SELECT 1 FROM pg_catalog.aclexplode(
				               COALESCE(p.proacl, pg_catalog.acldefault('f', p.proowner))
				           ) AS a WHERE a.grantee = 0 AND a.privilege_type = 'EXECUTE'
				       ),
				       p.proowner = (SELECT proowner FROM pg_catalog.pg_proc WHERE oid = 'public.setu_transfer_ownership(uuid)'::regprocedure)
				FROM pg_catalog.pg_proc p
				WHERE p.oid = pg_catalog.to_regprocedure($1)
			`, sig).Scan(&definer, &configOK, &runtimeExec, &publicExec, &sameOwner); err != nil {
				t.Fatalf("%s: query function %s: %v", label, sig, err)
			}
			if !definer || !configOK || !runtimeExec || publicExec || !sameOwner {
				t.Errorf("%s: function %s attrs definer=%v searchPathOK=%v runtimeExec=%v publicExec=%v ownerPreserved=%v",
					label, sig, definer, configOK, runtimeExec, publicExec, sameOwner)
			}
		}
	}
	functionDefs := func() map[string]string {
		t.Helper()
		out := make(map[string]string, len(functions))
		for _, sig := range functions {
			var def string
			if err := admin.QueryRow(ctx, "SELECT pg_catalog.pg_get_functiondef(pg_catalog.to_regprocedure($1))", sig).Scan(&def); err != nil {
				t.Fatalf("pg_get_functiondef(%s): %v", sig, err)
			}
			out[sig] = def
		}
		return out
	}
	assertVersion := func(want uint) {
		t.Helper()
		var v int64
		var dirty bool
		if err := admin.QueryRow(ctx, "SELECT version, dirty FROM schema_migrations").Scan(&v, &dirty); err != nil {
			t.Fatalf("read schema_migrations: %v", err)
		}
		if v != int64(want) || dirty {
			t.Fatalf("schema_migrations = (%d, %v), want (%d, false)", v, dirty, want)
		}
	}

	assertFunctionAttributes("version 6")
	assertVersion(6)
	initialDefs := functionDefs()
	for _, sig := range functions {
		if strings.Contains(initialDefs[sig], "now()") || !strings.Contains(initialDefs[sig], "clock_timestamp()") {
			t.Errorf("version 6 function %s must use clock_timestamp() and not now()", sig)
		}
	}
	// Note: VerifyRuntimeRole additionally asserts zero privileges on the
	// 000007 outbox table and is exercised at version 7 in role tests.

	// Schema constraints, defaults, RLS and runtime table privileges untouched.
	var checkCount int
	if err := admin.QueryRow(ctx, `
		SELECT count(*) FROM pg_catalog.pg_constraint
		WHERE conrelid = 'public.organisation_invitations'::regclass
		  AND convalidated
		  AND conname IN (
		      'organisation_invitations_expiry_check',
		      'organisation_invitations_revoked_check',
		      'organisation_invitations_timestamps_check',
		      'organisation_invitations_accepted_check'
		  )
	`).Scan(&checkCount); err != nil || checkCount != 4 {
		t.Errorf("timestamp/status CHECK constraints count = %d (err=%v), want 4 validated", checkCount, err)
	}
	var uniquePendingIdx, defaultsNow, rlsEnabled, rlsForced, hasSelect, hasInsert, hasUpdate, hasDelete bool
	if err := admin.QueryRow(ctx, `
		SELECT
			(SELECT indisunique FROM pg_catalog.pg_index WHERE indexrelid = 'public.organisation_invitations_one_pending_per_email_idx'::regclass),
			(SELECT count(*) = 2 FROM pg_catalog.pg_attrdef a JOIN pg_catalog.pg_attribute c ON c.attrelid = a.adrelid AND c.attnum = a.adnum
			  WHERE a.adrelid = 'public.organisation_invitations'::regclass AND c.attname IN ('created_at', 'updated_at') AND pg_catalog.pg_get_expr(a.adbin, a.adrelid) = 'now()'),
			(SELECT relrowsecurity FROM pg_catalog.pg_class WHERE oid = 'public.organisation_invitations'::regclass),
			(SELECT relforcerowsecurity FROM pg_catalog.pg_class WHERE oid = 'public.organisation_invitations'::regclass),
			pg_catalog.has_table_privilege('setu_runtime', 'public.organisation_invitations', 'SELECT'),
			pg_catalog.has_table_privilege('setu_runtime', 'public.organisation_invitations', 'INSERT'),
			pg_catalog.has_table_privilege('setu_runtime', 'public.organisation_invitations', 'UPDATE'),
			pg_catalog.has_table_privilege('setu_runtime', 'public.organisation_invitations', 'DELETE')
	`).Scan(&uniquePendingIdx, &defaultsNow, &rlsEnabled, &rlsForced, &hasSelect, &hasInsert, &hasUpdate, &hasDelete); err != nil {
		t.Fatalf("query table invariants: %v", err)
	}
	if !uniquePendingIdx || !defaultsNow || !rlsEnabled || rlsForced || !hasSelect || hasInsert || hasUpdate || hasDelete {
		t.Errorf("table invariants changed: uniqueIdx=%v defaultsNow=%v rls=%v forced=%v select=%v insert=%v update=%v delete=%v",
			uniquePendingIdx, defaultsNow, rlsEnabled, rlsForced, hasSelect, hasInsert, hasUpdate, hasDelete)
	}

	// Cross-tenant isolation and runtime privilege denial still enforced on the
	// modified functions.
	ownerA := insertActiveUser(t, ctx, admin, "ts-tenant-a@example.com", "Owner A")
	ownerB := insertActiveUser(t, ctx, admin, "ts-tenant-b@example.com", "Owner B")
	orgA, _ := CreateOrgWithOwner(t, ctx, admin, "TS Tenant A", "ts-tenant-a", ownerA)
	orgB, _ := CreateOrgWithOwner(t, ctx, admin, "TS Tenant B", "ts-tenant-b", ownerB)
	sender := &captureInvitationSender{}
	svc := newInvitationTestService(t, runtime, sender, time.Hour)
	ctxA := mustResolveOrgContext(t, ctx, svc, ownerA, orgA)
	ctxB := mustResolveOrgContext(t, ctx, svc, ownerB, orgB)

	invAID := invTsCreateV6(t, ctx, runtime, ctxA, "shared@example.com", "member")
	if err := svc.RevokeInvitation(ctx, ctxB, invAID); !errors.Is(err, organisation.ErrInvitationNotFound) {
		t.Errorf("cross-org RevokeInvitation error = %v, want ErrInvitationNotFound", err)
	}
	invTsCreateV6(t, ctx, runtime, ctxB, "shared@example.com", "member")
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_invitations WHERE id = $1 AND revoked_at IS NULL AND accepted_at IS NULL", invAID); got != 1 {
		t.Errorf("org A invitation revoked by org B create (pending matches %d)", got)
	}
	_, err = runtime.Exec(ctx, "UPDATE organisation_invitations SET revoked_at = now() WHERE id = $1", invAID)
	RequirePgError(t, err, "42501", "")
	invTsAssertOrgInvariants(t, ctx, admin, orgA)
	invTsAssertOrgInvariants(t, ctx, admin, orgB)

	// Lossless migration rollback/reapply: data rows survive untouched, exact
	// 000005 definitions restored on down, exact 000006 definitions restored on up.
	beforeDefs := functionDefs()
	cfg := RuntimeTestConfig(os.Getenv("SETU_TEST_DATABASE_URL"))
	m, err := NewMigrator(cfg, filepath.Join("..", "..", "..", "migrations"))
	if err != nil {
		t.Fatalf("NewMigrator: %v", err)
	}
	defer func() {
		srcErr, dbErr := m.Close()
		if srcErr != nil || dbErr != nil {
			t.Errorf("close migrator: %v / %v", srcErr, dbErr)
		}
	}()

	if err := m.Steps(-1); err != nil {
		t.Fatalf("Steps(-1) 000006 down: %v", err)
	}
	assertVersion(5)
	defs5 := functionDefs()
	for _, sig := range functions {
		if defs5[sig] == beforeDefs[sig] || !strings.Contains(defs5[sig], "pg_catalog.now()") {
			t.Errorf("after down: %s does not contain restored 000005 now() body", sig)
		}
	}
	assertFunctionAttributes("version 5 after down")
	if got := CountRows(t, ctx, admin, "SELECT count(*) FROM organisation_invitations WHERE id = $1 AND revoked_at IS NULL", invAID); got != 1 {
		t.Errorf("invitation row lost during 000006 rollback (count=%d)", got)
	}

	if err := m.Steps(1); err != nil {
		t.Fatalf("m.Steps(1) reapply 000006: %v", err)
	}
	assertVersion(6)
	afterDefs := functionDefs()
	for _, sig := range functions {
		if afterDefs[sig] != beforeDefs[sig] {
			t.Errorf("after up: %s definition differs from pre-rollback 000006 definition", sig)
		}
	}
	assertFunctionAttributes("version 6 after reapply")
}

// invTsCreateV6 calls the 4-argument 000006 setu_create_invitation directly so
// the 000006 contract can be exercised after stepping back from 000007.
func invTsCreateV6(t *testing.T, ctx context.Context, pool *pgxpool.Pool, orgCtx organisation.Context, email, role string) string {
	t.Helper()
	hash := sha256.Sum256([]byte(fmt.Sprintf("v6-%s-%d", email, time.Now().UnixNano())))
	var id string
	err := WithOrganisationContext(ctx, pool, orgCtx.UserID, orgCtx.Organisation.ID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			"SELECT invitation_id::text FROM public.setu_create_invitation($1, $2, $3, 3600)",
			email, role, hash[:],
		).Scan(&id)
	})
	if err != nil {
		t.Fatalf("000006 setu_create_invitation(%s, %s): %v", email, role, err)
	}
	return id
}
