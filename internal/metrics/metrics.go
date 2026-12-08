package metrics

import (
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics holds the Prometheus registry and all thimble instrumentation
// collectors. Every recording method is nil-safe so tests and one-shot commands
// can omit metrics wiring without guards.
type Metrics struct {
	registry *prometheus.Registry
	handler  http.Handler

	buildInfo *prometheus.GaugeVec
	up        prometheus.Gauge

	jetstreamConnected prometheus.Gauge
	jetstreamBatches   prometheus.Counter
	jetstreamErrors    *prometheus.CounterVec
	jetstreamEvents    *prometheus.CounterVec
	jetstreamCursor    prometheus.Gauge
	jetstreamLag       prometheus.Gauge

	reviewQueueDepth    prometheus.Gauge
	reviewsInFlight     prometheus.Gauge
	reviewQueueRejected prometheus.Counter

	reviewsTotal          *prometheus.CounterVec
	reviewDuration        *prometheus.HistogramVec
	reviewTurns           *prometheus.HistogramVec
	reviewSessionsResumed *prometheus.CounterVec
	commentsPosted        *prometheus.CounterVec
	llmTokens             *prometheus.CounterVec
	llmRequests           *prometheus.CounterVec
	llmRequestDuration    *prometheus.HistogramVec
	agentToolCalls        *prometheus.CounterVec
	workspacePrepDuration *prometheus.HistogramVec
	workspacePruned       *prometheus.CounterVec
	workspaceBytesReclaim prometheus.Counter
	retentionPrunedRows   *prometheus.CounterVec
	attestationsRetried   prometheus.Counter
	attestationsPending   prometheus.Gauge

	staticAnalyzerDuration  *prometheus.HistogramVec
	staticAnalyzerRuns      *prometheus.CounterVec
	staticAnalyzerFindings  *prometheus.CounterVec
	staticFindingsCited     *prometheus.CounterVec
	reviewFindingsByOverlap *prometheus.CounterVec
}

// New creates an isolated Prometheus registry with Go runtime, process, and
// thimble domain metrics registered.
func New(version string) *Metrics {
	reg := prometheus.NewRegistry()
	reg.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	m := &Metrics{
		registry: reg,
		buildInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "thimble",
			Name:      "build_info",
			Help:      "Build metadata for the running thimble binary.",
		}, []string{"version", "go_version"}),
		up: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "thimble",
			Name:      "up",
			Help:      "Whether the thimble daemon process is alive (always 1 while serving).",
		}),
		jetstreamConnected: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "thimble",
			Name:      "jetstream_connected",
			Help:      "Whether the daemon considers its Jetstream v2 subscription healthy (1 = ready, 0 = disconnected/draining).",
		}),
		jetstreamBatches: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "jetstream_batches_total",
			Help:      "Total Jetstream v2 event batches received.",
		}),
		jetstreamErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "jetstream_errors_total",
			Help:      "Total Jetstream v2 stream errors by severity.",
		}, []string{"kind"}),
		jetstreamEvents: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "jetstream_events_total",
			Help:      "Total Jetstream commit events processed by collection and classification outcome.",
		}, []string{"collection", "outcome"}),
		jetstreamCursor: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "thimble",
			Name:      "jetstream_cursor",
			Help:      "Most recently persisted Jetstream v2 watermark cursor.",
		}),
		jetstreamLag: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "thimble",
			Name:      "jetstream_lag_seconds",
			Help:      "Estimated age in seconds of the newest event in the last Jetstream batch.",
		}),
		reviewQueueDepth: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "thimble",
			Name:      "review_queue_depth",
			Help:      "Number of PR review jobs currently waiting in per-PR queues.",
		}),
		reviewsInFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "thimble",
			Name:      "reviews_in_flight",
			Help:      "Number of PR review jobs currently executing.",
		}),
		reviewQueueRejected: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "review_queue_rejected_total",
			Help:      "Total review jobs deferred for replay because the in-memory queue was full.",
		}),
		reviewsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "reviews_total",
			Help:      "Total PR review jobs finished by trigger and outcome.",
		}, []string{"trigger", "outcome"}),
		reviewDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "thimble",
			Name:      "review_duration_seconds",
			Help:      "End-to-end duration of PR review jobs in seconds.",
			Buckets:   []float64{1, 2.5, 5, 10, 20, 30, 60, 120, 300, 600},
		}, []string{"trigger", "outcome"}),
		reviewTurns: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "thimble",
			Name:      "review_turns",
			Help:      "Number of LLM turns taken per review session.",
			Buckets:   []float64{1, 2, 4, 8, 12, 16, 24, 32, 40, 48, 64},
		}, []string{"provider", "model"}),
		reviewSessionsResumed: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "review_sessions_resumed_total",
			Help:      "Total PR reviews that resumed an existing conversation session.",
		}, []string{"provider", "model"}),
		commentsPosted: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "comments_posted_total",
			Help:      "Total PR comments written to Tangled by action (created, updated, placeholder, placeholder_failed, pause_confirmation).",
		}, []string{"action"}),
		llmTokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "llm_tokens_total",
			Help:      "Total LLM tokens consumed by provider, model, and token type (input, output, cache_read, cache_create).",
		}, []string{"provider", "model", "type"}),
		llmRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "llm_requests_total",
			Help:      "Total LLM completion requests by provider, model, and status (ok, error).",
		}, []string{"provider", "model", "status"}),
		llmRequestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "thimble",
			Name:      "llm_request_duration_seconds",
			Help:      "Latency of individual LLM completion requests in seconds.",
			Buckets:   []float64{0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 60, 120},
		}, []string{"provider", "model"}),
		agentToolCalls: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "agent_tool_calls_total",
			Help:      "Total review agent tool invocations by tool name and status (ok, error).",
		}, []string{"tool", "status"}),
		workspacePrepDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "thimble",
			Name:      "workspace_prepare_duration_seconds",
			Help:      "Duration of git mirror fetch and PR worktree preparation in seconds.",
			Buckets:   []float64{0.1, 0.5, 1, 2.5, 5, 10, 30, 60},
		}, []string{"status"}),
		workspacePruned: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "workspace_pruned_total",
			Help:      "Total stale worktrees and idle bare mirrors evicted during maintenance.",
		}, []string{"kind"}),
		workspaceBytesReclaim: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "workspace_bytes_reclaimed_total",
			Help:      "Total disk bytes reclaimed by workspace pruning.",
		}),
		retentionPrunedRows: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "retention_pruned_rows_total",
			Help:      "Total expired SQLite rows deleted by periodic retention pruning.",
		}, []string{"table"}),
		attestationsRetried: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "attestations_retried_total",
			Help:      "Total pending ATProto write attestations successfully replayed.",
		}),
		attestationsPending: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: "thimble",
			Name:      "attestations_pending",
			Help:      "Number of queued ATProto write attestations remaining after startup replay.",
		}),
		staticAnalyzerDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "thimble",
			Name:      "static_analyzer_duration_seconds",
			Help:      "Duration of one static analyzer run before a review, including the sandbox, in seconds.",
			Buckets:   []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 90},
		}, []string{"tool"}),
		staticAnalyzerRuns: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "static_analyzer_runs_total",
			Help:      "Total static analyzer runs by tool and status (ok, failed, unavailable).",
		}, []string{"tool", "status"}),
		staticAnalyzerFindings: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "static_analyzer_findings_total",
			Help:      "Total static analyzer findings by tool and whether they fell on lines the PR changed (changed, unchanged). Only changed-line findings reach the prompt.",
		}, []string{"tool", "lines"}),
		staticFindingsCited: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "static_analyzer_findings_cited_total",
			Help:      "Total static analyzer findings shown to the agent that a posted review finding overlaps, by tool.",
		}, []string{"tool"}),
		reviewFindingsByOverlap: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "thimble",
			Name:      "review_findings_total",
			Help:      "Total line-anchored findings in posted full reviews, by whether they overlap a static analyzer finding (true, false). Counted only when analysis ran.",
		}, []string{"overlaps_analyzer"}),
	}

	reg.MustRegister(
		m.buildInfo,
		m.up,
		m.jetstreamConnected,
		m.jetstreamBatches,
		m.jetstreamErrors,
		m.jetstreamEvents,
		m.jetstreamCursor,
		m.jetstreamLag,
		m.reviewQueueDepth,
		m.reviewsInFlight,
		m.reviewQueueRejected,
		m.reviewsTotal,
		m.reviewDuration,
		m.reviewTurns,
		m.reviewSessionsResumed,
		m.commentsPosted,
		m.llmTokens,
		m.llmRequests,
		m.llmRequestDuration,
		m.agentToolCalls,
		m.workspacePrepDuration,
		m.workspacePruned,
		m.workspaceBytesReclaim,
		m.retentionPrunedRows,
		m.attestationsRetried,
		m.attestationsPending,
		m.staticAnalyzerDuration,
		m.staticAnalyzerRuns,
		m.staticAnalyzerFindings,
		m.staticFindingsCited,
		m.reviewFindingsByOverlap,
	)

	m.buildInfo.WithLabelValues(labelOr(version, "dev"), runtime.Version()).Set(1)
	m.up.Set(1)

	m.handler = promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
	return m
}

