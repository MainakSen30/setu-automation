package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"example.com/setu/internal/auth"
	"example.com/setu/internal/config"
	"example.com/setu/internal/organisation"
)

type stubOrganisationService struct {
	create           func(context.Context, string, organisation.CreateInput) (organisation.CreateResult, error)
	list             func(context.Context, string) ([]organisation.Listing, error)
	resolve          func(context.Context, string, string) (organisation.Context, error)
	members          func(context.Context, organisation.Context) ([]organisation.Member, error)
	updateRole       func(context.Context, organisation.Context, string, string) (organisation.Member, error)
	suspend          func(context.Context, organisation.Context, string) (organisation.Member, error)
	reactivate       func(context.Context, organisation.Context, string) (organisation.Member, error)
	remove           func(context.Context, organisation.Context, string) error
	transfer         func(context.Context, organisation.Context, string) (organisation.OwnershipTransferResult, error)
	createInvitation func(context.Context, organisation.Context, organisation.CreateInvitationInput) (organisation.Invitation, error)
	listInvitations  func(context.Context, organisation.Context) ([]organisation.Invitation, error)
	revokeInvitation func(context.Context, organisation.Context, string) error
	acceptInvitation func(context.Context, string, string) (organisation.AcceptInvitationResult, error)
}

func (s *stubOrganisationService) Create(ctx context.Context, userID string, input organisation.CreateInput) (organisation.CreateResult, error) {
	if s.create != nil {
		return s.create(ctx, userID, input)
	}
	return organisation.CreateResult{}, errors.New("create not configured")
}

func (s *stubOrganisationService) ListForUser(ctx context.Context, userID string) ([]organisation.Listing, error) {
	if s.list != nil {
		return s.list(ctx, userID)
	}
	return nil, errors.New("list not configured")
}

func (s *stubOrganisationService) ResolveContext(ctx context.Context, userID, rawOrganisationID string) (organisation.Context, error) {
	if s.resolve != nil {
		return s.resolve(ctx, userID, rawOrganisationID)
	}
	return organisation.Context{}, errors.New("resolve not configured")
}

func (s *stubOrganisationService) ListMembers(ctx context.Context, orgCtx organisation.Context) ([]organisation.Member, error) {
	if s.members != nil {
		return s.members(ctx, orgCtx)
	}
	return nil, errors.New("list members not configured")
}

func (s *stubOrganisationService) UpdateMemberRole(ctx context.Context, orgCtx organisation.Context, membershipID, role string) (organisation.Member, error) {
	if s.updateRole != nil {
		return s.updateRole(ctx, orgCtx, membershipID, role)
	}
	return organisation.Member{}, errors.New("update role not configured")
}

func (s *stubOrganisationService) SuspendMember(ctx context.Context, orgCtx organisation.Context, membershipID string) (organisation.Member, error) {
	if s.suspend != nil {
		return s.suspend(ctx, orgCtx, membershipID)
	}
	return organisation.Member{}, errors.New("suspend not configured")
}

func (s *stubOrganisationService) ReactivateMember(ctx context.Context, orgCtx organisation.Context, membershipID string) (organisation.Member, error) {
	if s.reactivate != nil {
		return s.reactivate(ctx, orgCtx, membershipID)
	}
	return organisation.Member{}, errors.New("reactivate not configured")
}

func (s *stubOrganisationService) RemoveMember(ctx context.Context, orgCtx organisation.Context, membershipID string) error {
	if s.remove != nil {
		return s.remove(ctx, orgCtx, membershipID)
	}
	return errors.New("remove not configured")
}

func (s *stubOrganisationService) TransferOwnership(ctx context.Context, orgCtx organisation.Context, membershipID string) (organisation.OwnershipTransferResult, error) {
	if s.transfer != nil {
		return s.transfer(ctx, orgCtx, membershipID)
	}
	return organisation.OwnershipTransferResult{}, errors.New("transfer not configured")
}

