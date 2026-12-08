package metrics

import (
	"context"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"pgregory.net/rapid"
)

func canonicalSampleKey(name string, labels map[string]string) string {
	if len(labels) == 0 {
		return name
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(name)
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(strconv.Quote(labels[k]))
	}
	b.WriteByte('}')
	return b.String()
}

// wantFamilyTypes lists every thimble_* metric family with its exposition type.
var wantFamilyTypes = map[string]dto.MetricType{
	"thimble_build_info":                           dto.MetricType_GAUGE,
	"thimble_up":                                   dto.MetricType_GAUGE,
	"thimble_jetstream_connected":                  dto.MetricType_GAUGE,
	"thimble_jetstream_batches_total":              dto.MetricType_COUNTER,
	"thimble_jetstream_errors_total":               dto.MetricType_COUNTER,
	"thimble_jetstream_events_total":               dto.MetricType_COUNTER,
	"thimble_jetstream_cursor":                     dto.MetricType_GAUGE,
	"thimble_jetstream_lag_seconds":                dto.MetricType_GAUGE,
	"thimble_review_queue_depth":                   dto.MetricType_GAUGE,
	"thimble_reviews_in_flight":                    dto.MetricType_GAUGE,
	"thimble_review_queue_rejected_total":          dto.MetricType_COUNTER,
	"thimble_reviews_total":                        dto.MetricType_COUNTER,
	"thimble_review_duration_seconds":              dto.MetricType_HISTOGRAM,
	"thimble_review_turns":                         dto.MetricType_HISTOGRAM,
	"thimble_review_sessions_resumed_total":        dto.MetricType_COUNTER,
	"thimble_comments_posted_total":                dto.MetricType_COUNTER,
	"thimble_llm_tokens_total":                     dto.MetricType_COUNTER,
	"thimble_llm_requests_total":                   dto.MetricType_COUNTER,
	"thimble_llm_request_duration_seconds":         dto.MetricType_HISTOGRAM,
	"thimble_agent_tool_calls_total":               dto.MetricType_COUNTER,
	"thimble_workspace_prepare_duration_seconds":   dto.MetricType_HISTOGRAM,
	"thimble_workspace_pruned_total":               dto.MetricType_COUNTER,
	"thimble_workspace_bytes_reclaimed_total":      dto.MetricType_COUNTER,
	"thimble_retention_pruned_rows_total":          dto.MetricType_COUNTER,
	"thimble_attestations_retried_total":           dto.MetricType_COUNTER,
	"thimble_attestations_pending":                 dto.MetricType_GAUGE,
	"thimble_static_analyzer_duration_seconds":     dto.MetricType_HISTOGRAM,
	"thimble_static_analyzer_runs_total":           dto.MetricType_COUNTER,
	"thimble_static_analyzer_findings_total":       dto.MetricType_COUNTER,
	"thimble_static_analyzer_findings_cited_total": dto.MetricType_COUNTER,
	"thimble_review_findings_total":                dto.MetricType_COUNTER,
}

