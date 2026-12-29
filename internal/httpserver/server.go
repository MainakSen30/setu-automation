// Package httpserver wires the Setu HTTP API routes, middleware and server
// lifecycle.
package httpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	"example.com/setu/internal/auth"
	"example.com/setu/internal/config"
)

const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 15 * time.Second
	writeTimeout      = 15 * time.Second
	idleTimeout       = 60 * time.Second
	shutdownTimeout   = 10 * time.Second
)

type healthResponse struct {
	Status string `json:"status"`
}

type errorResponse struct {
	Error string `json:"error"`
}

// Dependencies are the application services wired into the HTTP server.
type Dependencies struct {
	Auth          AuthService
	Organisations OrganisationService
	AuthConfig    auth.Config
}

// Server wraps the HTTP server, its router and logger.
type Server struct {
	http *http.Server
	log  *slog.Logger

	auth                      AuthService
	organisations             OrganisationService
	authCfg                   auth.Config
	registerIPLimiter         *auth.RateLimiter
	verifyIPLimiter           *auth.RateLimiter
	loginIPLimiter            *auth.RateLimiter
	loginEmailLimiter         *auth.RateLimiter
	invitationAcceptIPLimiter *auth.RateLimiter
}

// New builds an API server for the given configuration and dependencies.
func New(cfg config.Config, log *slog.Logger, deps Dependencies) *Server {
	s := &Server{
		log:                       log,
		auth:                      deps.Auth,
		organisations:             deps.Organisations,
		authCfg:                   deps.AuthConfig,
		registerIPLimiter:         auth.NewRateLimiter(authRegisterIPLimit, authRegisterWindow),
		verifyIPLimiter:           auth.NewRateLimiter(authVerifyIPLimit, authVerifyWindow),
		loginIPLimiter:            auth.NewRateLimiter(authLoginIPLimit, authLoginIPWindow),
		loginEmailLimiter:         auth.NewRateLimiter(authLoginEmailLimit, authLoginIPWindow),
		invitationAcceptIPLimiter: auth.NewRateLimiter(invitationAcceptIPLimit, invitationAcceptWindow),
	}
	s.http = &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           s.routes(),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelError),
	}
	return s
}

// Handler returns the server's HTTP handler.
func (s *Server) Handler() http.Handler {
	return s.http.Handler
}

// Run listens and serves requests until ctx is cancelled, then drains
// in-flight requests within the shutdown timeout.
func (s *Server) Run(ctx context.Context) error {
	errCh := make(chan error, 1)
	go func() {
		errCh <- s.http.ListenAndServe()
	}()

	s.log.Info("http server listening", "addr", s.http.Addr)

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("listen and serve: %w", err)
	case <-ctx.Done():
	}

	s.log.Info("http server shutting down")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	if err := s.http.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}

func (s *Server) routes() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(s.logRequests)
	r.Use(s.recoverPanics)

	r.NotFound(func(w http.ResponseWriter, r *http.Request) {
		s.writeJSON(w, r, http.StatusNotFound, errorResponse{Error: "not found"})
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		s.writeJSON(w, r, http.StatusMethodNotAllowed, errorResponse{Error: "method not allowed"})
	})

	r.Get("/health", s.handleHealth)
	r.Route("/api/v1/auth", func(r chi.Router) {
		r.Use(s.noStore)
		r.Post("/register", s.handleRegister)
		r.Post("/verify-email", s.handleVerifyEmail)
		r.Post("/login", s.handleLogin)
		r.With(s.requireAuth).Get("/me", s.handleMe)
		r.With(s.requireAuth, s.requireCSRF).Post("/logout", s.handleLogout)
	})
	r.With(s.noStore, s.requireAuth, s.requireCSRF).Post("/api/v1/organisations", s.handleCreateOrganisation)
	r.With(s.noStore, s.requireAuth).Get("/api/v1/organisations", s.handleListOrganisations)
	r.Group(func(r chi.Router) {
		r.Use(s.noStore, s.requireAuth, s.requireOrganisationContext)
		r.Get("/api/v1/organisations/current", s.handleCurrentOrganisation)
		r.Get("/api/v1/organisations/current/members", s.handleListMembers)
		r.With(s.requireCSRF).Patch("/api/v1/organisations/current/members/{membershipID}/role", s.handleUpdateMemberRole)
		r.With(s.requireCSRF).Post("/api/v1/organisations/current/members/{membershipID}/suspend", s.handleSuspendMember)
		r.With(s.requireCSRF).Post("/api/v1/organisations/current/members/{membershipID}/reactivate", s.handleReactivateMember)
		r.With(s.requireCSRF).Delete("/api/v1/organisations/current/members/{membershipID}", s.handleRemoveMember)
		r.With(s.requireCSRF).Post("/api/v1/organisations/current/ownership-transfer", s.handleTransferOwnership)
		r.Get("/api/v1/organisations/current/invitations", s.handleListInvitations)
		r.With(s.requireCSRF).Post("/api/v1/organisations/current/invitations", s.handleCreateInvitation)
		r.With(s.requireCSRF).Delete("/api/v1/organisations/current/invitations/{invitationID}", s.handleRevokeInvitation)
	})
	r.With(s.noStore, s.requireAuth, s.requireCSRF).Post("/api/v1/invitations/accept", s.handleAcceptInvitation)
	return r
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, r, http.StatusOK, healthResponse{Status: "ok"})
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
		next.ServeHTTP(ww, r)

		status := ww.Status()
		if status == 0 {
			status = http.StatusOK
		}
		s.log.Info("http request",
			"request_id", middleware.GetReqID(r.Context()),
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			"bytes", ww.BytesWritten(),
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

func (s *Server) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			if rec == http.ErrAbortHandler {
				panic(rec)
			}
			s.log.Error("panic recovered",
				"request_id", middleware.GetReqID(r.Context()),
				"panic", fmt.Sprint(rec),
				"stack", string(debug.Stack()),
			)
			s.writeJSON(w, r, http.StatusInternalServerError, errorResponse{Error: "internal server error"})
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) writeJSON(w http.ResponseWriter, r *http.Request, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		s.log.Error("write json response",
			"request_id", middleware.GetReqID(r.Context()),
			"error", err,
		)
	}
}