func (s *stubOrganisationService) CreateInvitation(ctx context.Context, orgCtx organisation.Context, input organisation.CreateInvitationInput) (organisation.Invitation, error) {
	if s.createInvitation != nil {
		return s.createInvitation(ctx, orgCtx, input)
	}
	return organisation.Invitation{}, errors.New("create invitation not configured")
}

func (s *stubOrganisationService) ListInvitations(ctx context.Context, orgCtx organisation.Context) ([]organisation.Invitation, error) {
	if s.listInvitations != nil {
		return s.listInvitations(ctx, orgCtx)
	}
	return nil, errors.New("list invitations not configured")
}

func (s *stubOrganisationService) RevokeInvitation(ctx context.Context, orgCtx organisation.Context, invitationID string) error {
	if s.revokeInvitation != nil {
		return s.revokeInvitation(ctx, orgCtx, invitationID)
	}
	return errors.New("revoke invitation not configured")
}

func (s *stubOrganisationService) AcceptInvitation(ctx context.Context, userID, token string) (organisation.AcceptInvitationResult, error) {
	if s.acceptInvitation != nil {
		return s.acceptInvitation(ctx, userID, token)
	}
	return organisation.AcceptInvitationResult{}, errors.New("accept invitation not configured")
}

func orgTestAuthStub(userID string) *stubAuthService {
	return &stubAuthService{
		authenticate: func(_ context.Context, token string) (auth.Principal, error) {
			if token != "session-cookie" {
				return auth.Principal{}, auth.ErrUnauthenticated
			}
			return auth.Principal{
				User: auth.User{
					ID:            userID,
					Email:         "ada@example.com",
					DisplayName:   "Ada Lovelace",
					Status:        "active",
					EmailVerified: true,
				},
				SessionID: "session-id",
			}, nil
		},
		validateCSRF: func(_ context.Context, sessionID, header, cookie string) error {
			if sessionID == "session-id" && header == "csrf-token" && cookie == "csrf-token" {
				return nil
			}
			return auth.ErrInvalidCSRF
		},
	}
}

func newOrgTestHandler(authSvc AuthService, orgSvc OrganisationService) http.Handler {
	return New(config.Config{HTTPAddr: ":0"}, slog.New(slog.DiscardHandler), Dependencies{
		Auth:          authSvc,
		Organisations: orgSvc,
		AuthConfig:    testAuthConfig(),
	}).Handler()
}

func newOrgTestHandlerWithLog(authSvc AuthService, orgSvc OrganisationService, log *slog.Logger) http.Handler {
	return New(config.Config{HTTPAddr: ":0"}, log, Dependencies{
		Auth:          authSvc,
		Organisations: orgSvc,
		AuthConfig:    testAuthConfig(),
	}).Handler()
}

func authenticatedOrgRequest(method, target, body string, withCSRF bool) *http.Request {
	req := jsonRequest(method, target, body)
	req.AddCookie(&http.Cookie{Name: "setu_session", Value: "session-cookie"})
	if withCSRF {
		req.AddCookie(&http.Cookie{Name: "setu_session_csrf", Value: "csrf-token"})
		req.Header.Set(authCSRFHeader, "csrf-token")
	}
	return req
}

