package observability

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"
)

var (
	// SecretRequestsTotal tracks total fetch attempts per provider and status
	SecretRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dso_secret_requests_total",
			Help: "Total number of secret requests received by the agent",
		},
		[]string{"provider", "status"},
	)

	// SecretFetchLatency tracks the time taken to fetch secrets from backends
	SecretFetchLatency = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "dso_secret_fetch_latency_seconds",
			Help:    "Latency of secret fetches from providers",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"provider"},
	)

	// SecretCacheHitsTotal tracks cache efficiency
	SecretCacheHitsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dso_secret_cache_hits_total",
			Help: "Total number of secret cache hits",
		},
		[]string{"secret"},
	)

	// SecretCacheMissesTotal tracks cache misses
	SecretCacheMissesTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "dso_secret_cache_misses_total",
			Help: "Total number of secret cache misses",
		},
	)

	// BackendFailuresTotal tracks errors per provider
	BackendFailuresTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dso_backend_failures_total",
			Help: "Total number of provider-specific errors",
		},
		[]string{"provider", "error_type"},
	)

	// DaemonReconnectsTotal tracks Docker daemon reconnect attempts
	DaemonReconnectsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dso_daemon_reconnects_total",
			Help: "Total number of Docker daemon reconnect attempts",
		},
		[]string{"status"},
	)

	// RequestTimeoutsTotal tracks request timeouts
	RequestTimeoutsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dso_request_timeouts_total",
			Help: "Total number of request timeouts",
		},
		[]string{"provider"},
	)

	// RotationDurationSeconds tracks secret rotation duration
	RotationDurationSeconds = promauto.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "dso_rotation_duration_seconds",
			Help:    "Duration of secret rotation operations",
			Buckets: []float64{0.1, 0.5, 1, 2, 5, 10},
		},
		[]string{"strategy"},
	)

	// CacheItemsTotal tracks number of items in cache
	CacheItemsTotal = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "dso_cache_items_total",
			Help: "Current number of items in secret cache",
		},
	)

	// EventsProcessedTotal tracks processed events
	EventsProcessedTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dso_events_processed_total",
			Help: "Total number of Docker events processed",
		},
		[]string{"action"},
	)

	// RESTAuthFailuresTotal counts requests rejected by the REST gate. reason is
	// a fixed set: "unauthenticated" (401) or "cross_origin" (403).
	RESTAuthFailuresTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dso_rest_auth_failures_total",
			Help: "REST requests rejected by the authentication or CSRF gate",
		},
		[]string{"reason"},
	)

	// RESTLoginAttemptsTotal counts WebUI login attempts by result:
	// "success", "failure" or "rate_limited". Never labelled by user or address.
	RESTLoginAttemptsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dso_rest_login_attempts_total",
			Help: "WebUI login attempts by result",
		},
		[]string{"result"},
	)

	// RESTSessionsRevokedTotal counts sessions signed out by an operator action.
	RESTSessionsRevokedTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "dso_rest_sessions_revoked_total",
			Help: "WebUI sessions revoked by revoke or revoke-others",
		},
	)

	// RESTManualRotationRequestsTotal counts manual rotation requests by outcome
	// ("success" or "failure"); the secret name is deliberately not a label.
	RESTManualRotationRequestsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "dso_rest_manual_rotation_requests_total",
			Help: "Manual rotation requests received over REST",
		},
		[]string{"status"},
	)

	// RESTWebSocketClients is the number of connected WebSocket event clients.
	RESTWebSocketClients = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "dso_rest_websocket_clients",
			Help: "Currently connected WebSocket event clients",
		},
	)

	// AuditDurableWriteFailuresTotal counts audit events the durable sink failed
	// to persist (they were still emitted to the log stream).
	AuditDurableWriteFailuresTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "dso_audit_durable_write_failures_total",
			Help: "Audit events that could not be persisted to the durable audit file",
		},
	)

	// ReconciliationDurationSeconds tracks reconciliation duration
	ReconciliationDurationSeconds = promauto.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "dso_reconciliation_duration_seconds",
			Help:    "Duration of runtime state reconciliation",
			Buckets: []float64{0.5, 1, 2, 5, 10, 30},
		},
	)
)

