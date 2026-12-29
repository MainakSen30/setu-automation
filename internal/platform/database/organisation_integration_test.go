//go:build integration

package database_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"example.com/setu/internal/auth"
	"example.com/setu/internal/config"
	"example.com/setu/internal/httpserver"
	"example.com/setu/internal/organisation"
	. "example.com/setu/internal/platform/database"
)

func insertActiveUser(t *testing.T, ctx context.Context, pool *pgxpool.Pool, email, displayName string) string {
	t.Helper()
	var id string
	err := pool.QueryRow(ctx, `
		INSERT INTO users (email, display_name, status, email_verified_at)
		VALUES ($1, $2, 'active', now())
		RETURNING id::text
	`, email, displayName).Scan(&id)
	if err != nil {
		t.Fatalf("insert active user %q: %v", email, err)
	}
	return id
}

func newOrganisationTestService(t *testing.T, pool *pgxpool.Pool) *organisation.Service {
	t.Helper()
	svc, err := organisation.NewService(pool)
	if err != nil {
		t.Fatalf("organisation.NewService() error = %v", err)
	}
	return svc
}

func TestOrganisationCreateIntegration(t *testing.T) {
	pool, ctx := MigratedTestPool(t)
	svc := newOrganisationTestService(t, pool)
	owner := insertActiveUser(t, ctx, pool, "owner@example.com", "Owner")
	other := insertActiveUser(t, ctx, pool, "other@example.com", "Other")

	result, err := svc.Create(ctx, owner, organisation.CreateInput{
		Name: "  Acme Manufacturing  ",
		Slug: "  ACME_Manufacturing  ",
	})
	if err != nil {
		t.Fatalf("Create() error = %v", err)
	}
	if result.Organisation.Name != "Acme Manufacturing" ||
		result.Organisation.Slug != "acme-manufacturing" ||
		result.Organisation.Status != "active" {
		t.Errorf("created organisation = %+v, want trimmed name, canonical slug, active status", result.Organisation)
	}
	if result.Organisation.ID == "" || result.Membership.ID == "" {
		t.Errorf("created IDs = (%q, %q), want non-empty", result.Organisation.ID, result.Membership.ID)
	}
	if result.Membership.Role != organisation.RoleOwner || result.Membership.Status != "active" {
		t.Errorf("initial membership = %+v, want active owner", result.Membership)
	}

	// The committed rows carry the owner membership and UUIDv7 identifiers.
	var (
		name, slug, orgStatus string
		orgVersion            int
		membershipID          string
		userID, role, status  string
		membershipVersion     int
	)
	err = pool.QueryRow(ctx, `
		SELECT o.name, o.slug, o.status, uuid_extract_version(o.id),
		       m.id::text, m.user_id::text, m.role, m.status, uuid_extract_version(m.id)
		FROM organisations o
		JOIN organisation_memberships m ON m.organisation_id = o.id
		WHERE o.id = $1
	`, result.Organisation.ID).Scan(
		&name, &slug, &orgStatus, &orgVersion,
		&membershipID, &userID, &role, &status, &membershipVersion,
	)
	if err != nil {
		t.Fatalf("load created organisation and membership: %v", err)
	}
	if name != "Acme Manufacturing" || slug != "acme-manufacturing" || orgStatus != "active" || orgVersion != 7 {
		t.Errorf("stored organisation = (%q, %q, %q, v%d), want trimmed/canonical/active/UUIDv7", name, slug, orgStatus, orgVersion)
	}
	if membershipID != result.Membership.ID || userID != owner || role != "owner" || status != "active" || membershipVersion != 7 {
		t.Errorf("stored membership = (%q, %q, %q, %q, v%d), want active owner %q for user %q, UUIDv7", membershipID, userID, role, status, membershipVersion, result.Membership.ID, owner)
	}
	if got := CountRows(t, ctx, pool, "SELECT count(*) FROM organisations"); got != 1 {
		t.Errorf("organisations count = %d, want 1", got)
	}
	if got := CountRows(t, ctx, pool, "SELECT count(*) FROM organisation_memberships"); got != 1 {
		t.Errorf("memberships count = %d, want 1", got)
	}

	// Duplicate slugs are rejected safely even when the input canonicalises to
	// the same slug, and no rows are changed or orphaned.
	_, err = svc.Create(ctx, other, organisation.CreateInput{
		Name: "Different Name",
		Slug: "acme--manufacturing",
	})
	if !errors.Is(err, organisation.ErrSlugTaken) {
		t.Fatalf("duplicate Create() error = %v, want ErrSlugTaken", err)
	}
	if got := CountRows(t, ctx, pool, "SELECT count(*) FROM organisations WHERE slug = $1 AND name = $2", "acme-manufacturing", "Acme Manufacturing"); got != 1 {
		t.Errorf("original organisation count after duplicate = %d, want 1", got)
	}
	if got := CountRows(t, ctx, pool, "SELECT count(*) FROM organisations"); got != 1 {
		t.Errorf("organisations count after duplicate = %d, want 1", got)
	}
	if got := CountRows(t, ctx, pool, "SELECT count(*) FROM organisation_memberships WHERE user_id = $1", other); got != 0 {
		t.Errorf("duplicate creator memberships = %d, want 0", got)
	}

	// A failure after the organisation insert rolls the whole transaction back:
	// the owner membership FK fails for a non-existent user, leaving no orphan
	// organisation row.
	missingUser := "00000000-0000-7000-8000-000000000001"
	_, err = svc.Create(ctx, missingUser, organisation.CreateInput{
		Name: "Rollback Org",
		Slug: "rollback-org",
	})
	if err == nil {
		t.Fatal("Create(non-existent user) error = nil, want membership FK failure")
	}
	if errors.Is(err, organisation.ErrSlugTaken) || organisation.IsValidationError(err) {
		t.Errorf("Create(non-existent user) error = %v, want internal database error", err)
	}
	if got := CountRows(t, ctx, pool, "SELECT count(*) FROM organisations WHERE slug = $1", "rollback-org"); got != 0 {
		t.Errorf("orphaned organisation rows after rollback = %d, want 0", got)
	}
	if got := CountRows(t, ctx, pool, "SELECT count(*) FROM organisations"); got != 1 {
		t.Errorf("organisations count after rollback = %d, want 1", got)
	}
	if got := CountRows(t, ctx, pool, "SELECT count(*) FROM organisation_memberships"); got != 1 {
		t.Errorf("memberships count after rollback = %d, want 1", got)
	}

	// Validation failures create nothing.
	for name, input := range map[string]organisation.CreateInput{
		"empty name":   {Name: "   ", Slug: "valid-slug"},
		"invalid slug": {Name: "Valid Name", Slug: "Invalid Slug!"},
		"short slug":   {Name: "Valid Name", Slug: "ab"},
	} {
		_, err := svc.Create(ctx, owner, input)
		if !organisation.IsValidationError(err) {
			t.Errorf("%s: error = %v, want *organisation.ValidationError", name, err)
		}
	}
	if got := CountRows(t, ctx, pool, "SELECT count(*) FROM organisations"); got != 1 {
		t.Errorf("organisations count after validation failures = %d, want 1", got)
	}
	if got := CountRows(t, ctx, pool, "SELECT count(*) FROM organisation_memberships"); got != 1 {
		t.Errorf("memberships count after validation failures = %d, want 1", got)
	}
}

