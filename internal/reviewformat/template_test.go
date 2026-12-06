package reviewformat_test

import (
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/reviewformat"
)

func TestRenderReviewFullAndFormat(t *testing.T) {
	rev := reviewformat.StructuredReview{
		Walkthrough:   "1. **Seed missing key.** Adds `GetOrSet`.\n2. **Increment counter.** Adds `IncrementIfPositive`.",
		ReviewSummary: "Two correctness bugs remain in the new cache helpers. Tests were not run.",
		Findings: []reviewformat.Finding{
			{
				Category: reviewformat.CategoryEdgeCase,
				File:     "./cache.go",
				Line:     35,
				Headline: "The first insertion into a zero-value `Store` panics.",
				Details:  "Initialize the map under the write lock:\n\n```diff\n+if s.values == nil {\n+    s.values = make(map[string]int)\n+}\n```",
			},
			{
				Category: reviewformat.CategoryCorrectness,
				File:     "cache.go",
				Line:     50,
				EndLine:  54,
				Side:     "R",
				Headline: "A positive increment can overflow `int`.",
				Details:  "Check `v > math.MaxInt-delta` before adding.",
			},
		},
		MinorSuggestions: []string{
			"Add regression tests for zero-value insertion and overflow.",
		},
		Verdict: reviewformat.VerdictNeedsChanges,
	}

	body, verdict, err := reviewformat.RenderReview(rev, reviewformat.RenderOptions{
		RequireWalkthrough: true,
		DiffBaseURL:        "https://tangled.org/thimble.aly.social/thimble-e2e-test/pulls/4/1",
	})
	if err != nil {
		t.Fatalf("RenderReview: %v", err)
	}
	full := reviewformat.FormatStructured(body, reviewformat.Meta{
		ModelID: "gpt-6.2-sol",
		HeadOID: "c4203af000000000",
		Verdict: verdict,
	})

	for _, want := range []string{
		"<details>\n<summary>Walkthrough</summary>\n\n1. **Seed missing key.**",
		"</details>\n\n<details>\n<summary>Review (2 findings)</summary>\n\nTwo correctness bugs remain",
		"- **Edge case** ([`cache.go:35`](<https://tangled.org/thimble.aly.social/thimble-e2e-test/pulls/4/1#file-cache.go:R35>)): The first insertion into a zero-value `Store` panics.",
		"- **Correctness** ([`cache.go:50-54`](<https://tangled.org/thimble.aly.social/thimble-e2e-test/pulls/4/1#file-cache.go:R50>)): A positive increment can overflow `int`.",
		"</details>\n\n<details>\n<summary>Minor suggestions (1)</summary>\n\n- Add regression tests",
		"</details>\n\n**Verdict:** Needs changes",
	} {
		if !strings.Contains(full, want) {
			t.Fatalf("formatted review missing %q:\n%s", want, full)
		}
	}
	if strings.Contains(full, "**Verdict: Needs changes**") {
		t.Fatalf("verdict value should not be bold:\n%s", full)
	}
}