// StartMetricsServer starts the Prometheus exporter with security measures.
//
// It serves in a background goroutine and returns immediately with a shutdown
// function. The server is drained when ctx is cancelled (SIGTERM) and/or when the
// returned function is called, so the metrics goroutine does not survive agent
// shutdown.
func StartMetricsServer(ctx context.Context, addr string, logger *zap.Logger) func() {
	mux := http.NewServeMux()

	// Wrap metrics handler with security checks
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		// Only allow GET requests
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Restrict metrics access to localhost only (unless explicitly configured)
		// This prevents metrics from being scraped from external networks by default
		remoteHost := r.RemoteAddr
		if !isLocalhostRequest(remoteHost) {
			// Log potential unauthorized access attempt
			logger.Warn("Metrics access from non-localhost address denied",
				zap.String("remote_addr", remoteHost))
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}

		// Serve metrics
		promhttp.Handler().ServeHTTP(w, r)
	})

	// Health check endpoint (always accessible for container orchestration)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, `{"status":"healthy"}`)
	})

	logger.Info("Starting Prometheus metrics server", zap.String("addr", addr), zap.String("note", "metrics restricted to localhost"))

	server := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,  // prevent slowloris attacks
		WriteTimeout:      10 * time.Second, // prevent clients from holding connections
		IdleTimeout:       30 * time.Second, // close idle connections
	}

	go func() {
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("Metrics server failed", zap.Error(err))
		}
	}()

	// Drain on context cancellation.
	// #nosec G118 -- this goroutine only runs after ctx.Done(), so deriving the
	// shutdown timeout from ctx would give Shutdown() zero grace period. A
	// fresh Background() context is required.
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			logger.Warn("Metrics server shutdown error", zap.Error(err))
		}
	}()

	return func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			logger.Warn("Metrics server shutdown error", zap.Error(err))
		}
	}
}

// isLocalhostRequest checks if request is from localhost (127.0.0.1 or ::1)
func isLocalhostRequest(remoteAddr string) bool {
	// Extract IP from RemoteAddr (format: "IP:PORT")
	if remoteAddr == "" {
		return false
	}

	// Handle IPv6 format [IP]:PORT
	if remoteAddr[0] == '[' {
		idx := strings.LastIndex(remoteAddr, "]:")
		if idx != -1 {
			remoteAddr = remoteAddr[1:idx]
		}
	} else {
		// Handle IPv4 format IP:PORT
		idx := strings.LastIndex(remoteAddr, ":")
		if idx != -1 {
			remoteAddr = remoteAddr[:idx]
		}
	}

	// Check against localhost addresses
	return remoteAddr == "127.0.0.1" || remoteAddr == "localhost" ||
		remoteAddr == "::1" || remoteAddr == "[::1]"
}

var restSessionCount atomic.Pointer[func() int]

// SetRESTActiveSessionsFunc sets the callback the dso_rest_active_sessions
// gauge reads at scrape time. Pass nil to report zero.
func SetRESTActiveSessionsFunc(f func() int) {
	if f == nil {
		restSessionCount.Store(nil)
		return
	}
	restSessionCount.Store(&f)
}

var _ = promauto.NewGaugeFunc(
	prometheus.GaugeOpts{
		Name: "dso_rest_active_sessions",
		Help: "WebUI sessions that are neither idle- nor absolute-expired",
	},
	func() float64 {
		if f := restSessionCount.Load(); f != nil {
			return float64((*f)())
		}
		return 0
	},
)

// AuditHealthSnapshot (H2-E) is a plain, local copy of the durable audit writer's bounded, non-sensitive
// health counters -- defined here rather than importing internal/audit's own status type, because
// internal/audit already imports this package (for AuditDurableWriteFailuresTotal above): importing back
// would cycle. The caller (internal/cli's agent startup) converts from audit.DurableStatus to this struct
// when it calls SetAuditHealthFunc. Every field is a bounded count or a boolean; none is a secret, a path, or
// unbounded-cardinality.
type AuditHealthSnapshot struct {
	Healthy, RecoveryRequired, CriticalEligible bool
	LostEvents, UnknownEvents, RejectedEvents   uint64
	DroppedEvents, TelemetryDropped             uint64
}

var auditHealthFunc atomic.Pointer[func() AuditHealthSnapshot]

// SetAuditHealthFunc sets the callback the dso_audit_* gauges below read at scrape time. Pass nil to report
// the zero snapshot (no writer installed).
func SetAuditHealthFunc(f func() AuditHealthSnapshot) {
	if f == nil {
		auditHealthFunc.Store(nil)
		return
	}
	auditHealthFunc.Store(&f)
}

func auditSnapshot() AuditHealthSnapshot {
	if f := auditHealthFunc.Load(); f != nil {
		return (*f)()
	}
	return AuditHealthSnapshot{}
}

var _ = promauto.NewGaugeFunc(
	prometheus.GaugeOpts{Name: "dso_audit_healthy", Help: "1 if the durable audit writer is Healthy, 0 otherwise (degraded, broken, or no writer installed)"},
	func() float64 { return boolToFloat(auditSnapshot().Healthy) },
)

var _ = promauto.NewGaugeFunc(
	prometheus.GaugeOpts{Name: "dso_audit_recovery_required", Help: "1 if an incident restored from durable state is unresolved"},
	func() float64 { return boolToFloat(auditSnapshot().RecoveryRequired) },
)