// scrapeThimbleSamples parses a text exposition with the Prometheus parser and
// flattens every thimble_* family into canonical sample keys, checking family
// types, HELP text, label hygiene, and that no label set repeats in a family.
func scrapeThimbleSamples(t *rapid.T, body string) map[string]float64 {
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(strings.NewReader(body))
	if err != nil {
		t.Fatalf("parse exposition: %v\nbody:\n%s", err, body)
	}

	samples := make(map[string]float64)
	add := func(name string, labels map[string]string, v float64) {
		k := canonicalSampleKey(name, labels)
		if _, dup := samples[k]; dup {
			t.Fatalf("duplicate label set in exposition: %s", k)
		}
		samples[k] = v
	}
	for name, fam := range families {
		if !strings.HasPrefix(name, "thimble_") {
			continue
		}
		wantType, ok := wantFamilyTypes[name]
		if !ok {
			t.Fatalf("unexpected metric family %q", name)
		}
		if fam.GetType() != wantType {
			t.Fatalf("family %q type = %v, want %v", name, fam.GetType(), wantType)
		}
		if fam.GetHelp() == "" {
			t.Fatalf("family %q has no HELP text", name)
		}
		for _, m := range fam.GetMetric() {
			labels := make(map[string]string, len(m.GetLabel()))
			for _, lp := range m.GetLabel() {
				lv := lp.GetValue()
				if lv == "" || strings.TrimSpace(lv) != lv || !utf8.ValidString(lv) {
					t.Fatalf("family %q label %q has unnormalized value %q", name, lp.GetName(), lv)
				}
				labels[lp.GetName()] = lv
			}
			switch wantType {
			case dto.MetricType_COUNTER:
				add(name, labels, m.GetCounter().GetValue())
			case dto.MetricType_GAUGE:
				add(name, labels, m.GetGauge().GetValue())
			case dto.MetricType_HISTOGRAM:
				h := m.GetHistogram()
				for _, bucket := range h.GetBucket() {
					bl := maps.Clone(labels)
					bl["le"] = strconv.FormatFloat(bucket.GetUpperBound(), 'g', -1, 64)
					add(name+"_bucket", bl, float64(bucket.GetCumulativeCount()))
				}
				add(name+"_sum", labels, h.GetSampleSum())
				add(name+"_count", labels, float64(h.GetSampleCount()))
			case dto.MetricType_SUMMARY, dto.MetricType_UNTYPED, dto.MetricType_GAUGE_HISTOGRAM:
				t.Fatalf("unsupported metric type %v for family %q", wantType, name)
			}
		}
	}
	return samples
}

// --- Independent Reference Model ---

type refHistogram struct {
	buckets []float64
	counts  []uint64 // cumulative count per bucket
	total   uint64
	sum     float64
}

func newRefHistogram(buckets []float64) *refHistogram {
	cp := append([]float64(nil), buckets...)
	return &refHistogram{
		buckets: cp,
		counts:  make([]uint64, len(cp)),
	}
}

func (h *refHistogram) observe(v float64) {
	h.total++
	h.sum += v
	for i, b := range h.buckets {
		if v <= b {
			h.counts[i]++
		}
	}
}

// labelCases pairs raw label inputs with their expected exposed values,
// including invalid UTF-8 (each maximal invalid run becomes one U+FFFD).
var labelCases = map[string]string{
	"":                            "unknown",
	"   ":                         "unknown",
	"\t\n":                        "unknown",
	"stream":                      "stream",
	" fatal ":                     "fatal",
	"anthropic":                   "anthropic",
	"claude-sonnet":               "claude-sonnet",
	"pull":                        "pull",
	"review\"quoted\\slash\nline": "review\"quoted\\slash\nline",
	"unicode-λ":                   "unicode-λ",
	"bad-\xff-byte":               "bad-\uFFFD-byte",
	" \xc3\x28 ":                  "\uFFFD(",
	"\xff\xfe\xfd":                "\uFFFD",
	"model\xe2\x82":               "model\uFFFD",
}

// versionCases pairs raw build versions with their expected build_info label.
var versionCases = map[string]string{
	"":                  "dev",
	"   ":               "dev",
	"v0.1.0":            "v0.1.0",
	" 1.2.3-rc1 ":       "1.2.3-rc1",
	"dev\"quote\\slash": "dev\"quote\\slash",
	"v1\xff":            "v1\uFFFD",
}

func refNormLabel(s string) string {
	want, ok := labelCases[s]
	if !ok {
		panic(fmt.Sprintf("label %q has no expected value in labelCases", s))
	}
	return want
}

func refStatus(ok bool) string {
	if ok {
		return "ok"
	}
	return "error"
}