func TestOrganisationCreateConcurrentSlugIntegration(t *testing.T) {
	pool, ctx := MigratedTestPool(t)
	svc := newOrganisationTestService(t, pool)

	const workers = 8
	users := make([]string, workers)
	for i := range users {
		users[i] = insertActiveUser(t, ctx, pool, fmt.Sprintf("race-%d@example.com", i), fmt.Sprintf("Race User %d", i))
	}
	type outcome struct {
		userID string
		result organisation.CreateResult
		err    error
	}
	start := make(chan struct{})
	outcomes := make(chan outcome, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			slug := "shared-org"
			if i%2 == 1 {
				slug = "SHARED_ORG"
			}
			result, err := svc.Create(ctx, users[i], organisation.CreateInput{
				Name: fmt.Sprintf("Racing Org %d", i),
				Slug: slug,
			})
			outcomes <- outcome{userID: users[i], result: result, err: err}
		}()
	}
	close(start)
	wg.Wait()
	close(outcomes)

	successes := 0
	slugTaken := 0
	winnerUser := ""
	winnerOrgID := ""
	for out := range outcomes {
		switch {
		case out.err == nil:
			successes++
			winnerUser = out.userID
			winnerOrgID = out.result.Organisation.ID
		case errors.Is(out.err, organisation.ErrSlugTaken):
			slugTaken++
		default:
			t.Errorf("concurrent Create() error = %v, want nil or ErrSlugTaken", out.err)
		}
	}
	if successes != 1 || slugTaken != workers-1 {
		t.Errorf("concurrent results = (%d successes, %d ErrSlugTaken), want (1, %d)", successes, slugTaken, workers-1)
	}
	if got := CountRows(t, ctx, pool, "SELECT count(*) FROM organisations WHERE slug = $1", "shared-org"); got != 1 {
		t.Errorf("organisations with shared slug = %d, want 1", got)
	}
	if got := CountRows(t, ctx, pool, "SELECT count(*) FROM organisations"); got != 1 {
		t.Errorf("total organisations = %d, want 1", got)
	}
	if got := CountRows(t, ctx, pool, "SELECT count(*) FROM organisation_memberships"); got != 1 {
		t.Errorf("total memberships = %d, want 1", got)
	}
	if winnerOrgID != "" {
		var memberUser, memberRole, memberStatus string
		err := pool.QueryRow(ctx, `
			SELECT user_id::text, role, status
			FROM organisation_memberships
			WHERE organisation_id = $1
		`, winnerOrgID).Scan(&memberUser, &memberRole, &memberStatus)
		if err != nil {
			t.Fatalf("load winning membership: %v", err)
		}
		if memberUser != winnerUser || memberRole != "owner" || memberStatus != "active" {
			t.Errorf("winning membership = (%q, %q, %q), want active owner %q", memberUser, memberRole, memberStatus, winnerUser)
		}
	}
}

