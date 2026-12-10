// Command compliance-engine screens every money movement of NexWallet, runs KYC and
// keeps the AML case queue. It talks to the bank over RabbitMQ only.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // the distroless image has no zoneinfo

	"golang.org/x/sync/errgroup"

	"github.com/FelipeRodrigues05/compliance-engine/internal/compliance"
	"github.com/FelipeRodrigues05/compliance-engine/internal/config"
	"github.com/FelipeRodrigues05/compliance-engine/internal/httpapi"
	"github.com/FelipeRodrigues05/compliance-engine/internal/messaging"
	"github.com/FelipeRodrigues05/compliance-engine/internal/observability"
	"github.com/FelipeRodrigues05/compliance-engine/internal/postgres"
	"github.com/FelipeRodrigues05/compliance-engine/internal/risk"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	// The image has no shell or curl: `compliance-engine healthcheck` is the container
	// health probe.
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		os.Exit(healthcheck())
	}
	if err := run(); err != nil {
		slog.Error("compliance-engine stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.Load(os.Getenv)
	if err != nil {
		return fmt.Errorf("configuration: %w", err)
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: cfg.LogLevel})).
		With("service", "compliance-engine", "version", version, "environment", cfg.Environment)
	slog.SetDefault(log)

	location, err := time.LoadLocation(cfg.RiskTimezone)
	if err != nil {
		return fmt.Errorf("RISK_TIMEZONE: %w", err)
	}
	policy := risk.Policy{RejectMax: cfg.RiskRejectMax, ReviewMax: cfg.RiskReviewMax, Location: location}
	if err := policy.Validate(); err != nil {
		return fmt.Errorf("risk policy: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	store, err := connectDatabase(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer store.Close()

	metrics := observability.NewMetrics()
	svc := compliance.NewService(store, policy, cfg.PreApprovalTTL, log)
	broker := messaging.NewBroker(messaging.Config{
		URL:                  cfg.AMQPURL,
		ScreeningConcurrency: cfg.ScreeningConcurrency,
		ScreeningMaxAge:      cfg.ScreeningMaxAge,
		EventConcurrency:     cfg.EventConcurrency,
		EventMaxAttempts:     cfg.EventMaxAttempts,
		HandlerTimeout:       cfg.HandlerTimeout,
		Outbox: messaging.OutboxConfig{
			BatchSize:      cfg.OutboxBatchSize,
			PollInterval:   cfg.OutboxPollInterval,
			MaxBackoff:     cfg.OutboxMaxBackoff,
			ConfirmTimeout: cfg.OutboxConfirmTimeout,
			Retention:      cfg.OutboxRetention,
		},
	}, svc, store, metrics, log)

	ready := func(ctx context.Context) error {
		if err := store.Ping(ctx); err != nil {
			return fmt.Errorf("database: %w", err)
		}
		if !broker.Connected() {
			return errors.New("not connected to RabbitMQ")
		}
		return nil
	}
	server := httpapi.NewServer(cfg.HTTPAddr, httpapi.NewHandler(svc, ready, metrics, httpapi.Options{
		JWTSecret:          []byte(cfg.JWTSecret),
		AnalystClientIDs:   cfg.AnalystClientIDs,
		CORSAllowedOrigins: cfg.CORSAllowedOrigins,
	}, log))

	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return broker.Run(gctx) })
	g.Go(func() error {
		log.Info("HTTP server listening", "addr", cfg.HTTPAddr)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("HTTP server: %w", err)
		}
		return nil
	})
	g.Go(func() error {
		<-gctx.Done()
		log.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
		defer cancel()
		return server.Shutdown(shutdownCtx)
	})
	return g.Wait()
}

// healthcheck asks the local server whether it is ready; 0 means healthy.
func healthcheck() int {
	addr := os.Getenv("HTTP_ADDR")
	if addr == "" {
		addr = ":8090"
	}
	if strings.HasPrefix(addr, ":") {
		addr = "127.0.0.1" + addr
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// The address is the container's own HTTP_ADDR, not user input.
	url := "http://" + addr + "/health/readiness"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil) //nolint:gosec // G704: own address
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // G704: own address
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "not ready:", resp.Status)
		return 1
	}
	return 0
}

// connectDatabase retries while PostgreSQL starts, then migrates.
func connectDatabase(ctx context.Context, cfg config.Config, log *slog.Logger) (*postgres.Store, error) {
	var store *postgres.Store
	var err error
	for attempt := 1; ; attempt++ {
		connectCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		store, err = postgres.Open(connectCtx, cfg.DatabaseURL, cfg.DatabaseMaxConns)
		cancel()
		if err == nil {
			break
		}
		if attempt == 10 || ctx.Err() != nil {
			return nil, fmt.Errorf("connect to database: %w", err)
		}
		log.Warn("database not reachable yet", "attempt", attempt, "error", err)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt) * time.Second):
		}
	}

	if cfg.MigrateOnStart {
		applied, err := store.Migrate(ctx)
		if err != nil {
			store.Close()
			return nil, err
		}
		log.Info("database migrated", "applied", applied)
	}
	return store, nil
}
