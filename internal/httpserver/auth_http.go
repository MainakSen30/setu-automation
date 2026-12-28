package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"example.com/setu/internal/auth"
)

const (
	authCSRFHeader      = "X-CSRF-Token"
	maxAuthRequestBody  = 16 << 10
	authLoginIPLimit    = 20
	authLoginEmailLimit = 10
	authRegisterIPLimit = 10
	authVerifyIPLimit   = 30
	authLoginIPWindow   = 15 * time.Minute
	authRegisterWindow  = time.Hour
	authVerifyWindow    = 15 * time.Minute
)

// AuthService is the authentication behaviour required by the HTTP layer.
// *auth.Service implements it; tests may provide a stub.
type AuthService interface {
	Register(ctx context.Context, input auth.RegisterInput) error
	VerifyEmail(ctx context.Context, token string) error
	Login(ctx context.Context, email, password string) (auth.LoginResult, error)
	Authenticate(ctx context.Context, sessionToken string) (auth.Principal, error)
	ValidateCSRF(ctx context.Context, sessionID, headerToken, cookieToken string) error
	Logout(ctx context.Context, sessionID string) error
}

type registerRequest struct {
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	Password    string `json:"password"`
}

type verifyEmailRequest struct {
	Token string `json:"token"`
}

type loginRequest struct {
	Email    string `json:"email"`
	Password string `json:"password"`
}

type statusResponse struct {
	Status string `json:"status"`
}

type userResponse struct {
	ID            string `json:"id"`
	Email         string `json:"email"`
	DisplayName   string `json:"display_name"`
	Status        string `json:"status"`
	EmailVerified bool   `json:"email_verified"`
}

type loginResponse struct {
	User userResponse `json:"user"`
}

func userToResponse(user auth.User) userResponse {
	return userResponse{
		ID:            user.ID,
		Email:         user.Email,
		DisplayName:   user.DisplayName,
		Status:        user.Status,
		EmailVerified: user.EmailVerified,
	}
}

func (s *Server) noStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if !s.allowRateLimited(w, r, s.registerIPLimiter, "ip:"+clientIP(r)) {
		return
	}
	var req registerRequest
	if status, message := decodeAuthJSON(w, r, &req); status != 0 {
		s.writeJSON(w, r, status, errorResponse{Error: message})
		return
	}
	err := s.auth.Register(r.Context(), auth.RegisterInput{
		Email:       req.Email,
		DisplayName: req.DisplayName,
		Password:    req.Password,
	})
	if err != nil {
		switch {
		case auth.IsValidationError(err):
			var ve *auth.ValidationError
			errors.As(err, &ve)
			s.writeJSON(w, r, http.StatusBadRequest, errorResponse{Error: ve.Message})
		case errors.Is(err, auth.ErrEmailDeliveryUnavailable):
			s.writeJSON(w, r, http.StatusServiceUnavailable, errorResponse{Error: "email delivery unavailable"})
		case errors.Is(err, auth.ErrPasswordHashingBusy):
			s.writeJSON(w, r, http.StatusServiceUnavailable, errorResponse{Error: "authentication temporarily unavailable"})
		default:
			s.handleAuthInternalError(w, r, "register", err)
		}
		return
	}
	// The same status/body is returned for a new address and an existing
	// address so registration does not disclose account existence.
	s.writeJSON(w, r, http.StatusAccepted, statusResponse{Status: "verification_pending"})
}