func TestOrganisationListIntegration(t *testing.T) {
	pool, ctx := MigratedTestPool(t)
	svc := newOrganisationTestService(t, pool)

	user := insertActiveUser(t, ctx, pool, "member@example.com", "Member")
	otherOwner := insertActiveUser(t, ctx, pool, "other@example.com", "Other Owner")
	noOrgs := insertActiveUser(t, ctx, pool, "none@example.com", "No Orgs")

	empty, err := svc.ListForUser(ctx, noOrgs)
	if err != nil {
		t.Fatalf("ListForUser(user with no organisations) error = %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Errorf("ListForUser(no organisations) = %#v, want non-nil empty collection", empty)
	}

	createdA, err := svc.Create(ctx, user, organisation.CreateInput{Name: "Acme", Slug: "acme"})
	if err != nil {
		t.Fatalf("Create(acme) error = %v", err)
	}
	orgB, _ := CreateOrgWithOwner(t, ctx, pool, "Beta", "beta", otherOwner)
	adminMembershipID := InsertMembership(t, ctx, pool, orgB, user, "admin", "active")

	// Suspended organisation (active membership).
	orgSuspended, _ := CreateOrgWithOwner(t, ctx, pool, "Gamma", "gamma", otherOwner)
	InsertMembership(t, ctx, pool, orgSuspended, user, "member", "active")
	if _, err := pool.Exec(ctx, "UPDATE organisations SET status = 'suspended' WHERE id = $1", orgSuspended); err != nil {
		t.Fatalf("suspend organisation: %v", err)
	}
	// Disabled organisation (active membership).
	orgDisabled, _ := CreateOrgWithOwner(t, ctx, pool, "Delta", "delta", otherOwner)
	InsertMembership(t, ctx, pool, orgDisabled, user, "member", "active")
	if _, err := pool.Exec(ctx, "UPDATE organisations SET status = 'disabled' WHERE id = $1", orgDisabled); err != nil {
		t.Fatalf("disable organisation: %v", err)
	}
	// Suspended membership in an active organisation.
	orgSuspendedMember, _ := CreateOrgWithOwner(t, ctx, pool, "Epsilon", "epsilon", otherOwner)
	InsertMembership(t, ctx, pool, orgSuspendedMember, user, "member", "suspended")
	// Invited membership in an active organisation.
	orgInvited, _ := CreateOrgWithOwner(t, ctx, pool, "Zeta", "zeta", otherOwner)
	InsertMembership(t, ctx, pool, orgInvited, user, "member", "invited")
	// Active organisation where the user has no membership.
	CreateOrgWithOwner(t, ctx, pool, "Eta", "eta", otherOwner)

	// Active membership with the member role.
	orgMember, _ := CreateOrgWithOwner(t, ctx, pool, "Theta", "theta", otherOwner)
	memberMembershipID := InsertMembership(t, ctx, pool, orgMember, user, "member", "active")

	// Fix created_at ordering so expected ORDER BY created_at, id is explicit.
	fix := map[string]string{
		createdA.Organisation.ID: "2026-01-03T00:00:00Z",
		orgB:                     "2026-01-01T00:00:00Z",
		orgMember:                "2026-01-02T00:00:00Z",
	}
	for id, ts := range fix {
		if _, err := pool.Exec(ctx, "UPDATE organisations SET created_at = $2 WHERE id = $1", id, ts); err != nil {
			t.Fatalf("set organisation created_at: %v", err)
		}
	}

	want := []organisation.Listing{
		{
			Organisation: organisation.Organisation{ID: orgB, Name: "Beta", Slug: "beta", Status: "active"},
			Membership:   organisation.Membership{ID: adminMembershipID, Role: organisation.RoleAdmin, Status: "active"},
		},
		{
			Organisation: organisation.Organisation{ID: orgMember, Name: "Theta", Slug: "theta", Status: "active"},
			Membership:   organisation.Membership{ID: memberMembershipID, Role: organisation.RoleMember, Status: "active"},
		},
		{
			Organisation: organisation.Organisation{ID: createdA.Organisation.ID, Name: "Acme", Slug: "acme", Status: "active"},
			Membership:   organisation.Membership{ID: createdA.Membership.ID, Role: organisation.RoleOwner, Status: "active"},
		},
	}

	got, err := svc.ListForUser(ctx, user)
	if err != nil {
		t.Fatalf("ListForUser() error = %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ListForUser() = %+v, want %+v", got, want)
	}
	again, err := svc.ListForUser(ctx, user)
	if err != nil {
		t.Fatalf("ListForUser() second call error = %v", err)
	}
	if !reflect.DeepEqual(again, want) {
		t.Errorf("ListForUser() second call = %+v, want deterministic %+v", again, want)
	}

	// The user with no organisations still gets nothing even after other
	// organisations exist.
	empty, err = svc.ListForUser(ctx, noOrgs)
	if err != nil {
		t.Fatalf("ListForUser(no organisations) error = %v", err)
	}
	if len(empty) != 0 {
		t.Errorf("ListForUser(no organisations) = %+v, want empty", empty)
	}
}

func TestOrganisationContextResolutionIntegration(t *testing.T) {
	pool, ctx := MigratedTestPool(t)
	svc := newOrganisationTestService(t, pool)

	owner := insertActiveUser(t, ctx, pool, "owner@example.com", "Owner")
	adminUser := insertActiveUser(t, ctx, pool, "admin@example.com", "Admin")
	memberUser := insertActiveUser(t, ctx, pool, "member@example.com", "Member")
	suspendedUser := insertActiveUser(t, ctx, pool, "suspended@example.com", "Suspended")
	invitedUser := insertActiveUser(t, ctx, pool, "invited@example.com", "Invited")
	outsider := insertActiveUser(t, ctx, pool, "outsider@example.com", "Outsider")
	otherOwner := insertActiveUser(t, ctx, pool, "other@example.com", "Other Owner")

	orgA, err := svc.Create(ctx, owner, organisation.CreateInput{Name: "Acme", Slug: "acme"})
	if err != nil {
		t.Fatalf("Create(acme) error = %v", err)
	}
	adminMembershipID := InsertMembership(t, ctx, pool, orgA.Organisation.ID, adminUser, "admin", "active")
	memberMembershipID := InsertMembership(t, ctx, pool, orgA.Organisation.ID, memberUser, "member", "active")
	InsertMembership(t, ctx, pool, orgA.Organisation.ID, suspendedUser, "member", "suspended")
	InsertMembership(t, ctx, pool, orgA.Organisation.ID, invitedUser, "member", "invited")

	orgB, err := svc.Create(ctx, otherOwner, organisation.CreateInput{Name: "Beta", Slug: "beta"})
	if err != nil {
		t.Fatalf("Create(beta) error = %v", err)
	}
	adminInBMembershipID := InsertMembership(t, ctx, pool, orgB.Organisation.ID, adminUser, "member", "active")

	// Valid resolution uses the stored active membership/organisation and
	// accepts uppercase UUID input by canonicalising it.
	got, err := svc.ResolveContext(ctx, owner, strings.ToUpper(orgA.Organisation.ID))
	if err != nil {
		t.Fatalf("ResolveContext(owner) error = %v", err)
	}
	if got.UserID != owner ||
		got.Organisation != orgA.Organisation ||
		got.Membership.ID != orgA.Membership.ID ||
		got.Membership.Role != organisation.RoleOwner ||
		got.Membership.Status != "active" {
		t.Errorf("ResolveContext(owner) = %+v, want %+v with owner membership", got, orgA)
	}
	if !got.HasAnyRole(organisation.RoleOwner) || got.HasAnyRole(organisation.RoleAdmin, organisation.RoleMember) {
		t.Error("owner role checking returned unexpected result")
	}

	adminCtx, err := svc.ResolveContext(ctx, adminUser, orgA.Organisation.ID)
	if err != nil {
		t.Fatalf("ResolveContext(admin) error = %v", err)
	}
	if adminCtx.Membership.ID != adminMembershipID || adminCtx.Membership.Role != organisation.RoleAdmin {
		t.Errorf("ResolveContext(admin) membership = %+v, want admin %q", adminCtx.Membership, adminMembershipID)
	}
	if !adminCtx.HasAnyRole(organisation.RoleAdmin) || !adminCtx.HasAnyRole(organisation.RoleOwner, organisation.RoleAdmin) || adminCtx.HasAnyRole(organisation.RoleOwner) {
		t.Error("admin role checking returned unexpected result")
	}

	memberCtx, err := svc.ResolveContext(ctx, memberUser, orgA.Organisation.ID)
	if err != nil {
		t.Fatalf("ResolveContext(member) error = %v", err)
	}
	if memberCtx.Membership.ID != memberMembershipID || memberCtx.Membership.Role != organisation.RoleMember {
		t.Errorf("ResolveContext(member) membership = %+v, want member %q", memberCtx.Membership, memberMembershipID)
	}
	if !memberCtx.HasAnyRole(organisation.RoleMember) || memberCtx.HasAnyRole(organisation.RoleOwner, organisation.RoleAdmin) {
		t.Error("member role checking returned unexpected result")
	}

	// The same user's role is resolved per selected organisation, never cached
	// or carried across from another organisation.
	adminInB, err := svc.ResolveContext(ctx, adminUser, orgB.Organisation.ID)
	if err != nil {
		t.Fatalf("ResolveContext(admin in beta) error = %v", err)
	}
	if adminInB.Organisation.ID != orgB.Organisation.ID || adminInB.Membership.ID != adminInBMembershipID || adminInB.Membership.Role != organisation.RoleMember {
		t.Errorf("ResolveContext(admin in beta) = %+v, want member membership %q in org beta", adminInB, adminInBMembershipID)
	}
	if adminInB.HasAnyRole(organisation.RoleAdmin) {
		t.Error("admin in org A incorrectly retained admin role in org B")
	}

	// Cross-organisation access, unknown organisations, suspended/invited
	// memberships and inactive organisations all produce ErrAccessDenied.
	accessDenied := []struct {
		name   string
		userID string
		orgID  string
	}{
		{name: "owner of another organisation", userID: owner, orgID: orgB.Organisation.ID},
		{name: "outsider to org", userID: outsider, orgID: orgA.Organisation.ID},
		{name: "unknown organisation", userID: outsider, orgID: "00000000-0000-7000-8000-000000000042"},
		{name: "cross-organisation admin", userID: adminUser, orgID: "00000000-0000-7000-8000-000000000043"},
		{name: "suspended membership", userID: suspendedUser, orgID: orgA.Organisation.ID},
		{name: "invited membership", userID: invitedUser, orgID: orgA.Organisation.ID},
	}
	for _, tc := range accessDenied {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.ResolveContext(ctx, tc.userID, tc.orgID)
			if !errors.Is(err, organisation.ErrAccessDenied) {
				t.Errorf("ResolveContext() error = %v, want ErrAccessDenied", err)
			}
		})
	}

	// Unknown and existing-but-inaccessible organisations are indistinguishable.
	_, unknownErr := svc.ResolveContext(ctx, outsider, "00000000-0000-7000-8000-000000000042")
	_, inaccessibleErr := svc.ResolveContext(ctx, outsider, orgA.Organisation.ID)
	if unknownErr == nil || inaccessibleErr == nil || unknownErr.Error() != inaccessibleErr.Error() {
		t.Errorf("unknown error = %v, inaccessible error = %v, want identical safe errors", unknownErr, inaccessibleErr)
	}

	// Inactive organisations deny even their active owner.
	for _, status := range []string{"suspended", "disabled"} {
		inactive, err := svc.Create(ctx, owner, organisation.CreateInput{
			Name: "Inactive " + status,
			Slug: "inactive-" + status,
		})
		if err != nil {
			t.Fatalf("Create(inactive %s) error = %v", status, err)
		}
		if _, err := pool.Exec(ctx, "UPDATE organisations SET status = $2 WHERE id = $1", inactive.Organisation.ID, status); err != nil {
			t.Fatalf("set organisation status %s: %v", status, err)
		}
		_, err = svc.ResolveContext(ctx, owner, inactive.Organisation.ID)
		if !errors.Is(err, organisation.ErrAccessDenied) {
			t.Errorf("ResolveContext(%s organisation) error = %v, want ErrAccessDenied", status, err)
		}
	}

	// Missing, malformed and injection-shaped IDs fail validation before SQL.
	for _, raw := range []string{"", "   ", "not-a-uuid", "0190f5d0", orgA.Organisation.ID + "0", "' OR 1=1 --"} {
		_, err := svc.ResolveContext(ctx, owner, raw)
		var ve *organisation.ValidationError
		if !errors.As(err, &ve) {
			t.Errorf("ResolveContext(%q) error = %v, want *organisation.ValidationError", raw, err)
		}
	}
}