type metricsSM struct {
	sut     *Metrics
	version string

	// Exact modeled scalar metrics.
	jetstreamConnected  float64
	jetstreamBatches    float64
	jetstreamCursor     float64
	jetstreamLag        float64
	reviewQueueDepth    float64
	reviewsInFlight     float64
	reviewQueueRejected float64
	workspaceBytes      float64
	attestationsRetried float64
	attestationsPending float64

	// Exact modeled labelled counters: canonicalSampleKey -> float64.
	counters map[string]float64

	// Exact modeled histograms: canonicalSampleKey(baseName, labels) -> *refHistogram.
	histograms map[string]*refHistogram
	histMeta   map[string]struct {
		name   string
		labels map[string]string
	}
}

func newMetricsSM(version string) *metricsSM {
	return &metricsSM{
		sut:        New(version),
		version:    versionCases[version],
		counters:   make(map[string]float64),
		histograms: make(map[string]*refHistogram),
		histMeta: make(map[string]struct {
			name   string
			labels map[string]string
		}),
	}
}

func (sm *metricsSM) addCounter(name string, labels map[string]string, delta float64) {
	k := canonicalSampleKey(name, labels)
	sm.counters[k] += delta
}

func (sm *metricsSM) observeHist(name string, labels map[string]string, buckets []float64, val float64) {
	k := canonicalSampleKey(name, labels)
	h, ok := sm.histograms[k]
	if !ok {
		h = newRefHistogram(buckets)
		sm.histograms[k] = h
		cp := make(map[string]string, len(labels))
		maps.Copy(cp, labels)
		sm.histMeta[k] = struct {
			name   string
			labels map[string]string
		}{name: name, labels: cp}
	}
	h.observe(val)
}

func genLabel() *rapid.Generator[string] {
	return rapid.SampledFrom(slices.Sorted(maps.Keys(labelCases)))
}

func genDuration() *rapid.Generator[time.Duration] {
	return rapid.OneOf(
		rapid.Just(-5*time.Second),
		rapid.Just(-1*time.Millisecond),
		rapid.Just(time.Duration(0)),
		rapid.Map(rapid.IntRange(1, 700000), func(ms int) time.Duration {
			return time.Duration(ms) * time.Millisecond
		}),
	)
}

func (sm *metricsSM) SetJetstreamConnected(t *rapid.T) {
	c := rapid.Bool().Draw(t, "connected")
	sm.sut.SetJetstreamConnected(c)
	if c {
		sm.jetstreamConnected = 1
	} else {
		sm.jetstreamConnected = 0
	}
}

func (sm *metricsSM) IncJetstreamBatch(t *rapid.T) {
	sm.sut.IncJetstreamBatch()
	sm.jetstreamBatches++
}

func (sm *metricsSM) IncJetstreamError(t *rapid.T) {
	kind := genLabel().Draw(t, "kind")
	sm.sut.IncJetstreamError(kind)
	sm.addCounter("thimble_jetstream_errors_total", map[string]string{"kind": refNormLabel(kind)}, 1)
}

func (sm *metricsSM) IncJetstreamEvent(t *rapid.T) {
	col := genLabel().Draw(t, "collection")
	out := genLabel().Draw(t, "outcome")
	sm.sut.IncJetstreamEvent(col, out)
	sm.addCounter("thimble_jetstream_events_total", map[string]string{
		"collection": refNormLabel(col),
		"outcome":    refNormLabel(out),
	}, 1)
}

func (sm *metricsSM) SetJetstreamCursor(t *rapid.T) {
	cur := rapid.Uint64Range(0, 1<<50).Draw(t, "cursor")
	sm.sut.SetJetstreamCursor(cur)
	sm.jetstreamCursor = float64(cur)
}

func (sm *metricsSM) SetJetstreamLag(t *rapid.T) {
	lag := genDuration().Draw(t, "lag")
	sm.sut.SetJetstreamLag(lag)
	secs := lag.Seconds()
	if secs < 0 {
		secs = 0
	}
	sm.jetstreamLag = secs
}

func (sm *metricsSM) SetReviewQueueDepth(t *rapid.T) {
	d := rapid.IntRange(-5, 50).Draw(t, "depth")
	sm.sut.SetReviewQueueDepth(d)
	if d < 0 {
		d = 0
	}
	sm.reviewQueueDepth = float64(d)
}