func assertJSONError(t *testing.T, rec *httptest.ResponseRecorder, status int, want string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, status, rec.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if len(body) != 1 || body["error"] != want {
		t.Errorf("body = %v, want error %q", body, want)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
}

func TestOrganisationEndpointsRequireAuthentication(t *testing.T) {
	const validOrgID = "0190f5d0-0000-7000-8000-000000000010"
	orgStub := &stubOrganisationService{
		create: func(context.Context, string, organisation.CreateInput) (organisation.CreateResult, error) {
			t.Error("Create called without authentication")
			return organisation.CreateResult{}, nil
		},
		list: func(context.Context, string) ([]organisation.Listing, error) {
			t.Error("ListForUser called without authentication")
			return nil, nil
		},
		resolve: func(context.Context, string, string) (organisation.Context, error) {
			t.Error("ResolveContext called without authentication")
			return organisation.Context{}, nil
		},
	}
	handler := newOrgTestHandler(&stubAuthService{}, orgStub)

	requests := []struct {
		name string
		req  *http.Request
	}{
		{name: "create no cookie", req: jsonRequest(http.MethodPost, "/api/v1/organisations", `{"name":"Acme","slug":"acme"}`)},
		{name: "list no cookie", req: jsonRequest(http.MethodGet, "/api/v1/organisations", "")},
		{name: "current no cookie", req: jsonRequest(http.MethodGet, "/api/v1/organisations/current", "")},
	}
	requests[0].req.Header.Set("Content-Type", "application/json")
	requests[2].req.Header.Set(organisationIDHeader, validOrgID)

	// A bogus cookie also fails authentication.
	bogus := jsonRequest(http.MethodGet, "/api/v1/organisations", "")
	bogus.AddCookie(&http.Cookie{Name: "setu_session", Value: "bogus"})
	requests = append(requests, struct {
		name string
		req  *http.Request
	}{name: "list bogus cookie", req: bogus})

	for _, tc := range requests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, tc.req)
			assertJSONError(t, rec, http.StatusUnauthorized, "authentication required")
		})
	}
}

func TestCreateOrganisationRequiresCSRF(t *testing.T) {
	const body = `{"name":"Acme Manufacturing","slug":"acme-manufacturing"}`
	createCalls := 0
	orgStub := &stubOrganisationService{
		create: func(_ context.Context, userID string, input organisation.CreateInput) (organisation.CreateResult, error) {
			createCalls++
			if userID != "0190f5d0-0000-7000-8000-000000000001" {
				t.Errorf("Create userID = %q", userID)
			}
			if input.Name != "Acme Manufacturing" || input.Slug != "acme-manufacturing" {
				t.Errorf("Create input = %+v", input)
			}
			return organisation.CreateResult{
				Organisation: organisation.Organisation{ID: "org-id", Name: input.Name, Slug: input.Slug, Status: "active"},
				Membership:   organisation.Membership{ID: "membership-id", Role: organisation.RoleOwner, Status: "active"},
			}, nil
		},
	}
	handler := newOrgTestHandler(orgTestAuthStub("0190f5d0-0000-7000-8000-000000000001"), orgStub)

	// Missing CSRF cookie and header.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authenticatedOrgRequest(http.MethodPost, "/api/v1/organisations", body, false))
	assertJSONError(t, rec, http.StatusForbidden, "invalid csrf token")
	if createCalls != 0 {
		t.Fatalf("Create calls after CSRF failure = %d, want 0", createCalls)
	}

	// Header without matching cookie.
	headerOnly := authenticatedOrgRequest(http.MethodPost, "/api/v1/organisations", body, false)
	headerOnly.Header.Set(authCSRFHeader, "csrf-token")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, headerOnly)
	assertJSONError(t, rec, http.StatusForbidden, "invalid csrf token")
	if createCalls != 0 {
		t.Fatalf("Create calls after header-only CSRF = %d, want 0", createCalls)
	}

	// Valid session + CSRF creates and returns organisation and membership.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authenticatedOrgRequest(http.MethodPost, "/api/v1/organisations", body, true))
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201; body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	wantBody := `{"organisation":{"id":"org-id","name":"Acme Manufacturing","slug":"acme-manufacturing","status":"active"},"membership":{"id":"membership-id","role":"owner","status":"active"}}`
	if got := strings.TrimSpace(rec.Body.String()); got != wantBody {
		t.Errorf("body = %s, want %s", got, wantBody)
	}
	if strings.Contains(rec.Body.String(), "session-cookie") || strings.Contains(rec.Body.String(), "csrf-token") {
		t.Error("response leaks session or CSRF token")
	}
	if createCalls != 1 {
		t.Errorf("Create calls = %d, want 1", createCalls)
	}
}