// Registry returns the underlying Prometheus registry for testing or custom
// exposition wiring.
func (m *Metrics) Registry() *prometheus.Registry {
	if m == nil {
		return nil
	}
	return m.registry
}

// Handler returns the HTTP handler serving Prometheus metrics in text or
// OpenMetrics format.
func (m *Metrics) Handler() http.Handler {
	if m == nil {
		return http.NotFoundHandler()
	}
	return m.handler
}

func normLabel(s string) string {
	return labelOr(s, "unknown")
}

// labelOr returns s as a trimmed, valid UTF-8 label value (Prometheus panics
// on invalid UTF-8), or fallback when nothing remains.
func labelOr(s, fallback string) string {
	s = strings.TrimSpace(strings.ToValidUTF8(s, "\uFFFD"))
	if s == "" {
		return fallback
	}
	return s
}

func statusLabel(ok bool) string {
	if ok {
		return "ok"
	}
	return "error"
}

// SetJetstreamConnected sets the Jetstream connection readiness gauge.
func (m *Metrics) SetJetstreamConnected(connected bool) {
	if m == nil {
		return
	}
	if connected {
		m.jetstreamConnected.Set(1)
	} else {
		m.jetstreamConnected.Set(0)
	}
}

// IncJetstreamBatch increments the received Jetstream batch counter.
func (m *Metrics) IncJetstreamBatch() {
	if m == nil {
		return
	}
	m.jetstreamBatches.Inc()
}