func (sm *metricsSM) IncDecReviewsInFlight(t *rapid.T) {
	if rapid.Bool().Draw(t, "inc") {
		sm.sut.IncReviewsInFlight()
		sm.reviewsInFlight++
	} else {
		sm.sut.DecReviewsInFlight()
		sm.reviewsInFlight--
	}
}

func (sm *metricsSM) IncReviewQueueRejected(t *rapid.T) {
	sm.sut.IncReviewQueueRejected()
	sm.reviewQueueRejected++
}

func (sm *metricsSM) ObserveReview(t *rapid.T) {
	trig := genLabel().Draw(t, "trigger")
	out := genLabel().Draw(t, "outcome")
	dur := genDuration().Draw(t, "dur")
	sm.sut.ObserveReview(trig, out, dur)

	labels := map[string]string{"trigger": refNormLabel(trig), "outcome": refNormLabel(out)}
	sm.addCounter("thimble_reviews_total", labels, 1)
	if dur >= 0 {
		sm.observeHist("thimble_review_duration_seconds", labels,
			[]float64{1, 2.5, 5, 10, 20, 30, 60, 120, 300, 600}, dur.Seconds())
	}
}

func (sm *metricsSM) ObserveReviewTurns(t *rapid.T) {
	prov := genLabel().Draw(t, "provider")
	mod := genLabel().Draw(t, "model")
	turns := rapid.IntRange(-2, 70).Draw(t, "turns")
	sm.sut.ObserveReviewTurns(prov, mod, turns)
	if turns > 0 {
		sm.observeHist("thimble_review_turns",
			map[string]string{"provider": refNormLabel(prov), "model": refNormLabel(mod)},
			[]float64{1, 2, 4, 8, 12, 16, 24, 32, 40, 48, 64}, float64(turns))
	}
}

func (sm *metricsSM) IncReviewSessionResumed(t *rapid.T) {
	prov := genLabel().Draw(t, "provider")
	mod := genLabel().Draw(t, "model")
	sm.sut.IncReviewSessionResumed(prov, mod)
	sm.addCounter("thimble_review_sessions_resumed_total",
		map[string]string{"provider": refNormLabel(prov), "model": refNormLabel(mod)}, 1)
}

func (sm *metricsSM) IncCommentPosted(t *rapid.T) {
	action := genLabel().Draw(t, "action")
	sm.sut.IncCommentPosted(action)
	sm.addCounter("thimble_comments_posted_total", map[string]string{"action": refNormLabel(action)}, 1)
}

func (sm *metricsSM) AddLLMTokens(t *rapid.T) {
	prov := genLabel().Draw(t, "provider")
	mod := genLabel().Draw(t, "model")
	in := rapid.IntRange(-5, 1000).Draw(t, "in")
	out := rapid.IntRange(-5, 1000).Draw(t, "out")
	cr := rapid.IntRange(-5, 1000).Draw(t, "cr")
	cc := rapid.IntRange(-5, 1000).Draw(t, "cc")
	sm.sut.AddLLMTokens(prov, mod, in, out, cr, cc)

	p, m := refNormLabel(prov), refNormLabel(mod)
	for _, entry := range []struct {
		typ string
		n   int
	}{
		{"input", in},
		{"output", out},
		{"cache_read", cr},
		{"cache_create", cc},
	} {
		if entry.n > 0 {
			sm.addCounter("thimble_llm_tokens_total",
				map[string]string{"provider": p, "model": m, "type": entry.typ}, float64(entry.n))
		}
	}
}

