// Package httpapi is the engine's REST API: the KYC, credit-score and AML endpoints the
// bank used to serve (same paths and JSON), plus the analysts' review queue.
package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/FelipeRodrigues05/compliance-engine/internal/observability"
	"github.com/FelipeRodrigues05/compliance-engine/internal/postgres"
)

// Service is the part of compliance.Service the API uses.
type Service interface {
	SubmitKYC(ctx context.Context, userID int64, document string) (postgres.KYCRecord, error)
	GetKYC(ctx context.Context, userID int64) (postgres.KYCRecord, error)
	CreditScore(ctx context.Context, userID int64) (int, error)
	AMLFlags(ctx context.Context, status string, limit int) ([]postgres.AMLFlag, error)
	ReviewAMLFlag(ctx context.Context, id int64, report bool, reviewer string) (postgres.AMLFlag, error)
	PendingReviews(ctx context.Context, limit int) ([]postgres.Screening, error)
	GetScreening(ctx context.Context, id uuid.UUID) (postgres.Screening, error)
	DecideReview(ctx context.Context, id uuid.UUID, approve bool, reviewer, note string) (postgres.Screening, error)
}

// ReadinessCheck reports whether the engine can do its work.
type ReadinessCheck func(ctx context.Context) error

// Options configure the API.
type Options struct {
	JWTSecret          []byte
	AnalystClientIDs   []string
	CORSAllowedOrigins []string
}

// NewHandler builds the router with its middleware.
func NewHandler(svc Service, ready ReadinessCheck, metrics *observability.Metrics, opts Options, log *slog.Logger) http.Handler {
	h := &handlers{svc: svc, log: log}
	auth := authenticator{secret: opts.JWTSecret, analysts: opts.AnalystClientIDs}
	authed := func(next http.HandlerFunc) http.Handler { return auth.require(next) }
	analyst := func(next http.HandlerFunc) http.Handler { return auth.require(auth.requireAnalyst(next)) }

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health/liveness", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "UP"})
	})
	mux.HandleFunc("GET /health/readiness", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := ready(ctx); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "DOWN", "reason": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "UP"})
	})
	mux.Handle("GET /metrics", promhttp.HandlerFor(metrics.Registry, promhttp.HandlerOpts{}))

	// Former bank endpoints, unchanged paths.
	mux.Handle("POST /kyc/submit", authed(h.submitKYC))
	mux.Handle("GET /kyc/{userId}", authed(h.getKYC))
	mux.Handle("GET /kyc/credit-score/{userId}", authed(h.creditScore))
	mux.Handle("GET /kyc/aml/flags", analyst(h.listAMLFlags))
	mux.Handle("PATCH /kyc/aml/flags/{flagId}/clear", analyst(h.reviewAMLFlag(false)))
	mux.Handle("PATCH /kyc/aml/flags/{flagId}/report", analyst(h.reviewAMLFlag(true)))

	// Manual review of held movements.
	mux.Handle("GET /compliance/reviews", analyst(h.listReviews))
	mux.Handle("GET /compliance/screenings/{id}", analyst(h.getScreening))
	mux.Handle("POST /compliance/reviews/{id}/approve", analyst(h.decideReview(true)))
	mux.Handle("POST /compliance/reviews/{id}/reject", analyst(h.decideReview(false)))

	var handler http.Handler = mux
	handler = cors(opts.CORSAllowedOrigins, handler)
	handler = securityHeaders(handler)
	handler = instrument(metrics, log, handler)
	handler = recoverPanics(log, handler)
	return handler
}

// NewServer returns an http.Server with timeouts suited to a JSON API.
func NewServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 16,
	}
}

func cors(allowed []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && slices.Contains(allowed, origin) {
			h := w.Header()
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Access-Control-Allow-Credentials", "true")
			h.Add("Vary", "Origin")
			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				h.Set("Access-Control-Allow-Methods", "GET, POST, PATCH, OPTIONS")
				h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept")
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func instrument(m *observability.Metrics, log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		route := r.Pattern // set by the mux; empty when nothing matched
		if route == "" {
			route = "unmatched"
		}
		elapsed := time.Since(start)
		m.HTTPRequests.WithLabelValues(r.Method, route, strconv.Itoa(rec.status)).Inc()
		m.HTTPSeconds.WithLabelValues(r.Method, route).Observe(elapsed.Seconds())
		if route != "GET /health/liveness" && route != "GET /health/readiness" && route != "GET /metrics" {
			log.InfoContext(r.Context(), "http request", "method", r.Method, "path", r.URL.Path,
				"status", rec.status, "duration", elapsed.Round(time.Microsecond))
		}
	})
}

func recoverPanics(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				if err, ok := v.(error); ok && errors.Is(err, http.ErrAbortHandler) {
					panic(v)
				}
				log.ErrorContext(r.Context(), "panic serving request", "path", r.URL.Path, "panic", v)
				writeError(w, r, http.StatusInternalServerError, "internal error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}
