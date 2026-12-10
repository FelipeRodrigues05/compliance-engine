// Package config reads the engine's settings from the environment (12-factor).
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
)

// Config is every setting of the engine.
type Config struct {
	HTTPAddr        string
	ShutdownTimeout time.Duration
	LogLevel        slog.Level
	Environment     string

	DatabaseURL      string
	DatabaseMaxConns int32
	MigrateOnStart   bool

	AMQPURL              string
	ScreeningConcurrency int
	ScreeningMaxAge      time.Duration
	EventConcurrency     int
	EventMaxAttempts     int
	HandlerTimeout       time.Duration

	OutboxBatchSize      int
	OutboxPollInterval   time.Duration
	OutboxMaxBackoff     time.Duration
	OutboxConfirmTimeout time.Duration
	OutboxRetention      time.Duration

	// JWTSecret is the bank's HMAC secret: the engine accepts the bank's tokens.
	JWTSecret string
	// AnalystClientIDs are the OAuth clients allowed to decide reviews and AML flags.
	AnalystClientIDs   []string
	CORSAllowedOrigins []string

	RiskRejectMax  int
	RiskReviewMax  int
	RiskTimezone   string
	PreApprovalTTL time.Duration
}

// Load reads the configuration from getenv (os.Getenv in production).
func Load(getenv func(string) string) (Config, error) {
	e := env{get: getenv}
	c := Config{
		HTTPAddr:        e.str("HTTP_ADDR", ":8090"),
		ShutdownTimeout: e.duration("SHUTDOWN_TIMEOUT", 20*time.Second),
		LogLevel:        e.level("LOG_LEVEL", slog.LevelInfo),
		Environment:     e.str("APP_ENVIRONMENT", "local"),

		DatabaseURL:      e.required("DATABASE_URL"),
		DatabaseMaxConns: int32(e.int("DATABASE_MAX_CONNS", 10)),
		MigrateOnStart:   e.bool("MIGRATE_ON_START", true),

		AMQPURL:              e.required("AMQP_URL"),
		ScreeningConcurrency: e.int("SCREENING_CONCURRENCY", 16),
		ScreeningMaxAge:      e.duration("SCREENING_MAX_AGE", 10*time.Second),
		EventConcurrency:     e.int("EVENT_CONCURRENCY", 4),
		EventMaxAttempts:     e.int("EVENT_MAX_ATTEMPTS", 3),
		HandlerTimeout:       e.duration("HANDLER_TIMEOUT", 15*time.Second),

		OutboxBatchSize:      e.int("OUTBOX_BATCH_SIZE", 100),
		OutboxPollInterval:   e.duration("OUTBOX_POLL_INTERVAL", 500*time.Millisecond),
		OutboxMaxBackoff:     e.duration("OUTBOX_MAX_BACKOFF", 30*time.Second),
		OutboxConfirmTimeout: e.duration("OUTBOX_CONFIRM_TIMEOUT", 5*time.Second),
		OutboxRetention:      e.duration("OUTBOX_RETENTION", 7*24*time.Hour),

		JWTSecret:          e.required("JWT_SECRET"),
		AnalystClientIDs:   e.list("ANALYST_CLIENT_IDS"),
		CORSAllowedOrigins: e.list("CORS_ALLOWED_ORIGINS"),

		RiskRejectMax:  e.int("RISK_REJECT_MAX", 50),
		RiskReviewMax:  e.int("RISK_REVIEW_MAX", 80),
		RiskTimezone:   e.str("RISK_TIMEZONE", "America/Sao_Paulo"),
		PreApprovalTTL: e.duration("PRE_APPROVAL_TTL", 24*time.Hour),
	}
	for _, check := range []struct {
		ok  bool
		msg string
	}{
		{len(c.JWTSecret) >= 32, "JWT_SECRET must be at least 32 bytes (HS256)"},
		{c.ScreeningConcurrency > 0, "SCREENING_CONCURRENCY must be positive"},
		{c.EventConcurrency > 0, "EVENT_CONCURRENCY must be positive"},
		{c.EventMaxAttempts > 0, "EVENT_MAX_ATTEMPTS must be positive"},
		{c.OutboxBatchSize > 0, "OUTBOX_BATCH_SIZE must be positive"},
		{c.OutboxPollInterval > 0, "OUTBOX_POLL_INTERVAL must be positive"},
		{c.PreApprovalTTL > 0, "PRE_APPROVAL_TTL must be positive"},
	} {
		if !check.ok {
			e.errs = append(e.errs, errors.New(check.msg))
		}
	}
	return c, errors.Join(e.errs...)
}

type env struct {
	get  func(string) string
	errs []error
}

func (e *env) str(key, def string) string {
	if v := strings.TrimSpace(e.get(key)); v != "" {
		return v
	}
	return def
}

func (e *env) required(key string) string {
	v := strings.TrimSpace(e.get(key))
	if v == "" {
		e.errs = append(e.errs, fmt.Errorf("%s is required", key))
	}
	return v
}

func (e *env) int(key string, def int) int {
	v := e.str(key, "")
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		e.errs = append(e.errs, fmt.Errorf("%s: %w", key, err))
		return def
	}
	return n
}

func (e *env) bool(key string, def bool) bool {
	v := e.str(key, "")
	if v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		e.errs = append(e.errs, fmt.Errorf("%s: %w", key, err))
		return def
	}
	return b
}

func (e *env) duration(key string, def time.Duration) time.Duration {
	v := e.str(key, "")
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		e.errs = append(e.errs, fmt.Errorf("%s: %w", key, err))
		return def
	}
	return d
}

func (e *env) level(key string, def slog.Level) slog.Level {
	v := e.str(key, "")
	if v == "" {
		return def
	}
	var l slog.Level
	if err := l.UnmarshalText([]byte(v)); err != nil {
		e.errs = append(e.errs, fmt.Errorf("%s: %w", key, err))
		return def
	}
	return l
}

func (e *env) list(key string) []string {
	var out []string
	for item := range strings.SplitSeq(e.get(key), ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}
