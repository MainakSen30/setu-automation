package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"example.com/setu/internal/auth"
	"example.com/setu/internal/config"
)

type stubAuthService struct {
	register     func(context.Context, auth.RegisterInput) error
	verifyEmail  func(context.Context, string) error
	login        func(context.Context, string, string) (auth.LoginResult, error)
	authenticate func(context.Context, string) (auth.Principal, error)
	validateCSRF func(context.Context, string, string, string) error
	logout       func(context.Context, string) error
}

func (s *stubAuthService) Register(ctx context.Context, input auth.RegisterInput) error {
	if s.register != nil {
		return s.register(ctx, input)
	}
	return nil
}

func (s *stubAuthService) VerifyEmail(ctx context.Context, token string) error {
	if s.verifyEmail != nil {
		return s.verifyEmail(ctx, token)
	}
	return nil
}

func (s *stubAuthService) Login(ctx context.Context, email, password string) (auth.LoginResult, error) {
	if s.login != nil {
		return s.login(ctx, email, password)
	}
	return auth.LoginResult{}, errors.New("stub login not configured")
}

func (s *stubAuthService) Authenticate(ctx context.Context, token string) (auth.Principal, error) {
	if s.authenticate != nil {
		return s.authenticate(ctx, token)
	}
	return auth.Principal{}, auth.ErrUnauthenticated
}

func (s *stubAuthService) ValidateCSRF(ctx context.Context, sessionID, header, cookie string) error {
	if s.validateCSRF != nil {
		return s.validateCSRF(ctx, sessionID, header, cookie)
	}
	return auth.ErrInvalidCSRF
}

func (s *stubAuthService) Logout(ctx context.Context, sessionID string) error {
	if s.logout != nil {
		return s.logout(ctx, sessionID)
	}
	return nil
}

func testAuthConfig() auth.Config {
	return auth.Config{
		Environment:     "production",
		CookieName:      "setu_session",
		CookieSecure:    true,
		SessionTTL:      time.Hour,
		VerificationTTL: time.Hour,
	}
}

func newAuthTestHandler(stub AuthService, cfg auth.Config) http.Handler {
	return New(config.Config{HTTPAddr: ":0"}, slog.New(slog.DiscardHandler), Dependencies{
		Auth:       stub,
		AuthConfig: cfg,
	}).Handler()
}

func newAuthTestHandlerWithLog(stub AuthService, cfg auth.Config, log *slog.Logger) http.Handler {
	return New(config.Config{HTTPAddr: ":0"}, log, Dependencies{
		Auth:       stub,
		AuthConfig: cfg,
	}).Handler()
}

func jsonRequest(method, target, body string) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.10:4321"
	return req
}