func (sm *metricsSM) ObserveLLMRequest(t *rapid.T) {
	prov := genLabel().Draw(t, "provider")
	mod := genLabel().Draw(t, "model")
	dur := genDuration().Draw(t, "dur")
	ok := rapid.Bool().Draw(t, "ok")
	sm.sut.ObserveLLMRequest(prov, mod, dur, ok)

	p, m := refNormLabel(prov), refNormLabel(mod)
	sm.addCounter("thimble_llm_requests_total",
		map[string]string{"provider": p, "model": m, "status": refStatus(ok)}, 1)
	if dur >= 0 {
		sm.observeHist("thimble_llm_request_duration_seconds",
			map[string]string{"provider": p, "model": m},
			[]float64{0.25, 0.5, 1, 2.5, 5, 10, 20, 30, 60, 120}, dur.Seconds())
	}
}

func (sm *metricsSM) IncToolCall(t *rapid.T) {
	tool := genLabel().Draw(t, "tool")
	ok := rapid.Bool().Draw(t, "ok")
	sm.sut.IncToolCall(tool, ok)
	sm.addCounter("thimble_agent_tool_calls_total",
		map[string]string{"tool": refNormLabel(tool), "status": refStatus(ok)}, 1)
}

func (sm *metricsSM) ObserveWorkspacePrepare(t *rapid.T) {
	dur := genDuration().Draw(t, "dur")
	ok := rapid.Bool().Draw(t, "ok")
	sm.sut.ObserveWorkspacePrepare(dur, ok)
	if dur >= 0 {
		sm.observeHist("thimble_workspace_prepare_duration_seconds",
			map[string]string{"status": refStatus(ok)},
			[]float64{0.1, 0.5, 1, 2.5, 5, 10, 30, 60}, dur.Seconds())
	}
}

func (sm *metricsSM) RecordWorkspacePrune(t *rapid.T) {
	wt := rapid.IntRange(-2, 10).Draw(t, "worktrees")
	mr := rapid.IntRange(-2, 10).Draw(t, "mirrors")
	bytes := rapid.Int64Range(-10, 10000).Draw(t, "bytes")
	sm.sut.RecordWorkspacePrune(wt, mr, bytes)
	if wt > 0 {
		sm.addCounter("thimble_workspace_pruned_total", map[string]string{"kind": "worktree"}, float64(wt))
	}
	if mr > 0 {
		sm.addCounter("thimble_workspace_pruned_total", map[string]string{"kind": "mirror"}, float64(mr))
	}
	if bytes > 0 {
		sm.workspaceBytes += float64(bytes)
	}
}

func (sm *metricsSM) RecordRetentionPrune(t *rapid.T) {
	ev := rapid.Int64Range(-2, 20).Draw(t, "events")
	se := rapid.Int64Range(-2, 20).Draw(t, "sessions")
	co := rapid.Int64Range(-2, 20).Draw(t, "conversations")
	re := rapid.Int64Range(-2, 20).Draw(t, "repos")
	cm := rapid.Int64Range(-2, 20).Draw(t, "commands")
	sm.sut.RecordRetentionPrune(ev, se, co, re, cm)

	for _, e := range []struct {
		tbl string
		n   int64
	}{
		{"events", ev},
		{"sessions", se},
		{"conversations", co},
		{"repos", re},
		{"commands", cm},
	} {
		if e.n > 0 {
			sm.addCounter("thimble_retention_pruned_rows_total", map[string]string{"table": e.tbl}, float64(e.n))
		}
	}
}

func (sm *metricsSM) RecordAttestations(t *rapid.T) {
	retried := rapid.IntRange(-2, 10).Draw(t, "retried")
	pending := rapid.IntRange(-2, 10).Draw(t, "pending")
	sm.sut.RecordAttestations(retried, pending)
	if retried > 0 {
		sm.attestationsRetried += float64(retried)
	}
	if pending < 0 {
		pending = 0
	}
	sm.attestationsPending = float64(pending)
}

