package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"deskpilot/internal/ai"
	"deskpilot/internal/config"
	"deskpilot/internal/handler"
	"deskpilot/internal/repository"
	"deskpilot/internal/service"
	"deskpilot/internal/shop"
	"deskpilot/internal/worker"
)

func main() {
	// Use UTC for consistent timestamp storage and policy evaluation details.
	time.Local = time.UTC
	cfg, err := config.Load()
	if err != nil {
		fatal("config", err)
	}
	log := newLogger(cfg.LogLevel)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store, err := repository.New(ctx, cfg.DatabaseURL)
	if err != nil {
		fatal("database", err)
	}
	defer store.Close()
	if err := store.Migrate(ctx); err != nil {
		fatal("migrate", err)
	}
	if err := store.SeedOrders(ctx, cfg.InboxPath); err != nil {
		fatal("seed orders", err)
	}
	requeued, uncertain, err := store.RecoverInFlight(ctx)
	if err != nil {
		fatal("recover in-flight jobs", err)
	}
	if requeued > 0 || uncertain > 0 {
		log.Info("recovered_unfinished_work", "requeued_messages", requeued, "uncertain_actions", uncertain)
	}

	aiClient := ai.New(cfg.AIBaseURL, cfg.AITimeout, cfg.AIMaxConcurrency, cfg.AIMaxRetries)
	shopClient := shop.New(cfg.ShopBaseURL, cfg.ShopTimeout, cfg.LedgerTimeout)
	executor := shop.NewExecutor(shopClient, store, cfg.LedgerTimeout)
	svc, err := service.New(store, aiClient, executor, cfg.PolicyNow, log)
	if err != nil {
		fatal("service", err)
	}

	pool := worker.New(svc, log, cfg.AIMaxConcurrency)
	svc.SetNotifier(pool.Notify)
	pool.Start()
	go pool.ReconcileLoop(ctx, 5*time.Second)

	srv := &http.Server{
		Addr:              cfg.APIAddr,
		Handler:           handler.NewRouter(svc, log).Engine(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info("api listening", "addr", cfg.APIAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case <-ctx.Done():
		log.Info("shutdown requested")
	case err := <-errCh:
		log.Error("http server failed", "error", err.Error())
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Error("http shutdown error", "error", err.Error())
	}
	stopCtx, stopCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer stopCancel()
	if err := pool.Stop(stopCtx); err != nil {
		log.Error("worker shutdown error", "error", err.Error())
	}
	log.Info("shutdown complete")
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}

func fatal(step string, err error) {
	slog.Error("startup failed", "step", step, "error", err.Error())
	os.Exit(1)
}