func cookieByName(cookies []*http.Cookie, name string) *http.Cookie {
	for _, c := range cookies {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func TestLoginSetsSessionCookiesWithoutExposingTokens(t *testing.T) {
	expiresAt := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	const (
		sessionToken = "raw-session-token-must-stay-in-cookie"
		csrfToken    = "raw-csrf-token-must-stay-in-cookie"
		password     = "a-very-secret-password"
	)
	var gotEmail, gotPassword string
	stub := &stubAuthService{
		login: func(_ context.Context, email, pw string) (auth.LoginResult, error) {
			gotEmail, gotPassword = email, pw
			return auth.LoginResult{
				SessionToken: sessionToken,
				CSRFToken:    csrfToken,
				ExpiresAt:    expiresAt,
				User: auth.User{
					ID:            "0190f5d0-0000-7000-8000-000000000001",
					Email:         "ada@example.com",
					DisplayName:   "Ada Lovelace",
					Status:        "active",
					EmailVerified: true,
				},
			}, nil
		},
	}
	handler := newAuthTestHandler(stub, testAuthConfig())

	rec := httptest.NewRecorder()
	req := jsonRequest(http.MethodPost, "/api/v1/auth/login", `{"email":"Ada@Example.com","password":"a-very-secret-password"}`)
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	if gotEmail != "Ada@Example.com" || gotPassword != password {
		t.Errorf("Login() received (%q, %q), want submitted values", gotEmail, gotPassword)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}

	rawBody := rec.Body.String()
	if strings.Contains(rawBody, sessionToken) || strings.Contains(rawBody, csrfToken) || strings.Contains(rawBody, password) {
		t.Errorf("login response leaks secret material: %s", rawBody)
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if len(body) != 1 || body["user"] == nil {
		t.Errorf("login response fields = %v, want only user", body)
	}
	var user map[string]any
	if err := json.Unmarshal(body["user"], &user); err != nil {
		t.Fatalf("decode user: %v", err)
	}
	wantUser := map[string]any{
		"id":             "0190f5d0-0000-7000-8000-000000000001",
		"email":          "ada@example.com",
		"display_name":   "Ada Lovelace",
		"status":         "active",
		"email_verified": true,
	}
	if fmt.Sprint(user) != fmt.Sprint(wantUser) {
		t.Errorf("user = %v, want %v", user, wantUser)
	}

	cookies := rec.Result().Cookies()
	if len(cookies) != 2 {
		t.Fatalf("cookies = %d, want 2", len(cookies))
	}
	session := cookieByName(cookies, "setu_session")
	if session == nil {
		t.Fatal("session cookie missing")
	}
	if session.Value != sessionToken || !session.HttpOnly || !session.Secure || session.SameSite != http.SameSiteLaxMode ||
		session.Path != "/" || session.Domain != "" {
		t.Errorf("session cookie = %+v", session)
	}
	if session.MaxAge <= 0 || session.MaxAge > 3600 || !session.Expires.Equal(expiresAt) {
		t.Errorf("session cookie MaxAge/Expires = (%d, %v), want (0..3600, %v)", session.MaxAge, session.Expires, expiresAt)
	}

	csrf := cookieByName(cookies, "setu_session_csrf")
	if csrf == nil {
		t.Fatal("csrf cookie missing")
	}
	if csrf.Value != csrfToken || csrf.HttpOnly || !csrf.Secure || csrf.SameSite != http.SameSiteLaxMode ||
		csrf.Path != "/" || csrf.Domain != "" {
		t.Errorf("csrf cookie = %+v", csrf)
	}
}

func TestCookiesUseConfiguredNameAndDomain(t *testing.T) {
	cfg := testAuthConfig()
	cfg.CookieName = "custom_session"
	cfg.CookieDomain = "example.com"
	expiresAt := time.Now().UTC().Add(time.Hour)
	stub := &stubAuthService{
		login: func(context.Context, string, string) (auth.LoginResult, error) {
			return auth.LoginResult{
				SessionToken: "session-value",
				CSRFToken:    "csrf-value",
				ExpiresAt:    expiresAt,
				User:         auth.User{ID: "id", Email: "a@b.com", DisplayName: "A", Status: "active", EmailVerified: true},
			}, nil
		},
		authenticate: func(context.Context, string) (auth.Principal, error) {
			return auth.Principal{
				User:      auth.User{ID: "id", Email: "a@b.com", DisplayName: "A", Status: "active", EmailVerified: true},
				SessionID: "session-id",
			}, nil
		},
		validateCSRF: func(_ context.Context, sessionID, header, cookie string) error {
			if sessionID == "session-id" && header == "csrf-value" && cookie == "csrf-value" {
				return nil
			}
			return auth.ErrInvalidCSRF
		},
	}
	handler := newAuthTestHandler(stub, cfg)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, jsonRequest(http.MethodPost, "/api/v1/auth/login", `{"email":"a@b.com","password":"password-value"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d, want 200", rec.Code)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 2 {
		t.Fatalf("login cookies = %d, want 2", len(cookies))
	}
	for _, name := range []string{"custom_session", "custom_session_csrf"} {
		c := cookieByName(cookies, name)
		if c == nil || c.Domain != "example.com" {
			t.Errorf("cookie %s = %+v, want Domain example.com", name, c)
		}
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	req.RemoteAddr = "192.0.2.10:4321"
	req.AddCookie(&http.Cookie{Name: "custom_session", Value: "session-token"})
	req.AddCookie(&http.Cookie{Name: "custom_session_csrf", Value: "csrf-value"})
	req.Header.Set(authCSRFHeader, "csrf-value")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("logout status = %d, want 204; body = %s", rec.Code, rec.Body.String())
	}
	cleared := rec.Result().Cookies()
	if len(cleared) != 2 {
		t.Fatalf("logout cookies = %d, want 2", len(cleared))
	}
	for _, name := range []string{"custom_session", "custom_session_csrf"} {
		c := cookieByName(cleared, name)
		if c == nil || c.Value != "" || c.MaxAge >= 0 || !c.Expires.Before(time.Now()) || c.Domain != "example.com" || c.Path != "/" || !c.Secure {
			t.Errorf("cleared cookie %s = %+v", name, c)
		}
	}
	if c := cookieByName(cleared, "custom_session"); c != nil && !c.HttpOnly {
		t.Error("cleared session cookie lost HttpOnly")
	}
	if c := cookieByName(cleared, "custom_session_csrf"); c != nil && c.HttpOnly {
		t.Error("cleared csrf cookie unexpectedly has HttpOnly")
	}
}

func TestLoginErrorResponsesAndBodyValidation(t *testing.T) {
	password := "a-very-secret-password"
	cases := []struct {
		name       string
		body       string
		contentTyp string
		err        error
		wantStatus int
		wantError  string
	}{
		{"invalid credentials", `{"email":"a@b.com","password":"wrong"}`, "application/json", auth.ErrInvalidCredentials, http.StatusUnauthorized, "invalid email or password"},
		{"account not active", `{"email":"a@b.com","password":"wrong"}`, "application/json", auth.ErrAccountNotActive, http.StatusForbidden, "account is not active"},
		{"validation", `{"email":"bad","password":""}`, "application/json", &auth.ValidationError{Message: "email is invalid"}, http.StatusBadRequest, "email is invalid"},
		{"hashing busy", `{"email":"a@b.com","password":"pw"}`, "application/json", fmt.Errorf("verify: %w", auth.ErrPasswordHashingBusy), http.StatusServiceUnavailable, "authentication temporarily unavailable"},
		{"internal", `{"email":"a@b.com","password":"pw"}`, "application/json", errors.New("database details"), http.StatusInternalServerError, "internal server error"},
		{"unknown field", `{"email":"a@b.com","password":"pw","remember":true}`, "application/json", nil, http.StatusBadRequest, "invalid request body"},
		{"trailing data", `{"email":"a@b.com","password":"pw"}{"extra":true}`, "application/json", nil, http.StatusBadRequest, "invalid request body"},
		{"empty body", "", "application/json", nil, http.StatusBadRequest, "invalid request body"},
		{"wrong content type", `{"email":"a@b.com","password":"pw"}`, "text/plain", nil, http.StatusUnsupportedMediaType, "content type must be application/json"},
		{"missing content type", `{}`, "", nil, http.StatusUnsupportedMediaType, "content type must be application/json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			stub := &stubAuthService{
				login: func(context.Context, string, string) (auth.LoginResult, error) {
					called = true
					return auth.LoginResult{}, tc.err
				},
			}
			handler := newAuthTestHandler(stub, testAuthConfig())
			req := jsonRequest(http.MethodPost, "/api/v1/auth/login", tc.body)
			if tc.contentTyp == "" {
				req.Header.Del("Content-Type")
			} else {
				req.Header.Set("Content-Type", tc.contentTyp)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			assertErrorBody(t, rec, tc.wantError)
			if strings.Contains(rec.Body.String(), password) || strings.Contains(rec.Body.String(), "database details") {
				t.Errorf("error response leaks details: %s", rec.Body.String())
			}
			if len(rec.Result().Cookies()) != 0 {
				t.Errorf("error response set cookies: %v", rec.Result().Cookies())
			}
			wantCalled := tc.err != nil
			if called != wantCalled {
				t.Errorf("Login() called = %v, want %v", called, wantCalled)
			}
			if tc.wantStatus == http.StatusInternalServerError && !strings.Contains(rec.Body.String(), "internal server error") {
				t.Errorf("internal error body = %s", rec.Body.String())
			}
		})
	}
}

func TestLoginRejectsOversizedBody(t *testing.T) {
	handler := newAuthTestHandler(&stubAuthService{}, testAuthConfig())
	body := `{"email":"a@b.com","password":"` + strings.Repeat("x", maxAuthRequestBody) + `"}`
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, jsonRequest(http.MethodPost, "/api/v1/auth/login", body))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413; body = %s", rec.Code, rec.Body.String())
	}
	assertErrorBody(t, rec, "request body too large")
}

func TestRegisterResponses(t *testing.T) {
	var gotInput auth.RegisterInput
	stub := &stubAuthService{
		register: func(_ context.Context, input auth.RegisterInput) error {
			gotInput = input
			return nil
		},
	}
	handler := newAuthTestHandler(stub, testAuthConfig())
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, jsonRequest(http.MethodPost, "/api/v1/auth/register",
		`{"email":"new@example.com","display_name":"New User","password":"a-long-enough-password"}`))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	if gotInput.Email != "new@example.com" || gotInput.DisplayName != "New User" || gotInput.Password != "a-long-enough-password" {
		t.Errorf("Register() input = %+v", gotInput)
	}
	var body statusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Status != "verification_pending" {
		t.Errorf("body = %s, err = %v; want verification_pending status", rec.Body.String(), err)
	}
	if strings.Contains(rec.Body.String(), "a-long-enough-password") || strings.Contains(rec.Body.String(), "token") || len(rec.Result().Cookies()) != 0 {
		t.Errorf("register response unexpected: body=%s cookies=%v", rec.Body.String(), rec.Result().Cookies())
	}

	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantError  string
	}{
		{"validation", &auth.ValidationError{Message: "password must be between 12 and 128 characters"}, http.StatusBadRequest, "password must be between 12 and 128 characters"},
		{"email unavailable", auth.ErrEmailDeliveryUnavailable, http.StatusServiceUnavailable, "email delivery unavailable"},
		{"wrapped email unavailable", fmt.Errorf("send: %w", auth.ErrEmailDeliveryUnavailable), http.StatusServiceUnavailable, "email delivery unavailable"},
		{"hashing busy", fmt.Errorf("hash: %w", auth.ErrPasswordHashingBusy), http.StatusServiceUnavailable, "authentication temporarily unavailable"},
		{"internal", errors.New("insert failed"), http.StatusInternalServerError, "internal server error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubAuthService{
				register: func(context.Context, auth.RegisterInput) error { return tc.err },
			}
			handler := newAuthTestHandler(stub, testAuthConfig())
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, jsonRequest(http.MethodPost, "/api/v1/auth/register",
				`{"email":"new@example.com","display_name":"New User","password":"a-long-enough-password"}`))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			assertErrorBody(t, rec, tc.wantError)
			if len(rec.Result().Cookies()) != 0 {
				t.Errorf("error response set cookies")
			}
		})
	}
}

func TestVerifyEmailResponses(t *testing.T) {
	var gotToken string
	stub := &stubAuthService{
		verifyEmail: func(_ context.Context, token string) error {
			gotToken = token
			return nil
		},
	}
	handler := newAuthTestHandler(stub, testAuthConfig())
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, jsonRequest(http.MethodPost, "/api/v1/auth/verify-email", `{"token":"verification-token-value"}`))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want 204; body = %s", rec.Code, rec.Body.String())
	}
	if gotToken != "verification-token-value" {
		t.Errorf("VerifyEmail() token = %q", gotToken)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("204 body = %q, want empty", rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}

	for _, tc := range []struct {
		name       string
		err        error
		wantStatus int
		wantError  string
	}{
		{"invalid token", auth.ErrInvalidVerificationToken, http.StatusBadRequest, "invalid or expired verification token"},
		{"internal", errors.New("query failed"), http.StatusInternalServerError, "internal server error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubAuthService{
				verifyEmail: func(context.Context, string) error { return tc.err },
			}
			handler := newAuthTestHandler(stub, testAuthConfig())
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, jsonRequest(http.MethodPost, "/api/v1/auth/verify-email", `{"token":"bad"}`))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			assertErrorBody(t, rec, tc.wantError)
		})
	}

	// Missing token reaches the service, which rejects it generically.
	called := false
	stub = &stubAuthService{
		verifyEmail: func(_ context.Context, token string) error {
			called = true
			if token != "" {
				t.Errorf("token = %q, want empty", token)
			}
			return auth.ErrInvalidVerificationToken
		},
	}
	handler = newAuthTestHandler(stub, testAuthConfig())
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, jsonRequest(http.MethodPost, "/api/v1/auth/verify-email", `{}`))
	if rec.Code != http.StatusBadRequest || !called {
		t.Errorf("missing token status = %d, called = %v; want 400, true", rec.Code, called)
	}
}

func TestMeAuthenticationAndMinimalResponse(t *testing.T) {
	const sessionToken = "session-cookie-value"

	t.Run("missing cookie", func(t *testing.T) {
		called := false
		stub := &stubAuthService{
			authenticate: func(context.Context, string) (auth.Principal, error) {
				called = true
				return auth.Principal{}, nil
			},
		}
		handler := newAuthTestHandler(stub, testAuthConfig())
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
		assertErrorBody(t, rec, "authentication required")
		if called {
			t.Error("Authenticate() called without cookie")
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
	})

	t.Run("invalid or expired cookie", func(t *testing.T) {
		var gotToken string
		stub := &stubAuthService{
			authenticate: func(_ context.Context, token string) (auth.Principal, error) {
				gotToken = token
				return auth.Principal{}, auth.ErrUnauthenticated
			},
		}
		handler := newAuthTestHandler(stub, testAuthConfig())
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
		req.AddCookie(&http.Cookie{Name: "setu_session", Value: sessionToken})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401; body = %s", rec.Code, rec.Body.String())
		}
		assertErrorBody(t, rec, "authentication required")
		if gotToken != sessionToken {
			t.Errorf("Authenticate() token = %q, want cookie value", gotToken)
		}
		if strings.Contains(rec.Body.String(), sessionToken) {
			t.Error("401 response leaks session token")
		}
	})

	t.Run("internal error", func(t *testing.T) {
		stub := &stubAuthService{
			authenticate: func(context.Context, string) (auth.Principal, error) {
				return auth.Principal{}, errors.New("load session failed")
			},
		}
		handler := newAuthTestHandler(stub, testAuthConfig())
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
		req.AddCookie(&http.Cookie{Name: "setu_session", Value: sessionToken})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		assertErrorBody(t, rec, "internal server error")
	})

	t.Run("valid session", func(t *testing.T) {
		stub := &stubAuthService{
			authenticate: func(_ context.Context, token string) (auth.Principal, error) {
				if token != sessionToken {
					t.Errorf("Authenticate() token = %q", token)
				}
				return auth.Principal{
					User: auth.User{
						ID:            "0190f5d0-0000-7000-8000-000000000001",
						Email:         "ada@example.com",
						DisplayName:   "Ada Lovelace",
						Status:        "active",
						EmailVerified: true,
					},
					SessionID: "internal-session-id",
				}, nil
			},
		}
		handler := newAuthTestHandler(stub, testAuthConfig())
		req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
		req.AddCookie(&http.Cookie{Name: "setu_session", Value: sessionToken})
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		var user map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &user); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		want := map[string]any{
			"id":             "0190f5d0-0000-7000-8000-000000000001",
			"email":          "ada@example.com",
			"display_name":   "Ada Lovelace",
			"status":         "active",
			"email_verified": true,
		}
		if fmt.Sprint(user) != fmt.Sprint(want) {
			t.Errorf("me body = %v, want %v", user, want)
		}
		raw := rec.Body.String()
		if strings.Contains(raw, "internal-session-id") || strings.Contains(raw, sessionToken) || strings.Contains(raw, "password") || strings.Contains(raw, "session") {
			t.Errorf("me response contains extra fields: %s", raw)
		}
		if len(rec.Result().Cookies()) != 0 {
			t.Errorf("/me reissued cookies: %v", rec.Result().Cookies())
		}
	})
}

func TestLogoutRequiresCSRFAndRevokes(t *testing.T) {
	const (
		sessionToken = "session-cookie-value"
		csrfToken    = "csrf-cookie-value"
		sessionID    = "internal-session-id"
	)
	newStub := func(t *testing.T) *stubAuthService {
		t.Helper()
		return &stubAuthService{
			authenticate: func(_ context.Context, token string) (auth.Principal, error) {
				if token != sessionToken {
					return auth.Principal{}, auth.ErrUnauthenticated
				}
				return auth.Principal{
					User:      auth.User{ID: "user-id", Email: "a@b.com", DisplayName: "A", Status: "active", EmailVerified: true},
					SessionID: sessionID,
				}, nil
			},
			validateCSRF: func(_ context.Context, sid, header, cookie string) error {
				if sid != sessionID || header != csrfToken || cookie != csrfToken {
					return auth.ErrInvalidCSRF
				}
				return nil
			},
		}
	}

	t.Run("success", func(t *testing.T) {
		stub := newStub(t)
		var revoked string
		stub.logout = func(_ context.Context, sid string) error {
			revoked = sid
			return nil
		}
		handler := newAuthTestHandler(stub, testAuthConfig())
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
		req.AddCookie(&http.Cookie{Name: "setu_session", Value: sessionToken})
		req.AddCookie(&http.Cookie{Name: "setu_session_csrf", Value: csrfToken})
		req.Header.Set(authCSRFHeader, csrfToken)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204; body = %s", rec.Code, rec.Body.String())
		}
		if revoked != sessionID {
			t.Errorf("Logout() session ID = %q, want %q", revoked, sessionID)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("204 body = %q, want empty", rec.Body.String())
		}
		cookies := rec.Result().Cookies()
		if len(cookies) != 2 {
			t.Fatalf("clear cookies = %d, want 2", len(cookies))
		}
		for _, name := range []string{"setu_session", "setu_session_csrf"} {
			c := cookieByName(cookies, name)
			if c == nil || c.Value != "" || c.MaxAge >= 0 || !c.Expires.Before(time.Now()) {
				t.Errorf("cookie %s not cleared: %+v", name, c)
			}
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
	})

	t.Run("missing session", func(t *testing.T) {
		stub := newStub(t)
		handler := newAuthTestHandler(stub, testAuthConfig())
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", rec.Code)
		}
		assertErrorBody(t, rec, "authentication required")
	})

	csrfCases := []struct {
		name   string
		header string
		cookie string
	}{
		{"missing both", "", ""},
		{"missing header", "", csrfToken},
		{"missing cookie", csrfToken, ""},
		{"mismatched", "other-token", csrfToken},
		{"wrong token", csrfToken + "x", csrfToken + "x"},
	}
	for _, tc := range csrfCases {
		t.Run("csrf "+tc.name, func(t *testing.T) {
			stub := newStub(t)
			logoutCalled := false
			stub.logout = func(context.Context, string) error {
				logoutCalled = true
				return nil
			}
			handler := newAuthTestHandler(stub, testAuthConfig())
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
			req.AddCookie(&http.Cookie{Name: "setu_session", Value: sessionToken})
			if tc.cookie != "" {
				req.AddCookie(&http.Cookie{Name: "setu_session_csrf", Value: tc.cookie})
			}
			if tc.header != "" {
				req.Header.Set(authCSRFHeader, tc.header)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403; body = %s", rec.Code, rec.Body.String())
			}
			assertErrorBody(t, rec, "invalid csrf token")
			if logoutCalled {
				t.Error("Logout() called despite failed CSRF validation")
			}
			if len(rec.Result().Cookies()) != 0 {
				t.Error("failed CSRF response cleared cookies")
			}
		})
	}

	t.Run("csrf internal error", func(t *testing.T) {
		stub := newStub(t)
		stub.validateCSRF = func(context.Context, string, string, string) error {
			return errors.New("csrf query failed")
		}
		handler := newAuthTestHandler(stub, testAuthConfig())
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
		req.AddCookie(&http.Cookie{Name: "setu_session", Value: sessionToken})
		req.AddCookie(&http.Cookie{Name: "setu_session_csrf", Value: csrfToken})
		req.Header.Set(authCSRFHeader, csrfToken)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		assertErrorBody(t, rec, "internal server error")
	})

	t.Run("logout store error", func(t *testing.T) {
		stub := newStub(t)
		stub.logout = func(context.Context, string) error { return errors.New("update failed") }
		handler := newAuthTestHandler(stub, testAuthConfig())
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
		req.AddCookie(&http.Cookie{Name: "setu_session", Value: sessionToken})
		req.AddCookie(&http.Cookie{Name: "setu_session_csrf", Value: csrfToken})
		req.Header.Set(authCSRFHeader, csrfToken)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		assertErrorBody(t, rec, "internal server error")
		if len(rec.Result().Cookies()) != 0 {
			t.Error("failed logout cleared cookies")
		}
	})
}

func TestAuthEndpointsRejectUnsupportedMethods(t *testing.T) {
	handler := newAuthTestHandler(&stubAuthService{}, testAuthConfig())
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/auth/register"},
		{http.MethodGet, "/api/v1/auth/login"},
		{http.MethodGet, "/api/v1/auth/verify-email"},
		{http.MethodPost, "/api/v1/auth/me"},
		{http.MethodGet, "/api/v1/auth/logout"},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s status = %d, want 405", tc.method, tc.path, rec.Code)
		}
	}
}

func TestAuthRateLimits(t *testing.T) {
	t.Run("register per IP", func(t *testing.T) {
		calls := 0
		stub := &stubAuthService{
			register: func(context.Context, auth.RegisterInput) error {
				calls++
				return nil
			},
		}
		handler := newAuthTestHandler(stub, testAuthConfig())
		for i := 0; i < authRegisterIPLimit; i++ {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, jsonRequest(http.MethodPost, "/api/v1/auth/register",
				`{"email":"new@example.com","display_name":"N","password":"a-long-enough-password"}`))
			if rec.Code != http.StatusAccepted {
				t.Fatalf("request %d status = %d, want 202", i+1, rec.Code)
			}
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, jsonRequest(http.MethodPost, "/api/v1/auth/register",
			`{"email":"new@example.com","display_name":"N","password":"a-long-enough-password"}`))
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("over-limit status = %d, want 429", rec.Code)
		}
		assertErrorBody(t, rec, "too many requests")
		if rec.Header().Get("Retry-After") == "" {
			t.Error("Retry-After header missing")
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		if calls != authRegisterIPLimit {
			t.Errorf("Register() calls = %d, want %d", calls, authRegisterIPLimit)
		}
	})

	t.Run("login per IP", func(t *testing.T) {
		calls := 0
		stub := &stubAuthService{
			login: func(context.Context, string, string) (auth.LoginResult, error) {
				calls++
				return auth.LoginResult{}, auth.ErrInvalidCredentials
			},
		}
		handler := newAuthTestHandler(stub, testAuthConfig())
		for i := 0; i < authLoginIPLimit; i++ {
			body := fmt.Sprintf(`{"email":"user%d@example.com","password":"wrong-password"}`, i)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, jsonRequest(http.MethodPost, "/api/v1/auth/login", body))
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("request %d status = %d, want 401", i+1, rec.Code)
			}
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, jsonRequest(http.MethodPost, "/api/v1/auth/login",
			`{"email":"another@example.com","password":"wrong-password"}`))
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("over-limit status = %d, want 429", rec.Code)
		}
		if calls != authLoginIPLimit {
			t.Errorf("Login() calls = %d, want %d", calls, authLoginIPLimit)
		}
		seconds, err := strconv.Atoi(rec.Header().Get("Retry-After"))
		if err != nil || seconds < 1 || seconds > int(authLoginIPWindow.Seconds()) {
			t.Errorf("Retry-After = %q, want integer within window", rec.Header().Get("Retry-After"))
		}
	})

	t.Run("login per email across IPs", func(t *testing.T) {
		calls := 0
		stub := &stubAuthService{
			login: func(context.Context, string, string) (auth.LoginResult, error) {
				calls++
				return auth.LoginResult{}, auth.ErrInvalidCredentials
			},
		}
		handler := newAuthTestHandler(stub, testAuthConfig())
		variants := []string{"User@Example.com", " user@example.com", "user@example.com", "USER@EXAMPLE.COM"}
		for i := 0; i < authLoginEmailLimit; i++ {
			req := jsonRequest(http.MethodPost, "/api/v1/auth/login",
				fmt.Sprintf(`{"email":"%s","password":"wrong-password"}`, variants[i%len(variants)]))
			req.RemoteAddr = fmt.Sprintf("192.0.2.%d:4321", i+1)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("request %d status = %d, want 401; body = %s", i+1, rec.Code, rec.Body.String())
			}
		}
		req := jsonRequest(http.MethodPost, "/api/v1/auth/login", `{"email":"user@example.com","password":"wrong-password"}`)
		req.RemoteAddr = "192.0.2.200:4321"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("over-limit status = %d, want 429; body = %s", rec.Code, rec.Body.String())
		}
		if calls != authLoginEmailLimit {
			t.Errorf("Login() calls = %d, want %d", calls, authLoginEmailLimit)
		}
	})

	t.Run("verify per IP", func(t *testing.T) {
		calls := 0
		stub := &stubAuthService{
			verifyEmail: func(context.Context, string) error {
				calls++
				return auth.ErrInvalidVerificationToken
			},
		}
		handler := newAuthTestHandler(stub, testAuthConfig())
		for i := 0; i < authVerifyIPLimit; i++ {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, jsonRequest(http.MethodPost, "/api/v1/auth/verify-email", `{"token":"bad"}`))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("request %d status = %d, want 400", i+1, rec.Code)
			}
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, jsonRequest(http.MethodPost, "/api/v1/auth/verify-email", `{"token":"bad"}`))
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("over-limit status = %d, want 429", rec.Code)
		}
		if calls != authVerifyIPLimit {
			t.Errorf("VerifyEmail() calls = %d, want %d", calls, authVerifyIPLimit)
		}
	})
}

func TestAuthLogsDoNotContainSecrets(t *testing.T) {
	const (
		sessionToken = "raw-session-token-secret"
		csrfToken    = "raw-csrf-token-secret"
		password     = "raw-password-secret"
	)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	stub := &stubAuthService{
		login: func(context.Context, string, string) (auth.LoginResult, error) {
			return auth.LoginResult{
				SessionToken: sessionToken,
				CSRFToken:    csrfToken,
				ExpiresAt:    time.Now().Add(time.Hour),
				User:         auth.User{ID: "id", Email: "a@b.com", DisplayName: "A", Status: "active", EmailVerified: true},
			}, nil
		},
		authenticate: func(context.Context, string) (auth.Principal, error) {
			return auth.Principal{}, errors.New("session lookup failed")
		},
	}
	handler := newAuthTestHandlerWithLog(stub, testAuthConfig(), logger)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, jsonRequest(http.MethodPost, "/api/v1/auth/login",
		`{"email":"a@b.com","password":"raw-password-secret"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("login status = %d, want 200", rec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/auth/me", nil)
	req.AddCookie(&http.Cookie{Name: "setu_session", Value: sessionToken})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("/me status = %d, want 500", rec.Code)
	}

	output := logs.String()
	if output == "" {
		t.Fatal("expected request logs, got none")
	}
	for _, secret := range []string{sessionToken, csrfToken, password} {
		if strings.Contains(output, secret) {
			t.Errorf("logs contain secret %q: %s", secret, output)
		}
	}
	if !strings.Contains(output, "http request") {
		t.Errorf("logs missing request entries: %s", output)
	}
}
