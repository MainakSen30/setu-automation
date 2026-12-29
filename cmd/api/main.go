// Command api runs the Setu HTTP API server.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"example.com/setu/internal/auth"
	"example.com/setu/internal/config"
	"example.com/setu/internal/httpserver"
	"example.com/setu/internal/organisation"
	"example.com/setu/internal/platform"
	"example.com/setu/internal/platform/database"
)

func main() {
	logger := platform.NewLogger(os.Stdout)
	if err := run(logger); err != nil {
		logger.Error("api stopped with error", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	authCfg, err := auth.LoadConfig()
	if err != nil {
		return fmt.Errorf("load auth config: %w", err)
	}
	dbCfg, err := database.LoadConfig()
	if err != nil {
		return fmt.Errorf("load database config: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := database.New(ctx, dbCfg)
	if err != nil {
		return fmt.Errorf("connect database: %s", dbCfg.Redact(err.Error()))
	}
	defer pool.Close()
	if err := database.VerifyRuntimeRole(ctx, pool); err != nil {
		return fmt.Errorf("verify runtime database role: %w", err)
	}

	sender, err := auth.NewEmailSender(authCfg)
	if err != nil {
		return fmt.Errorf("configure email delivery: %w", err)
	}
	authService, err := auth.NewService(pool, authCfg, auth.NewPasswordHasher(), sender)
	if err != nil {
		return fmt.Errorf("configure authentication: %w", err)
	}
	invitationTTL, err := organisation.LoadInvitationTTL()
	if err != nil {
		return fmt.Errorf("load invitation config: %w", err)
	}
	invitationSender, err := organisation.NewInvitationSender(authCfg.DevEmailDir)
	if err != nil {
		return fmt.Errorf("configure invitation delivery: %w", err)
	}
	organisationService, err := organisation.NewService(
		pool,
		organisation.WithInvitationTTL(invitationTTL),
		organisation.WithInvitationSender(invitationSender),
	)
	if err != nil {
		return fmt.Errorf("configure organisations: %w", err)
	}

	srv := httpserver.New(cfg, logger, httpserver.Dependencies{
		Auth:          authService,
		Organisations: organisationService,
		AuthConfig:    authCfg,
	})
	if err := srv.Run(ctx); err != nil {
		return fmt.Errorf("http server: %w", err)
	}

	logger.Info("api stopped cleanly")
	return nil
}
