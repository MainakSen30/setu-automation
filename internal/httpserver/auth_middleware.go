package httpserver

import (
	"errors"
	"net/http"

	"example.com/setu/internal/auth"
)

func (s *Server) requireAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie(s.authCfg.CookieName)
		if err != nil || cookie.Value == "" {
			s.writeJSON(w, r, http.StatusUnauthorized, errorResponse{Error: "authentication required"})
			return
		}
		principal, err := s.auth.Authenticate(r.Context(), cookie.Value)
		if err != nil {
			if errors.Is(err, auth.ErrUnauthenticated) {
				s.writeJSON(w, r, http.StatusUnauthorized, errorResponse{Error: "authentication required"})
				return
			}
			s.handleAuthInternalError(w, r, "authenticate", err)
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
	})
}

func (s *Server) requireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, ok := auth.PrincipalFromContext(r.Context())
		if !ok {
			s.writeJSON(w, r, http.StatusUnauthorized, errorResponse{Error: "authentication required"})
			return
		}
		cookieValue := ""
		if cookie, err := r.Cookie(s.authCfg.CSRFCookieName()); err == nil {
			cookieValue = cookie.Value
		}
		err := s.auth.ValidateCSRF(
			r.Context(),
			principal.SessionID,
			r.Header.Get(authCSRFHeader),
			cookieValue,
		)
		if err != nil {
			if errors.Is(err, auth.ErrInvalidCSRF) {
				s.writeJSON(w, r, http.StatusForbidden, errorResponse{Error: "invalid csrf token"})
				return
			}
			s.handleAuthInternalError(w, r, "validate_csrf", err)
			return
		}
		next.ServeHTTP(w, r)
	})
}
