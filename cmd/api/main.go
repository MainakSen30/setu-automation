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
	keyring, err := organisation.LoadOutboxKeyring()
	if err != nil {
		return fmt.Errorf("load invitation outbox keyring: %w", err)
	}
	invitationSender, err := organisation.NewInvitationSender(authCfg.DevEmailDir)
	if err != nil {
		return fmt.Errorf("configure invitation delivery: %w", err)
	}
	organisationService, err := organisation.NewService(
		pool,
		organisation.WithInvitationTTL(invitationTTL),
		organisation.WithInvitationSender(invitationSender),
		organisation.WithOutboxKeyring(keyring),
	)
	if err != nil {
		return fmt.Errorf("configure organisations: %w", err)
	}

	// In-process worker uses a separate dedicated role and pool; no migration
	// credentials are ever passed to it.
	var worker *organisation.OutboxWorker
	if workerCfg, err := database.LoadWorkerConfig(); err == nil {
		workerPool, err := database.New(ctx, workerCfg)
		if err != nil {
			return fmt.Errorf("connect worker database: %s", workerCfg.Redact(err.Error()))
		}
		defer workerPool.Close()
		if err := database.VerifyWorkerRole(ctx, workerPool); err != nil {
			return fmt.Errorf("verify worker database role: %w", err)
		}
		outboxCfg, err := organisation.LoadWorkerConfig()
		if err != nil {
			return fmt.Errorf("load outbox worker config: %w", err)
		}
		worker, err = organisation.NewOutboxWorker(workerPool, keyring, invitationSender, outboxCfg, logger)
		if err != nil {
			return fmt.Errorf("configure outbox worker: %w", err)
		}
		go func() {
			if err := worker.Run(ctx); err != nil {
				logger.Error("outbox worker stopped", "error", err)
			}
		}()
	} else if os.Getenv(database.EnvWorkerDatabaseURL) != "" {
		return fmt.Errorf("load worker config: %w", err)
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
