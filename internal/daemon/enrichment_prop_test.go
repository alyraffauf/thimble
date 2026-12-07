package daemon

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/alyraffauf/thimble/internal/spindle"
	"pgregory.net/rapid"
)

func TestExtractIssueCandidatesInvariants(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		defaultRepo := "alice/demo"
		gitHost := "https://tangled.org"
		selfRkey := "999"
		limit := rapid.IntRange(1, 10).Draw(rt, "limit")

		nums := rapid.SliceOfN(rapid.IntRange(1, 500), 1, 15).Draw(rt, "nums")
		var parts []string
		// Add self reference (must always be excluded), code-fenced refs (excluded),
		// mixed-indent code (excluded), URL fragment ref (excluded).
		parts = append(parts,
			"self #"+selfRkey,
			"```go\n// #77777\n```",
			"- ```\n  // #77701\n  ```",
			"see https://example.com/page#88888 for docs",
			"\n \t// #77702\n",
			"[link](https://example.com/other#66666)",
		)
		for _, n := range nums {
			parts = append(parts, fmt.Sprintf("fixes #%d", n))
		}
		// Add an explicit Tangled URL for another repo.
		parts = append(parts, "https://tangled.org/bob/other/issues/4242")
		// Add an explicit URL for a DIFFERENT host (must be ignored).
		parts = append(parts, "https://evil.example.org/bob/other/issues/5555")

		got := extractIssueCandidates(strings.Join(parts, "\n"), defaultRepo, gitHost, selfRkey, limit)
		if len(got) > limit {
			rt.Fatalf("extractIssueCandidates returned %d > limit %d", len(got), limit)
		}
		seen := make(map[string]bool)
		for _, ref := range got {
			if strings.EqualFold(ref.Repo, defaultRepo) && ref.Rkey == selfRkey {
				rt.Fatalf("self rkey %q leaked into extracted refs", selfRkey)
			}
			for _, forbidden := range []string{"77777", "77701", "77702", "88888", "66666", "5555"} {
				if ref.Rkey == forbidden {
					rt.Fatalf("forbidden rkey %q leaked into extracted refs", forbidden)
				}
			}
			key := strings.ToLower(ref.Repo) + ":" + ref.Rkey
			if seen[key] {
				rt.Fatalf("duplicate ref %q returned", key)
			}
			seen[key] = true
		}
	})
}

func TestFormatLogTailUTF8AndBoundInvariants(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		nEvents := rapid.IntRange(1, 20).Draw(rt, "n_events")
		maxBytes := rapid.IntRange(20, 400).Draw(rt, "max_bytes")
		events := make([]spindle.PipelineLogEvent, nEvents)
		for i := 0; i < nEvents; i++ {
			line := fmt.Sprintf("step-%d: %s — ✓", i, rapid.StringMatching(`[a-z0-9 ]{5,40}`).Draw(rt, fmt.Sprintf("line_%d", i)))
			events[i] = spindle.PipelineLogEvent{
				Data: &spindle.PipelineLogData{Content: line},
			}
		}
		res := &spindle.LogCollectionResult{
			Events:    events,
			Truncated: rapid.Bool().Draw(rt, "truncated"),
		}
		out := formatLogTail(res, maxBytes)
		if !utf8.ValidString(out) {
			rt.Fatalf("formatLogTail produced invalid UTF-8: %q", out)
		}
		// Tail line (or part of it) must be preserved at the end when last line fits.
		lastLine := events[nEvents-1].Data.Content
		if len(lastLine) <= maxBytes && !strings.HasSuffix(out, lastLine) {
			rt.Fatalf("expected tail line %q at end of %q", lastLine, out)
		}
	})
}