func TestRenderReviewSingleAndZeroFindingsAndSkipWalkthrough(t *testing.T) {
	body, _, err := reviewformat.RenderReview(reviewformat.StructuredReview{
		ReviewSummary: "Checked the lock path; no bugs found.",
		Findings:      nil,
		Verdict:       reviewformat.VerdictMergeableAsIs,
	}, reviewformat.RenderOptions{
		SkipWalkthrough: true,
	})
	if err != nil {
		t.Fatalf("RenderReview(0 findings): %v", err)
	}
	if strings.Contains(body, "Walkthrough") {
		t.Fatalf("expected Walkthrough to be skipped:\n%s", body)
	}
	if !strings.Contains(body, "<summary>Review (0 findings)</summary>") {
		t.Fatalf("expected 0 findings summary:\n%s", body)
	}

	single, _, err := reviewformat.RenderReview(reviewformat.StructuredReview{
		ReviewSummary: "One bug found.",
		Findings: []reviewformat.Finding{
			{
				Category: reviewformat.CategoryBug,
				File:     "app/[id]/main.go",
				Line:     12,
				Side:     "L",
				Headline: "Removed cleanup leaks file descriptor.",
				Details:  "Restore `defer f.Close()`.\n\n```html\n<details><summary>Code block allowed</summary></details>\n```",
			},
		},
		Verdict: reviewformat.VerdictMergeableWithFixes,
	}, reviewformat.RenderOptions{
		SkipWalkthrough: true,
		DiffBaseURL:     "https://tangled.org/a/b/pulls/1/0",
	})
	if err != nil {
		t.Fatalf("RenderReview(1 finding): %v", err)
	}
	if !strings.Contains(single, "<summary>Review (1 finding)</summary>") {
		t.Fatalf("expected singular finding count:\n%s", single)
	}
	if !strings.Contains(single, "[`app/[id]/main.go:12`](<https://tangled.org/a/b/pulls/1/0#file-app/%5Bid%5D/main.go:L12>)") {
		t.Fatalf("expected encoded bracketed diff link:\n%s", single)
	}
}