func (sm *metricsSM) ObserveStaticAnalyzer(t *rapid.T) {
	tool := genLabel().Draw(t, "tool")
	status := genLabel().Draw(t, "status")
	dur := genDuration().Draw(t, "dur")
	changed := rapid.IntRange(-2, 60).Draw(t, "changed")
	unchanged := rapid.IntRange(-2, 60).Draw(t, "unchanged")
	sm.sut.ObserveStaticAnalyzer(tool, status, dur, changed, unchanged)

	tl := refNormLabel(tool)
	if dur >= 0 {
		sm.observeHist("thimble_static_analyzer_duration_seconds", map[string]string{"tool": tl},
			[]float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 90}, dur.Seconds())
	}
	sm.addCounter("thimble_static_analyzer_runs_total", map[string]string{"tool": tl, "status": refNormLabel(status)}, 1)
	sm.addCounter("thimble_static_analyzer_findings_total", map[string]string{"tool": tl, "lines": "changed"}, float64(max(changed, 0)))
	sm.addCounter("thimble_static_analyzer_findings_total", map[string]string{"tool": tl, "lines": "unchanged"}, float64(max(unchanged, 0)))
}

func (sm *metricsSM) ObserveStaticAnalysisUptake(t *rapid.T) {
	cited := map[string]int{}
	for _, tool := range rapid.SliceOfDistinct(genLabel(), func(s string) string { return s }).Draw(t, "tools") {
		cited[tool] = rapid.IntRange(-1, 5).Draw(t, "cited")
	}
	overlapping := rapid.IntRange(-2, 12).Draw(t, "overlapping")
	total := rapid.IntRange(-2, 12).Draw(t, "total")
	sm.sut.ObserveStaticAnalysisUptake(cited, overlapping, total)

	for tool, n := range cited {
		sm.addCounter("thimble_static_analyzer_findings_cited_total", map[string]string{"tool": refNormLabel(tool)}, float64(max(n, 0)))
	}
	// Overlapping review findings can never exceed the total, and neither
	// count goes negative.
	total = max(total, 0)
	overlapping = min(max(overlapping, 0), total)
	sm.addCounter("thimble_review_findings_total", map[string]string{"overlaps_analyzer": "true"}, float64(overlapping))
	sm.addCounter("thimble_review_findings_total", map[string]string{"overlaps_analyzer": "false"}, float64(total-overlapping))
}

func (sm *metricsSM) InitStaticAnalyzers(t *rapid.T) {
	tools := rapid.SliceOf(genLabel()).Draw(t, "tools")
	statuses := rapid.SliceOf(genLabel()).Draw(t, "statuses")
	sm.sut.InitStaticAnalyzers(tools, statuses)
	for _, tool := range tools {
		tl := refNormLabel(tool)
		sm.observeHistZero("thimble_static_analyzer_duration_seconds", map[string]string{"tool": tl},
			[]float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 90})
		for _, status := range statuses {
			sm.addCounter("thimble_static_analyzer_runs_total", map[string]string{"tool": tl, "status": refNormLabel(status)}, 0)
		}
		sm.addCounter("thimble_static_analyzer_findings_total", map[string]string{"tool": tl, "lines": "changed"}, 0)
		sm.addCounter("thimble_static_analyzer_findings_total", map[string]string{"tool": tl, "lines": "unchanged"}, 0)
		sm.addCounter("thimble_static_analyzer_findings_cited_total", map[string]string{"tool": tl}, 0)
	}
	sm.addCounter("thimble_review_findings_total", map[string]string{"overlaps_analyzer": "true"}, 0)
	sm.addCounter("thimble_review_findings_total", map[string]string{"overlaps_analyzer": "false"}, 0)
}

// observeHistZero registers a histogram series with no observations, as
// WithLabelValues does.
func (sm *metricsSM) observeHistZero(name string, labels map[string]string, buckets []float64) {
	k := canonicalSampleKey(name, labels)
	if _, ok := sm.histograms[k]; ok {
		return
	}
	sm.histograms[k] = newRefHistogram(buckets)
	sm.histMeta[k] = struct {
		name   string
		labels map[string]string
	}{name: name, labels: maps.Clone(labels)}
}

func (sm *metricsSM) ScrapeAndVerify(t *rapid.T) {
	sm.verifyExposition(t)
}

