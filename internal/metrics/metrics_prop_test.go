package metrics

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// --- Independent Prometheus Text Exposition Parser ---
// Parses standard text/plain; version=0.0.4 output from scratch without sharing
// any code with prometheus/client_golang.

type parsedSample struct {
	name   string
	labels map[string]string
	value  float64
}

type parsedExposition struct {
	help    map[string]string
	typ     map[string]string
	samples map[string]parsedSample // canonical key -> sample
}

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

func parsePrometheusText(body string) (*parsedExposition, error) {
	exp := &parsedExposition{
		help:    make(map[string]string),
		typ:     make(map[string]string),
		samples: make(map[string]parsedSample),
	}
	lines := strings.Split(body, "\n")
	for lineNo, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "# HELP ") {
			rest := strings.TrimPrefix(line, "# HELP ")
			name, desc, ok := strings.Cut(rest, " ")
			if !ok {
				return nil, fmt.Errorf("line %d: malformed HELP: %q", lineNo+1, line)
			}
			exp.help[name] = desc
			continue
		}
		if strings.HasPrefix(line, "# TYPE ") {
			rest := strings.TrimPrefix(line, "# TYPE ")
			name, mtype, ok := strings.Cut(rest, " ")
			if !ok {
				return nil, fmt.Errorf("line %d: malformed TYPE: %q", lineNo+1, line)
			}
			exp.typ[name] = mtype
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}

		// Parse sample: metric_name[{k="v",...}] value [timestamp]
		var name string
		labels := make(map[string]string)
		var valPart string

		braceIdx := strings.IndexByte(line, '{')
		spaceIdx := strings.IndexByte(line, ' ')
		if braceIdx != -1 && (spaceIdx == -1 || braceIdx < spaceIdx) {
			name = line[:braceIdx]
			// Scan label list handling backslash-escaped quotes inside label values.
			i := braceIdx + 1
			for i < len(line) && line[i] != '}' {
				for i < len(line) && (line[i] == ' ' || line[i] == ',') {
					i++
				}
				if i < len(line) && line[i] == '}' {
					break
				}
				eq := strings.IndexByte(line[i:], '=')
				if eq == -1 {
					return nil, fmt.Errorf("line %d: missing '=' in labels: %q", lineNo+1, line)
				}
				k := line[i : i+eq]
				i += eq + 1
				if i >= len(line) || line[i] != '"' {
					return nil, fmt.Errorf("line %d: expected '\"' for label %q: %q", lineNo+1, k, line)
				}
				i++ // skip opening quote
				var val strings.Builder
				closed := false
				for i < len(line) {
					ch := line[i]
					i++
					if ch == '\\' {
						if i >= len(line) {
							return nil, fmt.Errorf("line %d: dangling escape in label %q", lineNo+1, k)
						}
						esc := line[i]
						i++
						switch esc {
						case 'n':
							val.WriteByte('\n')
						case '"':
							val.WriteByte('"')
						case '\\':
							val.WriteByte('\\')
						default:
							val.WriteByte('\\')
							val.WriteByte(esc)
						}
						continue
					}
					if ch == '"' {
						closed = true
						break
					}
					val.WriteByte(ch)
				}
				if !closed {
					return nil, fmt.Errorf("line %d: unclosed quote for label %q", lineNo+1, k)
				}
				labels[k] = val.String()
			}
			if i >= len(line) || line[i] != '}' {
				return nil, fmt.Errorf("line %d: missing closing '}': %q", lineNo+1, line)
			}
			valPart = strings.TrimSpace(line[i+1:])
		} else {
			if spaceIdx == -1 {
				return nil, fmt.Errorf("line %d: missing sample value: %q", lineNo+1, line)
			}
			name = line[:spaceIdx]
			valPart = strings.TrimSpace(line[spaceIdx+1:])
		}

		// Strip optional trailing timestamp if present.
		if sp := strings.IndexByte(valPart, ' '); sp != -1 {
			valPart = valPart[:sp]
		}
		v, err := strconv.ParseFloat(valPart, 64)
		if err != nil {
			return nil, fmt.Errorf("line %d: parse float %q: %w", lineNo+1, valPart, err)
		}
		key := canonicalSampleKey(name, labels)
		exp.samples[key] = parsedSample{name: name, labels: labels, value: v}
	}
	return exp, nil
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

func refNormLabel(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "unknown"
	}
	return s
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
	ver := strings.TrimSpace(version)
	if ver == "" {
		ver = "dev"
	}
	return &metricsSM{
		sut:        New(version),
		version:    ver,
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
		for lk, lv := range labels {
			cp[lk] = lv
		}
		sm.histMeta[k] = struct {
			name   string
			labels map[string]string
		}{name: name, labels: cp}
	}
	h.observe(val)
}