func TestCreateOrganisationErrorMapping(t *testing.T) {
	const userID = "0190f5d0-0000-7000-8000-000000000001"
	const body = `{"name":"Acme","slug":"acme"}`

	t.Run("validation error", func(t *testing.T) {
		handler := newOrgTestHandler(orgTestAuthStub(userID), &stubOrganisationService{
			create: func(context.Context, string, organisation.CreateInput) (organisation.CreateResult, error) {
				return organisation.CreateResult{}, &organisation.ValidationError{Message: "organisation name is required"}
			},
		})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authenticatedOrgRequest(http.MethodPost, "/api/v1/organisations", body, true))
		assertJSONError(t, rec, http.StatusBadRequest, "organisation name is required")
	})

	t.Run("duplicate slug", func(t *testing.T) {
		handler := newOrgTestHandler(orgTestAuthStub(userID), &stubOrganisationService{
			create: func(context.Context, string, organisation.CreateInput) (organisation.CreateResult, error) {
				return organisation.CreateResult{}, organisation.ErrSlugTaken
			},
		})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authenticatedOrgRequest(http.MethodPost, "/api/v1/organisations", body, true))
		assertJSONError(t, rec, http.StatusConflict, "organisation slug already exists")
	})

	t.Run("internal error hides database details", func(t *testing.T) {
		var logBuf bytes.Buffer
		log := slog.New(slog.NewJSONHandler(&logBuf, nil))
		handler := newOrgTestHandlerWithLog(orgTestAuthStub(userID), &stubOrganisationService{
			create: func(context.Context, string, organisation.CreateInput) (organisation.CreateResult, error) {
				return organisation.CreateResult{}, errors.New("insert organisation: ERROR: duplicate key violates constraint organisations_slug_key")
			},
		}, log)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authenticatedOrgRequest(http.MethodPost, "/api/v1/organisations", body, true))
		assertJSONError(t, rec, http.StatusInternalServerError, "internal server error")
		if strings.Contains(rec.Body.String(), "constraint") || strings.Contains(rec.Body.String(), "insert organisation") {
			t.Errorf("response exposes internal error: %s", rec.Body.String())
		}
		logs := logBuf.String()
		for _, secret := range []string{"session-cookie", "csrf-token", "setu_session"} {
			if strings.Contains(logs, secret) {
				t.Errorf("logs contain secret %q: %s", secret, logs)
			}
		}
	})
}

func TestCreateOrganisationRejectsMalformedRequests(t *testing.T) {
	const userID = "0190f5d0-0000-7000-8000-000000000001"
	createCalls := 0
	handler := newOrgTestHandler(orgTestAuthStub(userID), &stubOrganisationService{
		create: func(context.Context, string, organisation.CreateInput) (organisation.CreateResult, error) {
			createCalls++
			return organisation.CreateResult{}, nil
		},
	})

	oversized := `{"name":"` + strings.Repeat("a", maxAuthRequestBody) + `","slug":"acme"}`
	tests := []struct {
		name        string
		contentType string
		body        string
		wantStatus  int
		wantError   string
	}{
		{name: "wrong content type", contentType: "text/plain", body: `{"name":"Acme","slug":"acme"}`, wantStatus: http.StatusUnsupportedMediaType, wantError: "content type must be application/json"},
		{name: "unknown field", contentType: "application/json", body: `{"name":"Acme","slug":"acme","role":"owner"}`, wantStatus: http.StatusBadRequest, wantError: "invalid request body"},
		{name: "trailing json", contentType: "application/json", body: `{"name":"Acme","slug":"acme"} {}`, wantStatus: http.StatusBadRequest, wantError: "invalid request body"},
		{name: "malformed json", contentType: "application/json", body: `{"name":`, wantStatus: http.StatusBadRequest, wantError: "invalid request body"},
		{name: "oversized body", contentType: "application/json", body: oversized, wantStatus: http.StatusRequestEntityTooLarge, wantError: "request body too large"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := authenticatedOrgRequest(http.MethodPost, "/api/v1/organisations", tc.body, true)
			req.Header.Set("Content-Type", tc.contentType)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			assertJSONError(t, rec, tc.wantStatus, tc.wantError)
		})
	}
	if createCalls != 0 {
		t.Errorf("Create calls = %d, want 0 for malformed requests", createCalls)
	}
}