func (sm *metricsSM) Check(t *rapid.T) {
	// Keep rapid state machine fast by verifying exposition inside ScrapeAndVerify
	// and at the end of the trace; still verify registry/handler non-nil each step.
	if sm.sut.Registry() == nil || sm.sut.Handler() == nil {
		t.Fatalf("Registry() or Handler() became nil")
	}
}

func approxEqual(a, b float64) bool {
	if a == b {
		return true
	}
	diff := math.Abs(a - b)
	scale := math.Max(1.0, math.Max(math.Abs(a), math.Abs(b)))
	return diff <= 1e-9*scale
}

func (sm *metricsSM) verifyExposition(t *rapid.T) {
	req := httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/metrics", http.NoBody)
	req.Header.Set("Accept", "text/plain; version=0.0.4")
	rec := httptest.NewRecorder()
	sm.sut.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}

	gotThimble := scrapeThimbleSamples(t, rec.Body.String())

	// Build exact expected map of ALL thimble_* samples.
	want := make(map[string]float64)
	want[canonicalSampleKey("thimble_build_info", map[string]string{
		"version":    sm.version,
		"go_version": runtime.Version(),
	})] = 1
	want["thimble_up"] = 1
	want["thimble_jetstream_connected"] = sm.jetstreamConnected
	want["thimble_jetstream_batches_total"] = sm.jetstreamBatches
	want["thimble_jetstream_cursor"] = sm.jetstreamCursor
	want["thimble_jetstream_lag_seconds"] = sm.jetstreamLag
	want["thimble_review_queue_depth"] = sm.reviewQueueDepth
	want["thimble_reviews_in_flight"] = sm.reviewsInFlight
	want["thimble_review_queue_rejected_total"] = sm.reviewQueueRejected
	want["thimble_workspace_bytes_reclaimed_total"] = sm.workspaceBytes
	want["thimble_attestations_retried_total"] = sm.attestationsRetried
	want["thimble_attestations_pending"] = sm.attestationsPending

	maps.Copy(want, sm.counters)

	for hk, h := range sm.histograms {
		meta := sm.histMeta[hk]
		for i, bound := range h.buckets {
			bl := make(map[string]string, len(meta.labels)+1)
			maps.Copy(bl, meta.labels)
			bl["le"] = strconv.FormatFloat(bound, 'g', -1, 64)
			want[canonicalSampleKey(meta.name+"_bucket", bl)] = float64(h.counts[i])
		}
		infL := make(map[string]string, len(meta.labels)+1)
		maps.Copy(infL, meta.labels)
		infL["le"] = "+Inf"
		want[canonicalSampleKey(meta.name+"_bucket", infL)] = float64(h.total)
		want[canonicalSampleKey(meta.name+"_sum", meta.labels)] = h.sum
		want[canonicalSampleKey(meta.name+"_count", meta.labels)] = float64(h.total)
	}

	// Bidirectional exact comparison: every expected sample exists with matching value,
	// and no unexpected thimble_* sample leaked into exposition.
	for k, wantV := range want {
		got, ok := gotThimble[k]
		if !ok {
			t.Fatalf("missing expected sample %s (want %v)", k, wantV)
		}
		if !approxEqual(got, wantV) {
			t.Fatalf("sample %s = %v, want %v", k, got, wantV)
		}
	}
	for k, got := range gotThimble {
		if _, ok := want[k]; !ok {
			t.Fatalf("unexpected extra thimble sample %s = %v", k, got)
		}
	}
}

func TestPropMetrics_StateMachineExpositionOracle(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		version := rapid.SampledFrom(slices.Sorted(maps.Keys(versionCases))).Draw(t, "version")
		sm := newMetricsSM(version)
		t.Repeat(rapid.StateMachineActions(sm))
		// Always verify full Prometheus HTTP exposition at the end of every trace.
		sm.verifyExposition(t)
	})
}

