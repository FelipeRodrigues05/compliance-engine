// Package observability holds the engine's Prometheus metrics.
package observability

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Metrics are registered on their own registry, served at /metrics.
type Metrics struct {
	Registry *prometheus.Registry

	Screenings       *prometheus.CounterVec
	ScreeningSeconds prometheus.Histogram
	ScreeningScore   prometheus.Histogram
	EventsConsumed   *prometheus.CounterVec
	OutboxPublished  prometheus.Counter
	OutboxFailed     prometheus.Counter
	BrokerConnected  prometheus.Gauge
	HTTPRequests     *prometheus.CounterVec
	HTTPSeconds      *prometheus.HistogramVec
}

// NewMetrics creates and registers every metric plus the Go runtime collectors.
func NewMetrics() *Metrics {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	m := &Metrics{
		Registry: reg,
		Screenings: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "compliance_screenings_total", Help: "Movements screened, by decision.",
		}, []string{"decision"}),
		ScreeningSeconds: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "compliance_screening_duration_seconds", Help: "Time to decide one screening request.",
			Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2},
		}),
		ScreeningScore: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "compliance_screening_score", Help: "Distribution of risk scores (0-100).",
			Buckets: []float64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100},
		}),
		EventsConsumed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "compliance_events_consumed_total", Help: "Bank events consumed, by type and result.",
		}, []string{"type", "result"}),
		OutboxPublished: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "compliance_outbox_published_total", Help: "Outbox events confirmed by the broker.",
		}),
		OutboxFailed: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "compliance_outbox_failed_total", Help: "Outbox events the broker did not accept; retried.",
		}),
		BrokerConnected: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "compliance_broker_connected", Help: "1 while connected to RabbitMQ.",
		}),
		HTTPRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "compliance_http_requests_total", Help: "HTTP requests, by route and status.",
		}, []string{"method", "route", "status"}),
		HTTPSeconds: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "compliance_http_request_duration_seconds", Help: "HTTP request latency.",
			Buckets: prometheus.DefBuckets,
		}, []string{"method", "route"}),
	}
	reg.MustRegister(m.Screenings, m.ScreeningSeconds, m.ScreeningScore, m.EventsConsumed, m.OutboxPublished,
		m.OutboxFailed, m.BrokerConnected, m.HTTPRequests, m.HTTPSeconds)
	return m
}