func TestListOrganisations(t *testing.T) {
	const userID = "0190f5d0-0000-7000-8000-000000000001"

	t.Run("returns active memberships", func(t *testing.T) {
		calls := 0
		handler := newOrgTestHandler(orgTestAuthStub(userID), &stubOrganisationService{
			list: func(_ context.Context, gotUserID string) ([]organisation.Listing, error) {
				calls++
				if gotUserID != userID {
					t.Errorf("ListForUser userID = %q, want %q", gotUserID, userID)
				}
				return []organisation.Listing{
					{
						Organisation: organisation.Organisation{ID: "org-a", Name: "Acme", Slug: "acme", Status: "active"},
						Membership:   organisation.Membership{ID: "membership-a", Role: organisation.RoleOwner, Status: "active"},
					},
					{
						Organisation: organisation.Organisation{ID: "org-b", Name: "Beta", Slug: "beta", Status: "active"},
						Membership:   organisation.Membership{ID: "membership-b", Role: organisation.RoleAdmin, Status: "active"},
					},
				}, nil
			},
		})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authenticatedOrgRequest(http.MethodGet, "/api/v1/organisations", "", false))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		wantBody := `{"organisations":[{"id":"org-a","name":"Acme","slug":"acme","status":"active","membership":{"id":"membership-a","role":"owner","status":"active"}},{"id":"org-b","name":"Beta","slug":"beta","status":"active","membership":{"id":"membership-b","role":"admin","status":"active"}}]}`
		if got := strings.TrimSpace(rec.Body.String()); got != wantBody {
			t.Errorf("body = %s, want %s", got, wantBody)
		}
		if calls != 1 {
			t.Errorf("ListForUser calls = %d, want 1", calls)
		}
	})

	t.Run("empty collection is an array", func(t *testing.T) {
		handler := newOrgTestHandler(orgTestAuthStub(userID), &stubOrganisationService{
			list: func(context.Context, string) ([]organisation.Listing, error) {
				return nil, nil
			},
		})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authenticatedOrgRequest(http.MethodGet, "/api/v1/organisations", "", false))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		if got := strings.TrimSpace(rec.Body.String()); got != `{"organisations":[]}` {
			t.Errorf("body = %s, want empty array", got)
		}
	})

	t.Run("internal error hides database details", func(t *testing.T) {
		handler := newOrgTestHandler(orgTestAuthStub(userID), &stubOrganisationService{
			list: func(context.Context, string) ([]organisation.Listing, error) {
				return nil, errors.New("list organisations: relation organisation_memberships failed")
			},
		})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authenticatedOrgRequest(http.MethodGet, "/api/v1/organisations", "", false))
		assertJSONError(t, rec, http.StatusInternalServerError, "internal server error")
		if strings.Contains(rec.Body.String(), "organisation_memberships") {
			t.Errorf("response exposes internal error: %s", rec.Body.String())
		}
	})
}

