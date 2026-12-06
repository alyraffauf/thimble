package metrics_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/metrics"
)

func TestMetricsExpositionAndNilSafety(t *testing.T) {
	// Nil receiver must never panic.
	var nilMetrics *metrics.Metrics
	nilMetrics.SetJetstreamConnected(true)
	nilMetrics.AddLLMTokens("anthropic", "claude-sonnet-4-5", 10, 5, 2, 1)
	nilMetrics.ObserveReview("new_pr", "completed", time.Second)
	nilMetrics.RecordWorkspacePrune(1, 2, 1024)
	nilMetrics.RecordRetentionPrune(1, 2, 3, 4, 5)
	nilMetrics.RecordAttestations(1, 2)

	m := metrics.New("0.1.0-test")
	m.SetJetstreamConnected(true)
	m.IncJetstreamBatch()
	m.IncJetstreamEvent("sh.tangled.track.ticket", "queued")
	m.SetJetstreamCursor(424242)
	m.SetJetstreamLag(1500 * time.Millisecond)
	m.SetReviewQueueDepth(3)
	m.IncReviewsInFlight()
	m.ObserveWorkspacePrepare(250*time.Millisecond, true)
	m.ObserveLLMRequest("anthropic", "claude-sonnet-4-5", 2*time.Second, true)
	m.AddLLMTokens("anthropic", "claude-sonnet-4-5", 1200, 350, 800, 100)
	m.IncToolCall("read_file", true)
	m.ObserveReviewTurns("anthropic", "claude-sonnet-4-5", 4)
	m.IncReviewSessionResumed("anthropic", "claude-sonnet-4-5")
	m.IncCommentPosted("created")
	m.ObserveReview("new_pr", "completed", 12*time.Second)
	m.RecordWorkspacePrune(2, 1, 4096)
	m.RecordRetentionPrune(10, 2, 1, 0, 3)
	m.RecordAttestations(1, 0)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	m.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()

	wantSnippets := []string{
		`thimble_up 1`,
		`thimble_build_info{`,
		`version="0.1.0-test"`,
		`thimble_jetstream_connected 1`,
		`thimble_jetstream_batches_total 1`,
		`thimble_jetstream_events_total{collection="sh.tangled.track.ticket",outcome="queued"} 1`,
		`thimble_jetstream_cursor 424242`,
		`thimble_jetstream_lag_seconds 1.5`,
		`thimble_review_queue_depth 3`,
		`thimble_reviews_in_flight 1`,
		`thimble_llm_tokens_total{model="claude-sonnet-4-5",provider="anthropic",type="input"} 1200`,
		`thimble_llm_tokens_total{model="claude-sonnet-4-5",provider="anthropic",type="output"} 350`,
		`thimble_llm_tokens_total{model="claude-sonnet-4-5",provider="anthropic",type="cache_read"} 800`,
		`thimble_llm_tokens_total{model="claude-sonnet-4-5",provider="anthropic",type="cache_create"} 100`,
		`thimble_llm_requests_total{model="claude-sonnet-4-5",provider="anthropic",status="ok"} 1`,
		`thimble_agent_tool_calls_total{status="ok",tool="read_file"} 1`,
		`thimble_review_sessions_resumed_total{model="claude-sonnet-4-5",provider="anthropic"} 1`,
		`thimble_comments_posted_total{action="created"} 1`,
		`thimble_reviews_total{outcome="completed",trigger="new_pr"} 1`,
		`thimble_workspace_pruned_total{kind="worktree"} 2`,
		`thimble_workspace_pruned_total{kind="mirror"} 1`,
		`thimble_workspace_bytes_reclaimed_total 4096`,
		`thimble_retention_pruned_rows_total{table="events"} 10`,
		`thimble_attestations_retried_total 1`,
		`thimble_attestations_pending 0`,
		`go_goroutines`,
	}
	for _, want := range wantSnippets {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q", want)
		}
	}
}