// IncJetstreamError increments the Jetstream stream error counter for kind
// ("stream" or "fatal").
func (m *Metrics) IncJetstreamError(kind string) {
	if m == nil {
		return
	}
	m.jetstreamErrors.WithLabelValues(normLabel(kind)).Inc()
}

// IncJetstreamEvent records a classified Jetstream commit event.
func (m *Metrics) IncJetstreamEvent(collection, outcome string) {
	if m == nil {
		return
	}
	m.jetstreamEvents.WithLabelValues(normLabel(collection), normLabel(outcome)).Inc()
}

// SetJetstreamCursor records the most recently persisted Jetstream watermark cursor.
func (m *Metrics) SetJetstreamCursor(cursor uint64) {
	if m == nil {
		return
	}
	m.jetstreamCursor.Set(float64(cursor))
}

// SetJetstreamLag records the estimated age of the newest witnessed event.
func (m *Metrics) SetJetstreamLag(lag time.Duration) {
	if m == nil {
		return
	}
	secs := lag.Seconds()
	if secs < 0 {
		secs = 0
	}
	m.jetstreamLag.Set(secs)
}

// SetReviewQueueDepth records the number of queued review jobs.
func (m *Metrics) SetReviewQueueDepth(depth int) {
	if m == nil {
		return
	}
	if depth < 0 {
		depth = 0
	}
	m.reviewQueueDepth.Set(float64(depth))
}