func TestCurrentOrganisationContext(t *testing.T) {
	const (
		userID = "0190f5d0-0000-7000-8000-000000000001"
		orgID  = "0190f5d0-0000-7000-8000-000000000010"
	)

	t.Run("missing header", func(t *testing.T) {
		resolveCalls := 0
		handler := newOrgTestHandler(orgTestAuthStub(userID), &stubOrganisationService{
			resolve: func(context.Context, string, string) (organisation.Context, error) {
				resolveCalls++
				return organisation.Context{}, nil
			},
		})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, authenticatedOrgRequest(http.MethodGet, "/api/v1/organisations/current", "", false))
		assertJSONError(t, rec, http.StatusBadRequest, "organisation context required")
		if resolveCalls != 0 {
			t.Errorf("ResolveContext calls = %d, want 0", resolveCalls)
		}
	})

	t.Run("malformed id", func(t *testing.T) {
		var gotRaw string
		handler := newOrgTestHandler(orgTestAuthStub(userID), &stubOrganisationService{
			resolve: func(_ context.Context, gotUserID, raw string) (organisation.Context, error) {
				if gotUserID != userID {
					t.Errorf("ResolveContext userID = %q, want %q", gotUserID, userID)
				}
				gotRaw = raw
				return organisation.Context{}, &organisation.ValidationError{Message: "organisation id is invalid"}
			},
		})
		req := authenticatedOrgRequest(http.MethodGet, "/api/v1/organisations/current", "", false)
		req.Header.Set(organisationIDHeader, "not-a-uuid")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assertJSONError(t, rec, http.StatusBadRequest, "organisation id is invalid")
		if gotRaw != "not-a-uuid" {
			t.Errorf("ResolveContext raw id = %q, want not-a-uuid", gotRaw)
		}
	})

	t.Run("inaccessible id gives one generic response", func(t *testing.T) {
		handler := newOrgTestHandler(orgTestAuthStub(userID), &stubOrganisationService{
			resolve: func(context.Context, string, string) (organisation.Context, error) {
				return organisation.Context{}, organisation.ErrAccessDenied
			},
		})
		var bodies []string
		for _, id := range []string{
			"00000000-0000-7000-8000-000000000042", // unknown organisation
			"0190f5d0-0000-7000-8000-000000000011", // inaccessible organisation
		} {
			req := authenticatedOrgRequest(http.MethodGet, "/api/v1/organisations/current", "", false)
			req.Header.Set(organisationIDHeader, id)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			assertJSONError(t, rec, http.StatusForbidden, "organisation access denied")
			bodies = append(bodies, rec.Body.String())
		}
		if bodies[0] != bodies[1] {
			t.Errorf("inaccessible responses differ: %q vs %q", bodies[0], bodies[1])
		}
	})

	t.Run("internal error hides database details", func(t *testing.T) {
		handler := newOrgTestHandler(orgTestAuthStub(userID), &stubOrganisationService{
			resolve: func(context.Context, string, string) (organisation.Context, error) {
				return organisation.Context{}, errors.New("resolve organisation context: relation organisation_memberships failed")
			},
		})
		req := authenticatedOrgRequest(http.MethodGet, "/api/v1/organisations/current", "", false)
		req.Header.Set(organisationIDHeader, orgID)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assertJSONError(t, rec, http.StatusInternalServerError, "internal server error")
		if strings.Contains(rec.Body.String(), "organisation_memberships") {
			t.Errorf("response exposes internal error: %s", rec.Body.String())
		}
	})

	t.Run("returns middleware context once", func(t *testing.T) {
		resolveCalls := 0
		var gotRaw string
		handler := newOrgTestHandler(orgTestAuthStub(userID), &stubOrganisationService{
			resolve: func(_ context.Context, gotUserID, raw string) (organisation.Context, error) {
				resolveCalls++
				gotRaw = raw
				if gotUserID != userID {
					t.Errorf("ResolveContext userID = %q, want %q", gotUserID, userID)
				}
				return organisation.Context{
					UserID: userID,
					Organisation: organisation.Organisation{
						ID: orgID, Name: "Acme Manufacturing", Slug: "acme-manufacturing", Status: "active",
					},
					Membership: organisation.Membership{
						ID: "membership-id", Role: organisation.RoleAdmin, Status: "active",
					},
				}, nil
			},
		})
		req := authenticatedOrgRequest(http.MethodGet, "/api/v1/organisations/current", "", false)
		req.Header.Set(organisationIDHeader, "  "+orgID+"  ")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		wantBody := `{"organisation":{"id":"0190f5d0-0000-7000-8000-000000000010","name":"Acme Manufacturing","slug":"acme-manufacturing","status":"active"},"membership":{"id":"membership-id","role":"admin","status":"active"}}`
		if got := strings.TrimSpace(rec.Body.String()); got != wantBody {
			t.Errorf("body = %s, want %s", got, wantBody)
		}
		if resolveCalls != 1 {
			t.Errorf("ResolveContext calls = %d, want 1", resolveCalls)
		}
		if gotRaw != orgID {
			t.Errorf("ResolveContext raw id = %q, want trimmed %q", gotRaw, orgID)
		}
	})
}