var _ = promauto.NewGaugeFunc(
	prometheus.GaugeOpts{Name: "dso_audit_critical_eligible", Help: "1 if the writer is healthy and its active lifecycle is durably published (the H2-D authorization precondition)"},
	func() float64 { return boolToFloat(auditSnapshot().CriticalEligible) },
)

var _ = promauto.NewGaugeFunc(
	prometheus.GaugeOpts{Name: "dso_audit_lost_events", Help: "Mandatory audit events known not to have been recorded, since process start"},
	func() float64 { return float64(auditSnapshot().LostEvents) },
)

var _ = promauto.NewGaugeFunc(
	prometheus.GaugeOpts{Name: "dso_audit_unknown_events", Help: "Mandatory audit events whose recording outcome is unknown, since process start"},
	func() float64 { return float64(auditSnapshot().UnknownEvents) },
)

var _ = promauto.NewGaugeFunc(
	prometheus.GaugeOpts{Name: "dso_audit_rejected_events", Help: "Mandatory audit events refused because the writer was Broken, since process start"},
	func() float64 { return float64(auditSnapshot().RejectedEvents) },
)

var _ = promauto.NewGaugeFunc(
	prometheus.GaugeOpts{Name: "dso_audit_dropped_events", Help: "Best-effort audit events dropped (e.g. queue overflow), since process start"},
	func() float64 { return float64(auditSnapshot().DroppedEvents) },
)

var _ = promauto.NewGaugeFunc(
	prometheus.GaugeOpts{Name: "dso_audit_telemetry_dropped", Help: "Authentication-abuse telemetry events dropped (never a mandatory-event incident), since process start"},
	func() float64 { return float64(auditSnapshot().TelemetryDropped) },
)

// RuntimeSample is one labelled value of a runtime signal. Label values must come from fixed sets.
type RuntimeSample struct {
	Name   string
	Labels []string // label values, in the order of runtimeSignals[Name].labels
	Value  float64
}

// runtimeSignals is the complete set of runtime gauges and counters; a sample naming anything else is ignored.
var runtimeSignals = map[string]struct {
	help    string
	counter bool
	labels  []string
}{
	"dso_audit_verification_age_seconds":     {help: "Seconds since the writer last verified ownership of the ledger"},
	"dso_audit_state":                        {help: "Writer state: 0 healthy, 1 degraded, 2 broken (absent when no writer is installed)"},
	"dso_audit_incident_open":                {help: "1 while the writer carries an incident"},
	"dso_audit_queue_depth":                  {help: "Queued audit events", labels: []string{"queue"}},
	"dso_audit_queue_capacity":               {help: "Audit queue capacity", labels: []string{"queue"}},
	"dso_audit_write_in_progress_seconds":    {help: "Age of the audit append in progress (a growing value is a storage stall); 0 when idle"},
	"dso_audit_active_producers":             {help: "Operations that may still report an audit event"},
	"dso_audit_draining":                     {help: "1 while the writer is sealed or shutting down"},
	"dso_audit_authorization_failures_total": {help: "Refused or failed per-operation authorizations", counter: true},
	"dso_audit_operation_outcomes_total":     {help: "Terminal outcomes of authorized operations", counter: true, labels: []string{"kind", "outcome"}},
	"dso_rotations_reconciliation_required":  {help: "Rotation records that need manual reconciliation"},
	"dso_audit_evidence_files":               {help: "Preserved torn-tail evidence files (counted at agent start)"},
	"dso_audit_evidence_files_limit":         {help: "Maximum number of torn-tail evidence files"},
}

var runtimeFunc atomic.Pointer[func() []RuntimeSample]

// SetRuntimeSamplesFunc sets the callback read at scrape time. It must not block and must not do I/O.
func SetRuntimeSamplesFunc(f func() []RuntimeSample) {
	if f == nil {
		runtimeFunc.Store(nil)
		return
	}
	runtimeFunc.Store(&f)
}

type runtimeCollector struct{}

func runtimeDesc(name string) *prometheus.Desc {
	return prometheus.NewDesc(name, runtimeSignals[name].help, runtimeSignals[name].labels, nil)
}

func (runtimeCollector) Describe(ch chan<- *prometheus.Desc) {
	for name := range runtimeSignals {
		ch <- runtimeDesc(name)
	}
}

func (runtimeCollector) Collect(ch chan<- prometheus.Metric) {
	f := runtimeFunc.Load()
	if f == nil {
		return
	}
	for _, s := range (*f)() {
		sig, ok := runtimeSignals[s.Name]
		if !ok || len(s.Labels) != len(sig.labels) {
			continue
		}
		kind := prometheus.GaugeValue
		if sig.counter {
			kind = prometheus.CounterValue
		}
		ch <- prometheus.MustNewConstMetric(runtimeDesc(s.Name), kind, s.Value, s.Labels...)
	}
}

func init() { prometheus.MustRegister(runtimeCollector{}) }

func boolToFloat(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