// IncReviewsInFlight increments the active review worker gauge.
func (m *Metrics) IncReviewsInFlight() {
	if m == nil {
		return
	}
	m.reviewsInFlight.Inc()
}

// DecReviewsInFlight decrements the active review worker gauge.
func (m *Metrics) DecReviewsInFlight() {
	if m == nil {
		return
	}
	m.reviewsInFlight.Dec()
}

// IncReviewQueueRejected increments the counter of jobs deferred due to queue capacity.
func (m *Metrics) IncReviewQueueRejected() {
	if m == nil {
		return
	}
	m.reviewQueueRejected.Inc()
}

// ObserveReview records a completed, skipped, paused, or failed review job.
func (m *Metrics) ObserveReview(trigger, outcome string, duration time.Duration) {
	if m == nil {
		return
	}
	t := normLabel(trigger)
	o := normLabel(outcome)
	m.reviewsTotal.WithLabelValues(t, o).Inc()
	if duration >= 0 {
		m.reviewDuration.WithLabelValues(t, o).Observe(duration.Seconds())
	}
}

// ObserveReviewTurns records the number of LLM turns taken by a review session.
func (m *Metrics) ObserveReviewTurns(provider, model string, turns int) {
	if m == nil || turns <= 0 {
		return
	}
	m.reviewTurns.WithLabelValues(normLabel(provider), normLabel(model)).Observe(float64(turns))
}

// IncReviewSessionResumed records a review that resumed a persisted conversation.
func (m *Metrics) IncReviewSessionResumed(provider, model string) {
	if m == nil {
		return
	}
	m.reviewSessionsResumed.WithLabelValues(normLabel(provider), normLabel(model)).Inc()
}

// IncCommentPosted increments the counter of Tangled comments posted by action
// ("created", "updated", "placeholder", "placeholder_failed", or "pause_confirmation").
func (m *Metrics) IncCommentPosted(action string) {
	if m == nil {
		return
	}
	m.commentsPosted.WithLabelValues(normLabel(action)).Inc()
}

// AddLLMTokens adds input, output, cache read, and cache creation token counts.
func (m *Metrics) AddLLMTokens(provider, model string, input, output, cacheRead, cacheCreate int) {
	if m == nil {
		return
	}
	p := normLabel(provider)
	mod := normLabel(model)
	if input > 0 {
		m.llmTokens.WithLabelValues(p, mod, "input").Add(float64(input))
	}
	if output > 0 {
		m.llmTokens.WithLabelValues(p, mod, "output").Add(float64(output))
	}
	if cacheRead > 0 {
		m.llmTokens.WithLabelValues(p, mod, "cache_read").Add(float64(cacheRead))
	}
	if cacheCreate > 0 {
		m.llmTokens.WithLabelValues(p, mod, "cache_create").Add(float64(cacheCreate))
	}
}

// ObserveLLMRequest records a single LLM completion call's status and latency.
func (m *Metrics) ObserveLLMRequest(provider, model string, duration time.Duration, ok bool) {
	if m == nil {
		return
	}
	p := normLabel(provider)
	mod := normLabel(model)
	m.llmRequests.WithLabelValues(p, mod, statusLabel(ok)).Inc()
	if duration >= 0 {
		m.llmRequestDuration.WithLabelValues(p, mod).Observe(duration.Seconds())
	}
}

// IncToolCall records a single agent tool invocation.
func (m *Metrics) IncToolCall(tool string, ok bool) {
	if m == nil {
		return
	}
	m.agentToolCalls.WithLabelValues(normLabel(tool), statusLabel(ok)).Inc()
}

// ObserveWorkspacePrepare records the duration and status of workspace preparation.
func (m *Metrics) ObserveWorkspacePrepare(duration time.Duration, ok bool) {
	if m == nil {
		return
	}
	if duration >= 0 {
		m.workspacePrepDuration.WithLabelValues(statusLabel(ok)).Observe(duration.Seconds())
	}
}