func TestOrganisationHTTPFlowIntegration(t *testing.T) {
	pool, ctx := MigratedTestPool(t)
	sender := &captureSender{}
	authSvc, authCfg := newAuthTestService(t, pool, sender)
	orgSvc := newOrganisationTestService(t, pool)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	handler := httpserver.New(config.Config{HTTPAddr: ":0"}, logger, httpserver.Dependencies{
		Auth:          authSvc,
		Organisations: orgSvc,
		AuthConfig:    authCfg,
	}).Handler()

	password := "correct horse battery staple"
	serve := func(method, target, body string, cookies []*http.Cookie, csrfToken, orgID string) *httptest.ResponseRecorder {
		var req *http.Request
		if body == "" {
			req = httptest.NewRequest(method, target, nil)
		} else {
			req = httptest.NewRequest(method, target, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
		}
		for _, c := range cookies {
			req.AddCookie(c)
		}
		if csrfToken != "" {
			req.Header.Set("X-CSRF-Token", csrfToken)
		}
		if orgID != "" {
			req.Header.Set("X-Organisation-ID", orgID)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	login := func(email, displayName string) (session *http.Cookie, csrf *http.Cookie, verification auth.VerificationEmail) {
		verification = registerCaptured(t, ctx, authSvc, sender, email, displayName, password)
		if err := authSvc.VerifyEmail(ctx, verification.Token); err != nil {
			t.Fatalf("VerifyEmail(%s) error = %v", email, err)
		}
		rec := serve(http.MethodPost, "/api/v1/auth/login",
			fmt.Sprintf(`{"email":%q,"password":%q}`, email, password), nil, "", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("login(%s) status = %d, body = %s", email, rec.Code, rec.Body.String())
		}
		cookies := rec.Result().Cookies()
		session = findCookie(cookies, authCfg.CookieName)
		csrf = findCookie(cookies, authCfg.CSRFCookieName())
		if session == nil || csrf == nil {
			t.Fatalf("login(%s) cookies = %v, want session and CSRF cookies", email, cookies)
		}
		return session, csrf, verification
	}

	session1, csrf1, verification1 := login("ada@example.com", "Ada Lovelace")
	session2, csrf2, verification2 := login("grace@example.com", "Grace Hopper")
	userSessionCookies := []*http.Cookie{session1}
	userCSRFCookies := []*http.Cookie{session1, csrf1}

	// Creation requires CSRF and authentication.
	createBody := `{"name":"  Acme Manufacturing  ","slug":"  Acme_Manufacturing  "}`
	rec := serve(http.MethodPost, "/api/v1/organisations", createBody, userSessionCookies, "", "")
	if rec.Code != http.StatusForbidden || strings.TrimSpace(rec.Body.String()) != `{"error":"invalid csrf token"}` {
		t.Fatalf("create without CSRF = %d %s, want 403 invalid csrf token", rec.Code, rec.Body.String())
	}
	if got := CountRows(t, ctx, pool, "SELECT count(*) FROM organisations"); got != 0 {
		t.Fatalf("organisations after CSRF rejection = %d, want 0", got)
	}
	noAuth := serve(http.MethodPost, "/api/v1/organisations", createBody, nil, csrf1.Value, "")
	if noAuth.Code != http.StatusUnauthorized {
		t.Fatalf("create without auth status = %d, want 401", noAuth.Code)
	}

	rec = serve(http.MethodPost, "/api/v1/organisations", createBody, userCSRFCookies, csrf1.Value, "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("create Cache-Control = %q, want no-store", got)
	}
	createResponseBody := rec.Body.String()
	for _, secret := range []string{session1.Value, csrf1.Value, password} {
		if strings.Contains(createResponseBody, secret) {
			t.Fatalf("create response leaks secret")
		}
	}
	var created struct {
		Organisation struct {
			ID     string `json:"id"`
			Name   string `json:"name"`
			Slug   string `json:"slug"`
			Status string `json:"status"`
		} `json:"organisation"`
		Membership struct {
			ID     string `json:"id"`
			Role   string `json:"role"`
			Status string `json:"status"`
		} `json:"membership"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create body: %v", err)
	}
	if created.Organisation.ID == "" || created.Organisation.Name != "Acme Manufacturing" ||
		created.Organisation.Slug != "acme-manufacturing" || created.Organisation.Status != "active" ||
		created.Membership.ID == "" || created.Membership.Role != "owner" || created.Membership.Status != "active" {
		t.Errorf("create response = %+v, want canonical active organisation with active owner membership", created)
	}

	// Listing and current organisation work with the authenticated session.
	rec = serve(http.MethodGet, "/api/v1/organisations", "", userSessionCookies, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), created.Organisation.ID) || !strings.Contains(rec.Body.String(), `"role":"owner"`) {
		t.Errorf("list body = %s, want created organisation with owner role", rec.Body.String())
	}

	rec = serve(http.MethodGet, "/api/v1/organisations/current", "", userSessionCookies, "", created.Organisation.ID)
	if rec.Code != http.StatusOK {
		t.Fatalf("current status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if strings.TrimSpace(rec.Body.String()) != strings.TrimSpace(createResponseBody) {
		t.Errorf("current body = %s, want %s", rec.Body.String(), createResponseBody)
	}
	rec = serve(http.MethodGet, "/api/v1/organisations/current", "", userSessionCookies, "", "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "organisation context required") {
		t.Errorf("current without header = %d %s, want 400 organisation context required", rec.Code, rec.Body.String())
	}
	rec = serve(http.MethodGet, "/api/v1/organisations/current", "", userSessionCookies, "", "not-a-uuid")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "organisation id is invalid") {
		t.Errorf("current malformed header = %d %s, want 400 invalid id", rec.Code, rec.Body.String())
	}

	// Another user cannot access the organisation and sees an empty list.
	rec = serve(http.MethodGet, "/api/v1/organisations/current", "", []*http.Cookie{session2}, "", created.Organisation.ID)
	if rec.Code != http.StatusForbidden || strings.TrimSpace(rec.Body.String()) != `{"error":"organisation access denied"}` {
		t.Errorf("other user current = %d %s, want 403 organisation access denied", rec.Code, rec.Body.String())
	}
	rec = serve(http.MethodGet, "/api/v1/organisations", "", []*http.Cookie{session2}, "", "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"organisations":[]}` {
		t.Errorf("other user list = %d %s, want empty collection", rec.Code, rec.Body.String())
	}

	// Logs contain no passwords, verification tokens, session tokens or CSRF
	// tokens.
	logs := logBuf.String()
	for name, secret := range map[string]string{
		"password":        password,
		"verification1":   verification1.Token,
		"verification2":   verification2.Token,
		"session1":        session1.Value,
		"csrf1":           csrf1.Value,
		"session2":        session2.Value,
		"csrf2":           csrf2.Value,
		"session cookie":  authCfg.CookieName + "=",
		"csrf cookie":     authCfg.CSRFCookieName() + "=",
		"raw create body": createBody,
	} {
		if strings.Contains(logs, secret) {
			t.Errorf("logs contain %s", name)
		}
	}
}
