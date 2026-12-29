package httpserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"example.com/setu/internal/organisation"
)

func newMembershipOrgTestHandler(t *testing.T, orgSvc *stubOrganisationService) http.Handler {
	t.Helper()
	orgSvc.resolve = func(context.Context, string, string) (organisation.Context, error) {
		return organisation.Context{
			UserID: "user-1",
			Organisation: organisation.Organisation{
				ID: "org-1", Name: "Acme", Slug: "acme", Status: "active",
			},
			Membership: organisation.Membership{
				ID: "member-1", Role: organisation.RoleOwner, Status: "active",
			},
		}, nil
	}
	return newOrgTestHandler(orgTestAuthStub("user-1"), orgSvc)
}

func membershipRequest(method, target, body string, withCSRF bool) *http.Request {
	req := authenticatedOrgRequest(method, target, body, withCSRF)
	req.Header.Set("X-Organisation-ID", "org-1")
	return req
}

func TestMembershipEndpointsRequireAuthAndCSRF(t *testing.T) {
	orgSvc := &stubOrganisationService{}
	handler := newMembershipOrgTestHandler(t, orgSvc)

	req := jsonRequest(http.MethodGet, "/api/v1/organisations/current/members", "")
	req.Header.Set("X-Organisation-ID", "org-1")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("members without auth = %d, want 401", rec.Code)
	}

	req = membershipRequest(http.MethodPost, "/api/v1/organisations/current/members/member-1/suspend", "", false)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "invalid csrf token") {
		t.Errorf("suspend without CSRF = %d %s, want 403 invalid csrf", rec.Code, rec.Body.String())
	}

	req = membershipRequest(http.MethodPost, "/api/v1/invitations/accept", `{"token":"abc"}`, false)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "invalid csrf token") {
		t.Errorf("accept without CSRF = %d %s, want 403 invalid csrf", rec.Code, rec.Body.String())
	}
}

func TestMembershipErrorMapping(t *testing.T) {
	cases := []struct {
		name       string
		method     string
		target     string
		body       string
		setup      func(*stubOrganisationService)
		wantStatus int
		wantError  string
	}{
		{
			name: "validation error", method: http.MethodPost, target: "/api/v1/organisations/current/invitations",
			body: `{"email":"bad","role":"member"}`,
			setup: func(s *stubOrganisationService) {
				s.createInvitation = func(context.Context, organisation.Context, organisation.CreateInvitationInput) (organisation.Invitation, error) {
					return organisation.Invitation{}, &organisation.ValidationError{Message: "email is invalid"}
				}
			},
			wantStatus: http.StatusBadRequest, wantError: "email is invalid",
		},
		{
			name: "permission denied", method: http.MethodPost, target: "/api/v1/organisations/current/invitations",
			body: `{"email":"a@example.com","role":"member"}`,
			setup: func(s *stubOrganisationService) {
				s.createInvitation = func(context.Context, organisation.Context, organisation.CreateInvitationInput) (organisation.Invitation, error) {
					return organisation.Invitation{}, organisation.ErrPermissionDenied
				}
			},
			wantStatus: http.StatusForbidden, wantError: "permission denied",
		},
		{
			name: "delivery unavailable", method: http.MethodPost, target: "/api/v1/organisations/current/invitations",
			body: `{"email":"a@example.com","role":"member"}`,
			setup: func(s *stubOrganisationService) {
				s.createInvitation = func(context.Context, organisation.Context, organisation.CreateInvitationInput) (organisation.Invitation, error) {
					return organisation.Invitation{}, organisation.ErrInvitationDeliveryUnavailable
				}
			},
			wantStatus: http.StatusServiceUnavailable, wantError: "email delivery unavailable",
		},
		{
			name: "invitation not found", method: http.MethodDelete, target: "/api/v1/organisations/current/invitations/inv-1",
			setup: func(s *stubOrganisationService) {
				s.revokeInvitation = func(context.Context, organisation.Context, string) error {
					return organisation.ErrInvitationNotFound
				}
			},
			wantStatus: http.StatusNotFound, wantError: "invitation not found",
		},
		{
			name: "invitation not pending", method: http.MethodDelete, target: "/api/v1/organisations/current/invitations/inv-1",
			setup: func(s *stubOrganisationService) {
				s.revokeInvitation = func(context.Context, organisation.Context, string) error {
					return organisation.ErrInvitationNotPending
				}
			},
			wantStatus: http.StatusConflict, wantError: "invitation is not pending",
		},
		{
			name: "membership not found", method: http.MethodDelete, target: "/api/v1/organisations/current/members/m-1",
			setup: func(s *stubOrganisationService) {
				s.remove = func(context.Context, organisation.Context, string) error {
					return organisation.ErrMembershipNotFound
				}
			},
			wantStatus: http.StatusNotFound, wantError: "membership not found",
		},
		{
			name: "invalid membership state", method: http.MethodPost, target: "/api/v1/organisations/current/members/m-1/suspend",
			setup: func(s *stubOrganisationService) {
				s.suspend = func(context.Context, organisation.Context, string) (organisation.Member, error) {
					return organisation.Member{}, organisation.ErrInvalidMembershipState
				}
			},
			wantStatus: http.StatusConflict, wantError: "membership state does not allow this action",
		},
		{
			name: "last owner", method: http.MethodPost, target: "/api/v1/organisations/current/members/m-1/suspend",
			setup: func(s *stubOrganisationService) {
				s.suspend = func(context.Context, organisation.Context, string) (organisation.Member, error) {
					return organisation.Member{}, organisation.ErrLastOwner
				}
			},
			wantStatus: http.StatusConflict, wantError: "organisation must have at least one active owner",
		},
		{
			name: "internal error hidden", method: http.MethodPost, target: "/api/v1/organisations/current/members/m-1/reactivate",
			setup: func(s *stubOrganisationService) {
				s.reactivate = func(context.Context, organisation.Context, string) (organisation.Member, error) {
					return organisation.Member{}, errors.New("secret database detail")
				}
			},
			wantStatus: http.StatusInternalServerError, wantError: "internal server error",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orgSvc := &stubOrganisationService{}
			if tc.setup != nil {
				tc.setup(orgSvc)
			}
			handler := newMembershipOrgTestHandler(t, orgSvc)
			req := membershipRequest(tc.method, tc.target, tc.body, true)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantError) {
				t.Errorf("body = %s, want error %q", rec.Body.String(), tc.wantError)
			}
			if strings.Contains(rec.Body.String(), "secret database detail") {
				t.Error("response leaked internal error detail")
			}
		})
	}
}