func genLabel() *rapid.Generator[string] {
	return rapid.SampledFrom([]string{
		"",
		"   ",
		"\t\n",
		"stream",
		" fatal ",
		"anthropic",
		"claude-sonnet",
		"pull",
		"review\"quoted\\slash\nline",
		"unicode-λ",
	})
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
	turns := rapid.IntRange(-2, 40).Draw(t, "turns")
	sm.sut.ObserveReviewTurns(prov, mod, turns)
	if turns > 0 {
		sm.observeHist("thimble_review_turns",
			map[string]string{"provider": refNormLabel(prov), "model": refNormLabel(mod)},
			[]float64{1, 2, 4, 8, 12, 16, 24, 32}, float64(turns))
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
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Accept", "text/plain; version=0.0.4")
	rec := httptest.NewRecorder()
	sm.sut.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}

	exp, err := parsePrometheusText(rec.Body.String())
	if err != nil {
		t.Fatalf("parsePrometheusText failed: %v\nbody:\n%s", err, rec.Body.String())
	}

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

	for k, v := range sm.counters {
		want[k] = v
	}

	for hk, h := range sm.histograms {
		meta := sm.histMeta[hk]
		for i, bound := range h.buckets {
			bl := make(map[string]string, len(meta.labels)+1)
			for lk, lv := range meta.labels {
				bl[lk] = lv
			}
			bl["le"] = strconv.FormatFloat(bound, 'g', -1, 64)
			want[canonicalSampleKey(meta.name+"_bucket", bl)] = float64(h.counts[i])
		}
		infL := make(map[string]string, len(meta.labels)+1)
		for lk, lv := range meta.labels {
			infL[lk] = lv
		}
		infL["le"] = "+Inf"
		want[canonicalSampleKey(meta.name+"_bucket", infL)] = float64(h.total)
		want[canonicalSampleKey(meta.name+"_sum", meta.labels)] = h.sum
		want[canonicalSampleKey(meta.name+"_count", meta.labels)] = float64(h.total)
	}

	// Extract all rendered thimble_* samples and verify label hygiene & exact equality.
	gotThimble := make(map[string]parsedSample)
	for k, s := range exp.samples {
		if !strings.HasPrefix(s.name, "thimble_") {
			continue
		}
		gotThimble[k] = s
		// Label hygiene: no empty label values and no leading/trailing whitespace.
		for lk, lv := range s.labels {
			if lv == "" {
				t.Fatalf("empty label value for %s label %q", s.name, lk)
			}
			if strings.TrimSpace(lv) != lv {
				t.Fatalf("untrimmed label value %q for %s label %q", lv, s.name, lk)
			}
		}
		// Base metric family must have HELP and TYPE headers.
		fam := s.name
		fam = strings.TrimSuffix(fam, "_bucket")
		fam = strings.TrimSuffix(fam, "_sum")
		fam = strings.TrimSuffix(fam, "_count")
		if _, ok := exp.help[fam]; !ok {
			t.Fatalf("missing # HELP for metric family %q", fam)
		}
		if _, ok := exp.typ[fam]; !ok {
			t.Fatalf("missing # TYPE for metric family %q", fam)
		}
	}

	// Bidirectional exact comparison: every expected sample exists with matching value,
	// and no unexpected thimble_* sample leaked into exposition.
	for k, wantV := range want {
		got, ok := gotThimble[k]
		if !ok {
			t.Fatalf("missing expected sample %s (want %v)", k, wantV)
		}
		if !approxEqual(got.value, wantV) {
			t.Fatalf("sample %s = %v, want %v", k, got.value, wantV)
		}
	}
	for k, got := range gotThimble {
		if _, ok := want[k]; !ok {
			t.Fatalf("unexpected extra thimble sample %s = %v", k, got.value)
		}
	}
}

func TestPropMetrics_StateMachineExpositionOracle(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		version := rapid.SampledFrom([]string{"", "   ", "v0.1.0", " 1.2.3-rc1 ", "dev\"quote\\slash"}).Draw(t, "version")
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
		m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("nil.Handler() status = %d, want 404", rec.Code)
		}

		// Exercise arbitrary sequence of all recording methods on nil receiver.
		steps := rapid.IntRange(5, 25).Draw(t, "steps")
		for i := 0; i < steps; i++ {
			switch rapid.IntRange(0, 19).Draw(t, "op") {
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
			}
		}
	})
}