// RecordWorkspacePrune adds workspace pruning totals and reclaimed bytes.
func (m *Metrics) RecordWorkspacePrune(worktrees, mirrors int, bytesReclaimed int64) {
	if m == nil {
		return
	}
	if worktrees > 0 {
		m.workspacePruned.WithLabelValues("worktree").Add(float64(worktrees))
	}
	if mirrors > 0 {
		m.workspacePruned.WithLabelValues("mirror").Add(float64(mirrors))
	}
	if bytesReclaimed > 0 {
		m.workspaceBytesReclaim.Add(float64(bytesReclaimed))
	}
}

// RecordRetentionPrune adds deleted row counts by SQLite table.
func (m *Metrics) RecordRetentionPrune(events, sessions, conversations, repos, commands int64) {
	if m == nil {
		return
	}
	add := func(table string, n int64) {
		if n > 0 {
			m.retentionPrunedRows.WithLabelValues(table).Add(float64(n))
		}
	}
	add("events", events)
	add("sessions", sessions)
	add("conversations", conversations)
	add("repos", repos)
	add("commands", commands)
}

// RecordAttestations records startup attestation replay counts.
func (m *Metrics) RecordAttestations(retried, pending int) {
	if m == nil {
		return
	}
	if retried > 0 {
		m.attestationsRetried.Add(float64(retried))
	}
	if pending < 0 {
		pending = 0
	}
	m.attestationsPending.Set(float64(pending))
}

// InitStaticAnalyzers creates the static analysis series for every tool and
// status at zero. Analyzer runs are rare, and rate() and increase() miss the
// first increment of a series that appears already at one.
func (m *Metrics) InitStaticAnalyzers(tools, statuses []string) {
	if m == nil {
		return
	}
	for _, tool := range tools {
		tool = normLabel(tool)
		m.staticAnalyzerDuration.WithLabelValues(tool)
		for _, status := range statuses {
			m.staticAnalyzerRuns.WithLabelValues(tool, normLabel(status))
		}
		m.staticAnalyzerFindings.WithLabelValues(tool, "changed")
		m.staticAnalyzerFindings.WithLabelValues(tool, "unchanged")
		m.staticFindingsCited.WithLabelValues(tool)
	}
	m.reviewFindingsByOverlap.WithLabelValues("true")
	m.reviewFindingsByOverlap.WithLabelValues("false")
}

// ObserveStaticAnalyzer records one analyzer run: its duration, status, and
// how many findings fell on changed and unchanged lines.
func (m *Metrics) ObserveStaticAnalyzer(tool, status string, duration time.Duration, changed, unchanged int) {
	if m == nil {
		return
	}
	tool = normLabel(tool)
	if duration >= 0 {
		m.staticAnalyzerDuration.WithLabelValues(tool).Observe(duration.Seconds())
	}
	m.staticAnalyzerRuns.WithLabelValues(tool, normLabel(status)).Inc()
	m.staticAnalyzerFindings.WithLabelValues(tool, "changed").Add(float64(max(changed, 0)))
	m.staticAnalyzerFindings.WithLabelValues(tool, "unchanged").Add(float64(max(unchanged, 0)))
}

// ObserveStaticAnalysisUptake records how a posted review used the analyzer
// findings it was shown: cited counts shown findings per tool that a review
// finding overlaps, and overlapping of total review findings overlap one.
func (m *Metrics) ObserveStaticAnalysisUptake(cited map[string]int, overlapping, total int) {
	if m == nil {
		return
	}
	for tool, n := range cited {
		m.staticFindingsCited.WithLabelValues(normLabel(tool)).Add(float64(max(n, 0)))
	}
	overlapping = min(max(overlapping, 0), max(total, 0))
	m.reviewFindingsByOverlap.WithLabelValues("true").Add(float64(overlapping))
	m.reviewFindingsByOverlap.WithLabelValues("false").Add(float64(max(total, 0) - overlapping))
}