func TestAcceptInvitationTokenNotEchoedAndGenericError(t *testing.T) {
	orgSvc := &stubOrganisationService{
		acceptInvitation: func(context.Context, string, string) (organisation.AcceptInvitationResult, error) {
			return organisation.AcceptInvitationResult{}, organisation.ErrInvitationInvalid
		},
	}
	handler := newOrgTestHandler(orgTestAuthStub("user-1"), orgSvc)
	const token = "sensitive-invitation-token-value"
	req := authenticatedOrgRequest(http.MethodPost, "/api/v1/invitations/accept", `{"token":"`+token+`"}`, true)
	req.RemoteAddr = "192.0.2.9:1234"
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || strings.TrimSpace(rec.Body.String()) != `{"error":"invalid or expired invitation"}` {
		t.Fatalf("accept invalid = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), token) {
		t.Error("accept response echoed invitation token")
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("accept Cache-Control = %q, want no-store", got)
	}
}

func TestListMembersAndInvitationsResponses(t *testing.T) {
	orgSvc := &stubOrganisationService{
		members: func(context.Context, organisation.Context) ([]organisation.Member, error) {
			return []organisation.Member{{
				ID: "m-1", UserID: "u-1", Email: "a@example.com", DisplayName: "A",
				Role: organisation.RoleOwner, Status: "active",
			}}, nil
		},
		listInvitations: func(context.Context, organisation.Context) ([]organisation.Invitation, error) {
			return []organisation.Invitation{{
				ID: "inv-1", Email: "b@example.com", Role: organisation.RoleMember,
				InvitedByUserID: "u-1",
			}}, nil
		},
	}
	handler := newMembershipOrgTestHandler(t, orgSvc)

	req := membershipRequest(http.MethodGet, "/api/v1/organisations/current/members", "", false)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"email":"a@example.com"`) || !strings.Contains(rec.Body.String(), `"role":"owner"`) {
		t.Errorf("members response = %d %s", rec.Code, rec.Body.String())
	}

	req = membershipRequest(http.MethodGet, "/api/v1/organisations/current/invitations", "", false)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"email":"b@example.com"`) {
		t.Errorf("invitations response = %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "token_hash") || strings.Contains(rec.Body.String(), `"token"`) {
		t.Errorf("invitations response includes token fields: %s", rec.Body.String())
	}
}
