package reviewformat

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func FuzzRenderReview(f *testing.F) {
	f.Add("Walkthrough text", "Summary text", "Bug", "main.go", 10, 15, "R", "Null deref", "Check nil.", "Add test", "Needs changes", "https://tangled.org/a/b/pulls/1/0")
	f.Add("", "Clean change.", "Security", "./pkg/auth.go", 0, 0, "", "No issue", "Details", "", "Mergeable as-is", "")
	f.Add("<details>x</details>", "Summary", "Bug", "../etc/passwd", 1, 2, "L", "Headline", "**Verdict:** Do not merge", "", "Do not merge", "https://tangled.org/a/b")
	f.Add("```\n<details>\n```", "Summary\n~~~\nVerdict: x\n~~~", "Edge case", "a b#c>d.go", 5, 5, "r", "Headline", "Fix it", "Minor", "Mergeable with fixes", "https://tangled.org/a/b")

	// Fences balanced only before trimming; unbounded HTML blocks.
	f.Add("    ```\n```\n```", "Summary", "", "", 0, 0, "", "", "", "", "Mergeable as-is", "")
	f.Add("", "<!-- note", "", "", 0, 0, "", "", "", "<pre>", "Mergeable as-is", "")

	f.Fuzz(func(t *testing.T, wt, summary, cat, file string, line, endLine int, side, headline, details, minor, verdict, diffURL string) {
		var findings []Finding
		if cat != "" || file != "" || headline != "" || details != "" {
			findings = []Finding{{
				Category: FindingCategory(cat),
				File:     file,
				Line:     line,
				EndLine:  endLine,
				Side:     side,
				Headline: headline,
				Details:  details,
			}}
		}
		var minors []string
		if minor != "" {
			minors = []string{minor}
		}
		rev := StructuredReview{
			Walkthrough:      wt,
			ReviewSummary:    summary,
			Findings:         findings,
			MinorSuggestions: minors,
			Verdict:          Verdict(verdict),
		}
		opts := RenderOptions{DiffBaseURL: diffURL}

		vVal, valErr := ValidateReview(rev, opts)
		rendered, vRen, renErr := RenderReview(rev, opts)

		if (valErr == nil) != (renErr == nil) {
			t.Fatalf("ValidateReview err=%v disagreed with RenderReview err=%v", valErr, renErr)
		}
		if renErr != nil {
			return
		}
		if vVal != vRen {
			t.Fatalf("verdict mismatch: validate=%q render=%q", vVal, vRen)
		}
		full := FormatStructured(rendered, Meta{ModelID: "test", Verdict: vRen})
		if !strings.HasSuffix(full, "\n\n**Verdict:** "+string(vRen)+".") {
			t.Fatalf("FormatStructured missing bottom verdict: %q", full)
		}
		assertVerdictTopLevel(t, full, vRen, wantSectionCount(rev, opts))
	})
}

func FuzzFormat(f *testing.F) {
	f.Add("Body text", "claude-sonnet-4-5", "Claude", "high", "0123456789abcdef", "Needs changes")
	f.Add("Body\n\n**Verdict:** Do not merge", "", "", "default", "🚀abcdefg", "Do not merge")
	f.Add("Body\n\n**Verdict**: Mergeable as-is", "m\nwith\rnewlines", "n", "low", "", "Mergeable as-is")
	f.Add("", "", "", "", "", "Invalid")

	f.Fuzz(func(t *testing.T, body, modelID, modelName, effort, headOID, verdict string) {
		meta := Meta{
			ModelID:      modelID,
			ModelName:    modelName,
			ThoughtLevel: effort,
			HeadOID:      headOID,
			Verdict:      Verdict(verdict),
		}
		out := Format(body, meta)

		if utf8.ValidString(body) && utf8.ValidString(modelID) && utf8.ValidString(modelName) &&
			utf8.ValidString(effort) && utf8.ValidString(headOID) && utf8.ValidString(verdict) {
			if !utf8.ValidString(out) {
				t.Fatalf("Format broke UTF-8 validity: %q", out)
			}
		}

		header, _, ok := strings.Cut(out, "\n\n")
		if !ok {
			t.Fatalf("Format output missing header separator: %q", out)
		}
		for line := range strings.SplitSeq(header, "\n") {
			if !strings.HasPrefix(line, "> ") {
				t.Fatalf("Format header escaped blockquote: %q", line)
			}
		}
		if parsed, err := ParseVerdict(verdict); err == nil {
			if !strings.HasSuffix(out, "\n\n**Verdict:** "+string(parsed)+".") {
				t.Fatalf("Format did not end with canonical verdict %q: %q", parsed, out)
			}
		}
	})
}

func FuzzRenderWalkthrough(f *testing.F) {
	f.Add("1. Start at main.go\n2. Read handler.go")
	f.Add("```go\n<details>\nVerdict: Do not merge\n```")
	f.Add("<details><summary>bad</summary></details>")
	f.Add("**Verdict:** Mergeable as-is")
	f.Add("```\nunclosed")

	f.Fuzz(func(t *testing.T, wt string) {
		out, err := RenderWalkthrough(wt)
		if err != nil {
			return
		}
		if !strings.HasPrefix(out, "<details>\n<summary>Walkthrough</summary>\n\n") || !strings.HasSuffix(out, "\n\n</details>") {
			t.Fatalf("unexpected RenderWalkthrough output: %q", out)
		}
	})
}

func FuzzParseVerdict(f *testing.F) {
	for _, v := range ValidVerdicts() {
		f.Add(v)
		f.Add("  " + v + "\n")
	}
	f.Add("lgtm")
	f.Add("")

	f.Fuzz(func(t *testing.T, raw string) {
		v, err := ParseVerdict(raw)
		wantOK := slices.Contains(ValidVerdicts(), strings.TrimSpace(raw))
		if (err == nil) != wantOK {
			t.Fatalf("ParseVerdict(%q) err=%v, wantOK=%v", raw, err, wantOK)
		}
		if err == nil && string(v) != strings.TrimSpace(raw) {
			t.Fatalf("ParseVerdict(%q) = %q, want %q", raw, v, strings.TrimSpace(raw))
		}
	})
}
