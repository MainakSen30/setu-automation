package httpserver

import (
	"context"
	"errors"
	"net/http"

	"example.com/setu/internal/auth"
	"example.com/setu/internal/organisation"
)

const organisationIDHeader = "X-Organisation-ID"

// OrganisationService is the organisation behaviour required by the HTTP
// layer. *organisation.Service implements it; tests may provide a stub.
type OrganisationService interface {
	Create(ctx context.Context, userID string, input organisation.CreateInput) (organisation.CreateResult, error)
	ListForUser(ctx context.Context, userID string) ([]organisation.Listing, error)
	ResolveContext(ctx context.Context, userID, rawOrganisationID string) (organisation.Context, error)
	ListMembers(ctx context.Context, orgCtx organisation.Context) ([]organisation.Member, error)
	UpdateMemberRole(ctx context.Context, orgCtx organisation.Context, membershipID, role string) (organisation.Member, error)
	SuspendMember(ctx context.Context, orgCtx organisation.Context, membershipID string) (organisation.Member, error)
	ReactivateMember(ctx context.Context, orgCtx organisation.Context, membershipID string) (organisation.Member, error)
	RemoveMember(ctx context.Context, orgCtx organisation.Context, membershipID string) error
	TransferOwnership(ctx context.Context, orgCtx organisation.Context, membershipID string) (organisation.OwnershipTransferResult, error)
	CreateInvitation(ctx context.Context, orgCtx organisation.Context, input organisation.CreateInvitationInput) (organisation.Invitation, error)
	ListInvitations(ctx context.Context, orgCtx organisation.Context) ([]organisation.Invitation, error)
	RevokeInvitation(ctx context.Context, orgCtx organisation.Context, invitationID string) error
	AcceptInvitation(ctx context.Context, userID, token string) (organisation.AcceptInvitationResult, error)
}

type createOrganisationRequest struct {
	Name string `json:"name"`
	Slug string `json:"slug"`
}

type organisationResponse struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Slug   string `json:"slug"`
	Status string `json:"status"`
}

type membershipResponse struct {
	ID     string `json:"id"`
	Role   string `json:"role"`
	Status string `json:"status"`
}

type organisationDetailResponse struct {
	Organisation organisationResponse `json:"organisation"`
	Membership   membershipResponse   `json:"membership"`
}

type organisationListItemResponse struct {
	ID         string             `json:"id"`
	Name       string             `json:"name"`
	Slug       string             `json:"slug"`
	Status     string             `json:"status"`
	Membership membershipResponse `json:"membership"`
}

type organisationListResponse struct {
	Organisations []organisationListItemResponse `json:"organisations"`
}

func organisationToResponse(o organisation.Organisation) organisationResponse {
	return organisationResponse{ID: o.ID, Name: o.Name, Slug: o.Slug, Status: o.Status}
}

func membershipToResponse(m organisation.Membership) membershipResponse {
	return membershipResponse{ID: m.ID, Role: string(m.Role), Status: m.Status}
}

func organisationDetailToResponse(o organisation.Organisation, m organisation.Membership) organisationDetailResponse {
	return organisationDetailResponse{
		Organisation: organisationToResponse(o),
		Membership:   membershipToResponse(m),
	}
}

func (s *Server) handleCreateOrganisation(w http.ResponseWriter, r *http.Request) {
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		s.writeJSON(w, r, http.StatusUnauthorized, errorResponse{Error: "authentication required"})
		return
	}
	var req createOrganisationRequest
	if status, message := decodeJSON(w, r, &req); status != 0 {
		s.writeJSON(w, r, status, errorResponse{Error: message})
		return
	}
	result, err := s.organisations.Create(r.Context(), principal.User.ID, organisation.CreateInput{
		Name: req.Name,
		Slug: req.Slug,
	})
	if err != nil {
		switch {
		case organisation.IsValidationError(err):
			var ve *organisation.ValidationError
			errors.As(err, &ve)
			s.writeJSON(w, r, http.StatusBadRequest, errorResponse{Error: ve.Message})
		case errors.Is(err, organisation.ErrSlugTaken):
			s.writeJSON(w, r, http.StatusConflict, errorResponse{Error: "organisation slug already exists"})
		default:
			s.handleInternalError(w, r, "create_organisation", err)
		}
		return
	}
	s.writeJSON(w, r, http.StatusCreated, organisationDetailToResponse(result.Organisation, result.Membership))
}

func (s *Server) handleListOrganisations(w http.ResponseWriter, r *http.Request) {
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		s.writeJSON(w, r, http.StatusUnauthorized, errorResponse{Error: "authentication required"})
		return
	}
	items, err := s.organisations.ListForUser(r.Context(), principal.User.ID)
	if err != nil {
		s.handleInternalError(w, r, "list_organisations", err)
		return
	}
	response := organisationListResponse{
		Organisations: make([]organisationListItemResponse, 0, len(items)),
	}
	for _, item := range items {
		response.Organisations = append(response.Organisations, organisationListItemResponse{
			ID:         item.Organisation.ID,
			Name:       item.Organisation.Name,
			Slug:       item.Organisation.Slug,
			Status:     item.Organisation.Status,
			Membership: membershipToResponse(item.Membership),
		})
	}
	s.writeJSON(w, r, http.StatusOK, response)
}

func (s *Server) handleCurrentOrganisation(w http.ResponseWriter, r *http.Request) {
	orgCtx, ok := organisation.FromContext(r.Context())
	if !ok {
		s.writeJSON(w, r, http.StatusForbidden, errorResponse{Error: "organisation access denied"})
		return
	}
	s.writeJSON(w, r, http.StatusOK, organisationDetailToResponse(orgCtx.Organisation, orgCtx.Membership))
}