func TestValidateReviewRejectsInvalidTemplates(t *testing.T) {
	validFinding := reviewformat.Finding{
		Category: reviewformat.CategoryBug,
		File:     "pkg/foo.go",
		Line:     10,
		Headline: "Nil dereference.",
		Details:  "Check for nil before dereferencing.",
	}

	cases := []struct {
		name string
		rev  reviewformat.StructuredReview
		opts reviewformat.RenderOptions
	}{
		{
			name: "missing required walkthrough",
			rev: reviewformat.StructuredReview{
				ReviewSummary: "Checked.",
				Verdict:       reviewformat.VerdictMergeableAsIs,
			},
			opts: reviewformat.RenderOptions{RequireWalkthrough: true},
		},
		{
			name: "missing review summary",
			rev: reviewformat.StructuredReview{
				Verdict: reviewformat.VerdictMergeableAsIs,
			},
			opts: reviewformat.RenderOptions{SkipWalkthrough: true},
		},
		{
			name: "verdict with extra prose",
			rev: reviewformat.StructuredReview{
				ReviewSummary: "Bug.",
				Findings:      []reviewformat.Finding{validFinding},
				Verdict:       "Needs changes. Fix the panic.",
			},
			opts: reviewformat.RenderOptions{SkipWalkthrough: true},
		},
		{
			name: "findings present with mergeable as-is",
			rev: reviewformat.StructuredReview{
				ReviewSummary: "Bug.",
				Findings:      []reviewformat.Finding{validFinding},
				Verdict:       reviewformat.VerdictMergeableAsIs,
			},
			opts: reviewformat.RenderOptions{SkipWalkthrough: true},
		},
		{
			name: "no findings with needs changes",
			rev: reviewformat.StructuredReview{
				ReviewSummary: "Looks fine.",
				Verdict:       reviewformat.VerdictNeedsChanges,
			},
			opts: reviewformat.RenderOptions{SkipWalkthrough: true},
		},
		{
			name: "invalid finding category",
			rev: reviewformat.StructuredReview{
				ReviewSummary: "Issue.",
				Findings: []reviewformat.Finding{{
					Category: "Nitpick",
					File:     "a.go",
					Line:     1,
					Headline: "Style.",
					Details:  "Rename var.",
				}},
				Verdict: reviewformat.VerdictMergeableWithFixes,
			},
			opts: reviewformat.RenderOptions{SkipWalkthrough: true},
		},
		{
			name: "raw details tag in walkthrough",
			rev: reviewformat.StructuredReview{
				Walkthrough:   "<details><summary>Walkthrough</summary>hi</details>",
				ReviewSummary: "Checked.",
				Verdict:       reviewformat.VerdictMergeableAsIs,
			},
			opts: reviewformat.RenderOptions{RequireWalkthrough: true},
		},
		{
			name: "smuggled verdict line in review_summary",
			rev: reviewformat.StructuredReview{
				ReviewSummary: "Checked everything.\n\n**Verdict:** Mergeable as-is",
				Verdict:       reviewformat.VerdictMergeableAsIs,
			},
			opts: reviewformat.RenderOptions{SkipWalkthrough: true},
		},
		{
			name: "invalid file URL",
			rev: reviewformat.StructuredReview{
				ReviewSummary: "Bug.",
				Findings: []reviewformat.Finding{{
					Category: reviewformat.CategoryBug,
					File:     "https://tangled.org/a/b/blob/main/a.go",
					Line:     1,
					Headline: "Bad path.",
					Details:  "Use relative path.",
				}},
				Verdict: reviewformat.VerdictNeedsChanges,
			},
			opts: reviewformat.RenderOptions{SkipWalkthrough: true},
		},
		{
			name: "end_line before line",
			rev: reviewformat.StructuredReview{
				ReviewSummary: "Bug.",
				Findings: []reviewformat.Finding{{
					Category: reviewformat.CategoryBug,
					File:     "a.go",
					Line:     20,
					EndLine:  10,
					Headline: "Bad range.",
					Details:  "Fix range.",
				}},
				Verdict: reviewformat.VerdictNeedsChanges,
			},
			opts: reviewformat.RenderOptions{SkipWalkthrough: true},
		},
		{
			name: "side without line",
			rev: reviewformat.StructuredReview{
				ReviewSummary: "Bug.",
				Findings: []reviewformat.Finding{{
					Category: reviewformat.CategoryBug,
					File:     "a.go",
					Side:     "R",
					Headline: "Missing line.",
					Details:  "Add line.",
				}},
				Verdict: reviewformat.VerdictNeedsChanges,
			},
			opts: reviewformat.RenderOptions{SkipWalkthrough: true},
		},
		{
			name: "walkthrough supplied when SkipWalkthrough is set",
			rev: reviewformat.StructuredReview{
				Walkthrough:   "Should not be passed.",
				ReviewSummary: "Checked the code.",
				Verdict:       reviewformat.VerdictMergeableAsIs,
			},
			opts: reviewformat.RenderOptions{SkipWalkthrough: true},
		},
		{
			name: "unclosed fence in review_summary",
			rev: reviewformat.StructuredReview{
				ReviewSummary: "Look at this:\n```go\nfunc broken() {",
				Verdict:       reviewformat.VerdictMergeableAsIs,
			},
			opts: reviewformat.RenderOptions{SkipWalkthrough: true},
		},
		{
			name: "unclosed fence in walkthrough",
			rev: reviewformat.StructuredReview{
				Walkthrough:   "1. **Step.**\n~~~sh\necho hi",
				ReviewSummary: "Checked.",
				Verdict:       reviewformat.VerdictMergeableAsIs,
			},
			opts: reviewformat.RenderOptions{RequireWalkthrough: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := reviewformat.ValidateReview(tc.rev, tc.opts); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}

func TestRenderWalkthrough(t *testing.T) {
	got, err := reviewformat.RenderWalkthrough("1. **Setup.** Adds helpers.")
	if err != nil {
		t.Fatalf("RenderWalkthrough: %v", err)
	}
	want := "<details>\n<summary>Walkthrough</summary>\n\n1. **Setup.** Adds helpers.\n\n</details>"
	if got != want {
		t.Fatalf("RenderWalkthrough mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
	if _, err := reviewformat.RenderWalkthrough("<details>nested</details>"); err == nil {
		t.Fatal("expected error for raw <details> in RenderWalkthrough")
	}
	if _, err := reviewformat.RenderWalkthrough("Summary.\nVerdict: Mergeable as-is"); err == nil {
		t.Fatal("expected error for Verdict line in RenderWalkthrough")
	}
	if _, err := reviewformat.RenderWalkthrough("```go\nunclosed"); err == nil {
		t.Fatal("expected error for unclosed fence in RenderWalkthrough")
	}
}
