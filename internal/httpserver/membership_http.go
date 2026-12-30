package httpserver

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"example.com/setu/internal/auth"
	"example.com/setu/internal/organisation"
)

const (
	invitationAcceptIPLimit = 30
	invitationAcceptWindow  = 15 * time.Minute
)

type updateMemberRoleRequest struct {
	Role string `json:"role"`
}

type createInvitationRequest struct {
	Email string `json:"email"`
	Role  string `json:"role"`
}

type transferOwnershipRequest struct {
	MembershipID string `json:"membership_id"`
}

type acceptInvitationRequest struct {
	Token string `json:"token"`
}

type memberResponse struct {
	ID          string    `json:"id"`
	UserID      string    `json:"user_id"`
	Email       string    `json:"email"`
	DisplayName string    `json:"display_name"`
	Role        string    `json:"role"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type memberSummaryResponse struct {
	ID        string    `json:"id"`
	UserID    string    `json:"user_id"`
	Role      string    `json:"role"`
	Status    string    `json:"status"`
	UpdatedAt time.Time `json:"updated_at"`
}

type memberListResponse struct {
	Members []memberResponse `json:"members"`
}

type invitationResponse struct {
	ID                   string     `json:"id"`
	Email                string     `json:"email"`
	Role                 string     `json:"role"`
	InvitedByUserID      string     `json:"invited_by_user_id"`
	ExpiresAt            time.Time  `json:"expires_at"`
	AcceptedAt           *time.Time `json:"accepted_at"`
	AcceptedMembershipID *string    `json:"accepted_membership_id"`
	RevokedAt            *time.Time `json:"revoked_at"`
	CreatedAt            time.Time  `json:"created_at"`
	UpdatedAt            time.Time  `json:"updated_at"`
}

type invitationListResponse struct {
	Invitations []invitationResponse `json:"invitations"`
}

type ownershipTransferResponse struct {
	PreviousOwner membershipResponse `json:"previous_owner"`
	NewOwner      membershipResponse `json:"new_owner"`
}

func organisationError(w http.ResponseWriter, r *http.Request, s *Server, operation string, err error) {
	switch {
	case organisation.IsValidationError(err):
		var ve *organisation.ValidationError
		errors.As(err, &ve)
		s.writeJSON(w, r, http.StatusBadRequest, errorResponse{Error: ve.Message})
	case errors.Is(err, organisation.ErrAccessDenied), errors.Is(err, organisation.ErrPermissionDenied):
		s.writeJSON(w, r, http.StatusForbidden, errorResponse{Error: "permission denied"})
	case errors.Is(err, organisation.ErrMembershipNotFound):
		s.writeJSON(w, r, http.StatusNotFound, errorResponse{Error: "membership not found"})
	case errors.Is(err, organisation.ErrInvitationNotFound):
		s.writeJSON(w, r, http.StatusNotFound, errorResponse{Error: "invitation not found"})
	case errors.Is(err, organisation.ErrInvitationInvalid):
		s.writeJSON(w, r, http.StatusBadRequest, errorResponse{Error: "invalid or expired invitation"})
	case errors.Is(err, organisation.ErrInvitationNotPending):
		s.writeJSON(w, r, http.StatusConflict, errorResponse{Error: "invitation is not pending"})
	case errors.Is(err, organisation.ErrInvitationExists):
		s.writeJSON(w, r, http.StatusConflict, errorResponse{Error: "invitation already pending"})
	case errors.Is(err, organisation.ErrAlreadyMember):
		s.writeJSON(w, r, http.StatusConflict, errorResponse{Error: "already a member"})
	case errors.Is(err, organisation.ErrInvalidMembershipState):
		s.writeJSON(w, r, http.StatusConflict, errorResponse{Error: "membership state does not allow this action"})
	case errors.Is(err, organisation.ErrLastOwner):
		s.writeJSON(w, r, http.StatusConflict, errorResponse{Error: "organisation must have at least one active owner"})
	case errors.Is(err, organisation.ErrInvitationDeliveryUnavailable):
		s.writeJSON(w, r, http.StatusServiceUnavailable, errorResponse{Error: "email delivery unavailable"})
	case errors.Is(err, organisation.ErrOutboxCapExceeded):
		s.writeJSON(w, r, http.StatusTooManyRequests, errorResponse{Error: "too many pending invitations"})
	default:
		s.handleInternalError(w, r, operation, err)
	}
}

func memberToResponse(m organisation.Member) memberResponse {
	return memberResponse{
		ID:          m.ID,
		UserID:      m.UserID,
		Email:       m.Email,
		DisplayName: m.DisplayName,
		Role:        string(m.Role),
		Status:      m.Status,
		CreatedAt:   m.CreatedAt,
		UpdatedAt:   m.UpdatedAt,
	}
}

func memberSummaryToResponse(m organisation.Member) memberSummaryResponse {
	return memberSummaryResponse{
		ID:        m.ID,
		UserID:    m.UserID,
		Role:      string(m.Role),
		Status:    m.Status,
		UpdatedAt: m.UpdatedAt,
	}
}

func invitationToResponse(inv organisation.Invitation) invitationResponse {
	return invitationResponse{
		ID:                   inv.ID,
		Email:                inv.Email,
		Role:                 string(inv.Role),
		InvitedByUserID:      inv.InvitedByUserID,
		ExpiresAt:            inv.ExpiresAt,
		AcceptedAt:           inv.AcceptedAt,
		AcceptedMembershipID: inv.AcceptedMembershipID,
		RevokedAt:            inv.RevokedAt,
		CreatedAt:            inv.CreatedAt,
		UpdatedAt:            inv.UpdatedAt,
	}
}

func (s *Server) handleListMembers(w http.ResponseWriter, r *http.Request) {
	orgCtx, ok := organisation.FromContext(r.Context())
	if !ok {
		s.writeJSON(w, r, http.StatusForbidden, errorResponse{Error: "organisation access denied"})
		return
	}
	members, err := s.organisations.ListMembers(r.Context(), orgCtx)
	if err != nil {
		organisationError(w, r, s, "list_members", err)
		return
	}
	response := memberListResponse{Members: make([]memberResponse, 0, len(members))}
	for _, m := range members {
		response.Members = append(response.Members, memberToResponse(m))
	}
	s.writeJSON(w, r, http.StatusOK, response)
}

func (s *Server) handleUpdateMemberRole(w http.ResponseWriter, r *http.Request) {
	orgCtx, ok := organisation.FromContext(r.Context())
	if !ok {
		s.writeJSON(w, r, http.StatusForbidden, errorResponse{Error: "organisation access denied"})
		return
	}
	var req updateMemberRoleRequest
	if status, message := decodeJSON(w, r, &req); status != 0 {
		s.writeJSON(w, r, status, errorResponse{Error: message})
		return
	}
	member, err := s.organisations.UpdateMemberRole(r.Context(), orgCtx, chi.URLParam(r, "membershipID"), req.Role)
	if err != nil {
		organisationError(w, r, s, "update_member_role", err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, memberSummaryToResponse(member))
}

func (s *Server) handleSuspendMember(w http.ResponseWriter, r *http.Request) {
	s.handleMemberStatusTransition(w, r, "suspend_member", s.organisations.SuspendMember)
}

func (s *Server) handleReactivateMember(w http.ResponseWriter, r *http.Request) {
	s.handleMemberStatusTransition(w, r, "reactivate_member", s.organisations.ReactivateMember)
}

func (s *Server) handleMemberStatusTransition(w http.ResponseWriter, r *http.Request, operation string, fn func(context.Context, organisation.Context, string) (organisation.Member, error)) {
	orgCtx, ok := organisation.FromContext(r.Context())
	if !ok {
		s.writeJSON(w, r, http.StatusForbidden, errorResponse{Error: "organisation access denied"})
		return
	}
	member, err := fn(r.Context(), orgCtx, chi.URLParam(r, "membershipID"))
	if err != nil {
		organisationError(w, r, s, operation, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, memberSummaryToResponse(member))
}

func (s *Server) handleRemoveMember(w http.ResponseWriter, r *http.Request) {
	orgCtx, ok := organisation.FromContext(r.Context())
	if !ok {
		s.writeJSON(w, r, http.StatusForbidden, errorResponse{Error: "organisation access denied"})
		return
	}
	if err := s.organisations.RemoveMember(r.Context(), orgCtx, chi.URLParam(r, "membershipID")); err != nil {
		organisationError(w, r, s, "remove_member", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTransferOwnership(w http.ResponseWriter, r *http.Request) {
	orgCtx, ok := organisation.FromContext(r.Context())
	if !ok {
		s.writeJSON(w, r, http.StatusForbidden, errorResponse{Error: "organisation access denied"})
		return
	}
	var req transferOwnershipRequest
	if status, message := decodeJSON(w, r, &req); status != 0 {
		s.writeJSON(w, r, status, errorResponse{Error: message})
		return
	}
	result, err := s.organisations.TransferOwnership(r.Context(), orgCtx, req.MembershipID)
	if err != nil {
		organisationError(w, r, s, "transfer_ownership", err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, ownershipTransferResponse{
		PreviousOwner: membershipToResponse(result.PreviousOwner),
		NewOwner:      membershipToResponse(result.NewOwner),
	})
}

func (s *Server) handleCreateInvitation(w http.ResponseWriter, r *http.Request) {
	orgCtx, ok := organisation.FromContext(r.Context())
	if !ok {
		s.writeJSON(w, r, http.StatusForbidden, errorResponse{Error: "organisation access denied"})
		return
	}
	var req createInvitationRequest
	if status, message := decodeJSON(w, r, &req); status != 0 {
		s.writeJSON(w, r, status, errorResponse{Error: message})
		return
	}
	inv, err := s.organisations.CreateInvitation(r.Context(), orgCtx, organisation.CreateInvitationInput{
		Email: req.Email,
		Role:  req.Role,
	})
	if err != nil {
		organisationError(w, r, s, "create_invitation", err)
		return
	}
	s.writeJSON(w, r, http.StatusCreated, invitationToResponse(inv))
}

func (s *Server) handleListInvitations(w http.ResponseWriter, r *http.Request) {
	orgCtx, ok := organisation.FromContext(r.Context())
	if !ok {
		s.writeJSON(w, r, http.StatusForbidden, errorResponse{Error: "organisation access denied"})
		return
	}
	invitations, err := s.organisations.ListInvitations(r.Context(), orgCtx)
	if err != nil {
		organisationError(w, r, s, "list_invitations", err)
		return
	}
	response := invitationListResponse{Invitations: make([]invitationResponse, 0, len(invitations))}
	for _, inv := range invitations {
		response.Invitations = append(response.Invitations, invitationToResponse(inv))
	}
	s.writeJSON(w, r, http.StatusOK, response)
}

func (s *Server) handleRevokeInvitation(w http.ResponseWriter, r *http.Request) {
	orgCtx, ok := organisation.FromContext(r.Context())
	if !ok {
		s.writeJSON(w, r, http.StatusForbidden, errorResponse{Error: "organisation access denied"})
		return
	}
	if err := s.organisations.RevokeInvitation(r.Context(), orgCtx, chi.URLParam(r, "invitationID")); err != nil {
		organisationError(w, r, s, "revoke_invitation", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleAcceptInvitation(w http.ResponseWriter, r *http.Request) {
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		s.writeJSON(w, r, http.StatusUnauthorized, errorResponse{Error: "authentication required"})
		return
	}
	if !s.allowRateLimited(w, r, s.invitationAcceptIPLimiter, "ip:"+clientIP(r)) {
		return
	}
	var req acceptInvitationRequest
	if status, message := decodeJSON(w, r, &req); status != 0 {
		s.writeJSON(w, r, status, errorResponse{Error: message})
		return
	}
	result, err := s.organisations.AcceptInvitation(r.Context(), principal.User.ID, req.Token)
	if err != nil {
		organisationError(w, r, s, "accept_invitation", err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, organisationDetailToResponse(result.Organisation, result.Membership))
}