func (s *Server) handleVerifyEmail(w http.ResponseWriter, r *http.Request) {
	if !s.allowRateLimited(w, r, s.verifyIPLimiter, "ip:"+clientIP(r)) {
		return
	}
	var req verifyEmailRequest
	if status, message := decodeAuthJSON(w, r, &req); status != 0 {
		s.writeJSON(w, r, status, errorResponse{Error: message})
		return
	}
	err := s.auth.VerifyEmail(r.Context(), req.Token)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrInvalidVerificationToken):
			s.writeJSON(w, r, http.StatusBadRequest, errorResponse{Error: "invalid or expired verification token"})
		default:
			s.handleAuthInternalError(w, r, "verify_email", err)
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.allowRateLimited(w, r, s.loginIPLimiter, "ip:"+clientIP(r)) {
		return
	}
	var req loginRequest
	if status, message := decodeAuthJSON(w, r, &req); status != 0 {
		s.writeJSON(w, r, status, errorResponse{Error: message})
		return
	}
	if emailKey := strings.ToLower(strings.TrimSpace(req.Email)); emailKey != "" {
		if len(emailKey) > 254 {
			emailKey = emailKey[:254]
		}
		if !s.allowRateLimited(w, r, s.loginEmailLimiter, "email:"+emailKey) {
			return
		}
	}
	result, err := s.auth.Login(r.Context(), req.Email, req.Password)
	if err != nil {
		switch {
		case auth.IsValidationError(err):
			var ve *auth.ValidationError
			errors.As(err, &ve)
			s.writeJSON(w, r, http.StatusBadRequest, errorResponse{Error: ve.Message})
		case errors.Is(err, auth.ErrInvalidCredentials):
			s.writeJSON(w, r, http.StatusUnauthorized, errorResponse{Error: "invalid email or password"})
		case errors.Is(err, auth.ErrAccountNotActive):
			s.writeJSON(w, r, http.StatusForbidden, errorResponse{Error: "account is not active"})
		case errors.Is(err, auth.ErrPasswordHashingBusy):
			s.writeJSON(w, r, http.StatusServiceUnavailable, errorResponse{Error: "authentication temporarily unavailable"})
		default:
			s.handleAuthInternalError(w, r, "login", err)
		}
		return
	}
	s.setSessionCookies(w, result)
	s.writeJSON(w, r, http.StatusOK, loginResponse{User: userToResponse(result.User)})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		s.writeJSON(w, r, http.StatusUnauthorized, errorResponse{Error: "authentication required"})
		return
	}
	s.writeJSON(w, r, http.StatusOK, userToResponse(principal.User))
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		s.writeJSON(w, r, http.StatusUnauthorized, errorResponse{Error: "authentication required"})
		return
	}
	if err := s.auth.Logout(r.Context(), principal.SessionID); err != nil {
		s.handleAuthInternalError(w, r, "logout", err)
		return
	}
	s.clearSessionCookies(w)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) setSessionCookies(w http.ResponseWriter, result auth.LoginResult) {
	maxAge := int(time.Until(result.ExpiresAt).Seconds())
	if maxAge < 1 {
		maxAge = 1
	}
	domain := s.authCfg.CookieDomain
	sameSite := http.SameSiteLaxMode
	secure := s.authCfg.CookieSecure
	http.SetCookie(w, &http.Cookie{
		Name:     s.authCfg.CookieName,
		Value:    result.SessionToken,
		Path:     "/",
		Domain:   domain,
		Expires:  result.ExpiresAt,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   secure,
		SameSite: sameSite,
	})
	http.SetCookie(w, &http.Cookie{
		Name:     s.authCfg.CSRFCookieName(),
		Value:    result.CSRFToken,
		Path:     "/",
		Domain:   domain,
		Expires:  result.ExpiresAt,
		MaxAge:   maxAge,
		HttpOnly: false,
		Secure:   secure,
		SameSite: sameSite,
	})
}

func (s *Server) clearSessionCookies(w http.ResponseWriter) {
	expired := time.Unix(1, 0).UTC()
	domain := s.authCfg.CookieDomain
	sameSite := http.SameSiteLaxMode
	secure := s.authCfg.CookieSecure
	for _, c := range []struct {
		name     string
		httpOnly bool
	}{
		{name: s.authCfg.CookieName, httpOnly: true},
		{name: s.authCfg.CSRFCookieName(), httpOnly: false},
	} {
		http.SetCookie(w, &http.Cookie{
			Name:     c.name,
			Value:    "",
			Path:     "/",
			Domain:   domain,
			Expires:  expired,
			MaxAge:   -1,
			HttpOnly: c.httpOnly,
			Secure:   secure,
			SameSite: sameSite,
		})
	}
}

func decodeAuthJSON(w http.ResponseWriter, r *http.Request, dst any) (int, string) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		return http.StatusUnsupportedMediaType, "content type must be application/json"
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAuthRequestBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return http.StatusRequestEntityTooLarge, "request body too large"
		}
		return http.StatusBadRequest, "invalid request body"
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return http.StatusBadRequest, "invalid request body"
	}
	return 0, ""
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	if r.RemoteAddr == "" {
		return "unknown"
	}
	return r.RemoteAddr
}

func (s *Server) allowRateLimited(w http.ResponseWriter, r *http.Request, limiter *auth.RateLimiter, key string) bool {
	allowed, retryAfter := limiter.Allow(key)
	if allowed {
		return true
	}
	seconds := int(math.Ceil(retryAfter.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	s.writeJSON(w, r, http.StatusTooManyRequests, errorResponse{Error: "too many requests"})
	return false
}

func (s *Server) handleAuthInternalError(w http.ResponseWriter, r *http.Request, operation string, err error) {
	s.log.Error("auth request failed",
		"request_id", middleware.GetReqID(r.Context()),
		"operation", operation,
		"error", err,
	)
	s.writeJSON(w, r, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
}
