// Package metrics provides Prometheus metrics collection for the proxy server.
package metrics

import (
	"context"
	"net"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/yigitkonur/proxy-http-forward/pkg/config"
)

// Metrics holds all Prometheus metrics for the proxy.
type Metrics struct {
	registry          *prometheus.Registry
	RequestsTotal     *prometheus.CounterVec
	RequestDuration   *prometheus.HistogramVec
	ActiveConnections prometheus.Gauge
	BytesSent         *prometheus.CounterVec
	BytesReceived     *prometheus.CounterVec
	ErrorsTotal       *prometheus.CounterVec
	TunnelConnections prometheus.Gauge
}

// New creates and registers all metrics.
func New() *Metrics {
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	factory := promauto.With(registry)
	return &Metrics{
		registry: registry,
		RequestsTotal: factory.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "proxy",
				Name:      "requests_total",
				Help:      "Total number of HTTP requests processed",
			},
			[]string{"method", "status", "type"},
		),
		RequestDuration: factory.NewHistogramVec(
			prometheus.HistogramOpts{
				Namespace: "proxy",
				Name:      "request_duration_seconds",
				Help:      "Duration of HTTP request handling in seconds",
				Buckets:   prometheus.ExponentialBuckets(0.001, 2, 15),
			},
			[]string{"method", "type"},
		),
		ActiveConnections: factory.NewGauge(
			prometheus.GaugeOpts{
				Namespace: "proxy",
				Name:      "active_connections",
				Help:      "Number of active client connections",
			},
		),
		BytesSent: factory.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "proxy",
				Name:      "bytes_sent_total",
				Help:      "Total bytes sent to clients",
			},
			[]string{"type"},
		),
		BytesReceived: factory.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "proxy",
				Name:      "bytes_received_total",
				Help:      "Total bytes received from clients",
			},
			[]string{"type"},
		),
		ErrorsTotal: factory.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "proxy",
				Name:      "errors_total",
				Help:      "Total number of errors",
			},
			[]string{"type", "reason"},
		),
		TunnelConnections: factory.NewGauge(
			prometheus.GaugeOpts{
				Namespace: "proxy",
				Name:      "tunnel_connections",
				Help:      "Number of active CONNECT tunnel connections",
			},
		),
	}
}

// RecordRequest records a completed request.
func (m *Metrics) RecordRequest(method, status, reqType string, duration float64) {
	switch method {
	case "GET", "POST", "HEAD", "OPTIONS", "PUT", "DELETE", "PATCH", "CONNECT", "TRACE":
	default:
		method = "OTHER"
	}
	m.RequestsTotal.WithLabelValues(method, status, reqType).Inc()
	m.RequestDuration.WithLabelValues(method, reqType).Observe(duration)
}

// RecordError records an error.
func (m *Metrics) RecordError(errType, reason string) {
	m.ErrorsTotal.WithLabelValues(errType, reason).Inc()
}

// IncrementConnections increments active connections counter.
func (m *Metrics) IncrementConnections() {
	m.ActiveConnections.Inc()
}

// DecrementConnections decrements active connections counter.
func (m *Metrics) DecrementConnections() {
	m.ActiveConnections.Dec()
}

// IncrementTunnels increments tunnel connections counter.
func (m *Metrics) IncrementTunnels() {
	m.TunnelConnections.Inc()
}

// DecrementTunnels decrements tunnel connections counter.
func (m *Metrics) DecrementTunnels() {
	m.TunnelConnections.Dec()
}

// Server starts the metrics HTTP server.
type Server struct {
	server *http.Server
}

// NewServer creates a new metrics server.
func NewServer(cfg config.MetricsConfig) *Server {
	return New().Server(cfg)
}

// Server exposes only this instance's registry.
func (m *Metrics) Server(cfg config.MetricsConfig) *Server {
	path := cfg.Path
	if path == "" {
		path = config.DefaultMetricsPath
	}
	handler := promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
	return &Server{server: &http.Server{
		Addr:              cfg.Address,
		ReadHeaderTimeout: 5 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       time.Minute,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != path {
				http.NotFound(w, r)
				return
			}
			handler.ServeHTTP(w, r)
		}),
	}}
}

func (s *Server) Start() error                { return s.server.ListenAndServe() }
func (s *Server) Serve(ln net.Listener) error { return s.server.Serve(ln) }
func (s *Server) Shutdown() error             { return s.server.Close() }
func (s *Server) ShutdownWithContext(ctx context.Context) error {
	if err := s.server.Shutdown(ctx); err != nil {
		s.server.Close()
		return err
	}
	return nil
}