func TestPropMetrics_NilReceiverSafe(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var m *Metrics
		if m.Registry() != nil {
			t.Fatalf("nil.Registry() != nil")
		}
		rec := httptest.NewRecorder()
		m.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), http.MethodGet, "/metrics", http.NoBody))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("nil.Handler() status = %d, want 404", rec.Code)
		}

		// Exercise arbitrary sequence of all recording methods on nil receiver.
		steps := rapid.IntRange(5, 25).Draw(t, "steps")
		for range steps {
			switch rapid.IntRange(0, 22).Draw(t, "op") {
			case 0:
				m.SetJetstreamConnected(rapid.Bool().Draw(t, "b"))
			case 1:
				m.IncJetstreamBatch()
			case 2:
				m.IncJetstreamError(genLabel().Draw(t, "s"))
			case 3:
				m.IncJetstreamEvent(genLabel().Draw(t, "a"), genLabel().Draw(t, "b"))
			case 4:
				m.SetJetstreamCursor(rapid.Uint64().Draw(t, "u"))
			case 5:
				m.SetJetstreamLag(genDuration().Draw(t, "d"))
			case 6:
				m.SetReviewQueueDepth(rapid.Int().Draw(t, "i"))
			case 7:
				m.IncReviewsInFlight()
			case 8:
				m.DecReviewsInFlight()
			case 9:
				m.IncReviewQueueRejected()
			case 10:
				m.ObserveReview(genLabel().Draw(t, "a"), genLabel().Draw(t, "b"), genDuration().Draw(t, "d"))
			case 11:
				m.ObserveReviewTurns(genLabel().Draw(t, "a"), genLabel().Draw(t, "b"), rapid.Int().Draw(t, "i"))
			case 12:
				m.IncReviewSessionResumed(genLabel().Draw(t, "a"), genLabel().Draw(t, "b"))
			case 13:
				m.IncCommentPosted(genLabel().Draw(t, "a"))
			case 14:
				m.AddLLMTokens(genLabel().Draw(t, "a"), genLabel().Draw(t, "b"), rapid.Int().Draw(t, "i1"), rapid.Int().Draw(t, "i2"), rapid.Int().Draw(t, "i3"), rapid.Int().Draw(t, "i4"))
			case 15:
				m.ObserveLLMRequest(genLabel().Draw(t, "a"), genLabel().Draw(t, "b"), genDuration().Draw(t, "d"), rapid.Bool().Draw(t, "ok"))
			case 16:
				m.IncToolCall(genLabel().Draw(t, "a"), rapid.Bool().Draw(t, "ok"))
			case 17:
				m.ObserveWorkspacePrepare(genDuration().Draw(t, "d"), rapid.Bool().Draw(t, "ok"))
			case 18:
				m.RecordWorkspacePrune(rapid.Int().Draw(t, "w"), rapid.Int().Draw(t, "m"), rapid.Int64().Draw(t, "b"))
			case 19:
				m.RecordRetentionPrune(rapid.Int64().Draw(t, "a"), rapid.Int64().Draw(t, "b"), rapid.Int64().Draw(t, "c"), rapid.Int64().Draw(t, "d"), rapid.Int64().Draw(t, "e"))
				m.RecordAttestations(rapid.Int().Draw(t, "r"), rapid.Int().Draw(t, "p"))
			case 20:
				m.ObserveStaticAnalyzer(genLabel().Draw(t, "a"), genLabel().Draw(t, "b"), genDuration().Draw(t, "d"), rapid.Int().Draw(t, "c"), rapid.Int().Draw(t, "u"))
			case 21:
				m.ObserveStaticAnalysisUptake(map[string]int{genLabel().Draw(t, "a"): rapid.Int().Draw(t, "n")}, rapid.Int().Draw(t, "o"), rapid.Int().Draw(t, "t"))
			case 22:
				m.InitStaticAnalyzers([]string{genLabel().Draw(t, "a")}, []string{genLabel().Draw(t, "b")})
			}
		}
	})
}
