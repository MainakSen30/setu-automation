package httpserver

import (
	"errors"
	"net/http"
	"strings"

	"example.com/setu/internal/auth"
	"example.com/setu/internal/organisation"
)

// requireOrganisationContext resolves X-Organisation-ID against the database
// for the authenticated user on every request. It never trusts client-supplied
// membership data and never stores an active organisation in the session.
func (s *Server) requireOrganisationContext(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := auth.PrincipalFromContext(r.Context())
		if !ok {
			s.writeJSON(w, r, http.StatusUnauthorized, errorResponse{Error: "authentication required"})
			return
		}
		raw := strings.TrimSpace(r.Header.Get(organisationIDHeader))
		if raw == "" {
			s.writeJSON(w, r, http.StatusBadRequest, errorResponse{Error: "organisation context required"})
			return
		}
		orgCtx, err := s.organisations.ResolveContext(r.Context(), principal.User.ID, raw)
		if err != nil {
			switch {
			case organisation.IsValidationError(err):
				var ve *organisation.ValidationError
				errors.As(err, &ve)
				s.writeJSON(w, r, http.StatusBadRequest, errorResponse{Error: ve.Message})
			case errors.Is(err, organisation.ErrAccessDenied):
				s.writeJSON(w, r, http.StatusForbidden, errorResponse{Error: "organisation access denied"})
			default:
				s.handleInternalError(w, r, "resolve_organisation", err)
			}
			return
		}
		next.ServeHTTP(w, r.WithContext(organisation.WithContext(r.Context(), orgCtx)))
	})
}
