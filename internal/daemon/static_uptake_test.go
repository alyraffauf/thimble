package daemon

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/checks"
	"github.com/alyraffauf/thimble/internal/metrics"
	"github.com/alyraffauf/thimble/internal/reviewformat"
)

func TestRecordStaticAnalysisUptake(t *testing.T) {
	report := checks.Report{Results: []checks.ToolResult{
		{Tool: "ruff", Status: checks.StatusOK, Findings: []checks.Finding{
			{Tool: "ruff", Path: "app/main.py", Line: 4},
			{Tool: "ruff", Path: "app/main.py", Line: 30},
		}},
	}}
	posted := []reviewformat.Finding{
		{File: "./app/main.py", Line: 5},           // cites the line-4 finding
		{File: "app/main.py", Line: 30, Side: "L"}, // base side: not comparable
		{File: "app/other.py", Line: 1},            // the model's own finding
	}

	for _, tc := range []struct {
		name   string
		report checks.Report
		posted []reviewformat.Finding
		want   []string
		absent []string
	}{
		{
			name: "full review", report: report, posted: posted,
			want: []string{
				`thimble_static_analyzer_findings_cited_total{tool="ruff"} 1`,
				`thimble_review_findings_total{overlaps_analyzer="true"} 1`,
				`thimble_review_findings_total{overlaps_analyzer="false"} 1`,
			},
		},
		// Without analysis, or without structured findings, nothing is
		// recorded, so those reviews do not dilute the overlap ratio.
		{name: "no analysis", posted: posted, absent: []string{"thimble_review_findings_total"}},
		{name: "raw review", report: report, absent: []string{"thimble_review_findings_total"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := metrics.New("test")
			d := &Daemon{logger: slog.New(slog.NewTextHandler(io.Discard, nil)), metrics: m}
			d.recordStaticAnalysisUptake(reviewJob{}, tc.report, tc.posted)
			rec := httptest.NewRecorder()
			m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody))
			body := rec.Body.String()
			for _, w := range tc.want {
				if !strings.Contains(body, w+"\n") {
					t.Errorf("metrics missing %q", w)
				}
			}
			for _, a := range tc.absent {
				if strings.Contains(body, a+"{") {
					t.Errorf("metrics unexpectedly contain %s", a)
				}
			}
		})
	}
}
