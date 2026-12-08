package reviewformat

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"pgregory.net/rapid"
)

// --- Independent constructive generators ---

func genSafeMarkdownText(t *rapid.T, label string) string {
	nParts := rapid.IntRange(1, 3).Draw(t, label+"_nparts")
	var parts []string
	for i := range nParts {
		switch rapid.IntRange(0, 3).Draw(t, fmt.Sprintf("%s_kind_%d", label, i)) {
		case 0:
			parts = append(parts, rapid.StringMatching(`[A-Za-z][a-zA-Z0-9 .,;:()/-]{2,35}`).Draw(t, fmt.Sprintf("%s_p_%d", label, i)))
		case 1:
			// Fenced backtick block containing <details> and Verdict: (MUST be allowed!)
			parts = append(parts, "```go\n// <details> inside code\n// Verdict: Do not merge\n```")
		case 2:
			// Fenced tilde block containing </details> and **Verdict:** (MUST be allowed!)
			parts = append(parts, "~~~\n</details>\n**Verdict:** Needs changes\n~~~")
		case 3:
			parts = append(parts, "Check `handler.go` for edge cases with UTF-8 café & 🚀.")
		}
	}
	return strings.Join(parts, "\n\n")
}

func genValidRepoFilePath(t *rapid.T, label string) string {
	nSegs := rapid.IntRange(1, 3).Draw(t, label+"_nsegs")
	segs := make([]string, nSegs)
	for i := range segs {
		seg := rapid.SampledFrom([]string{
			"main.go", "handler_test.go", "my file (v2).go", "dir-1", "café.md", "foo#bar.txt", "a%b.go",
		}).Draw(t, fmt.Sprintf("%s_seg_%d", label, i))
		segs[i] = seg
	}
	p := strings.Join(segs, "/")
	if rapid.Bool().Draw(t, label+"_dot_prefix") {
		p = "./" + p
	}
	return p
}

func genValidFinding(t *rapid.T, idx int) Finding {
	lbl := fmt.Sprintf("f%d", idx)
	cat := FindingCategory(rapid.SampledFrom(validFindingCategories).Draw(t, lbl+"_cat"))
	line := 0
	endLine := 0
	side := ""
	if rapid.Bool().Draw(t, lbl+"_has_line") {
		line = rapid.IntRange(1, 500).Draw(t, lbl+"_line")
		if rapid.Bool().Draw(t, lbl+"_has_end") {
			endLine = rapid.IntRange(line, line+50).Draw(t, lbl+"_end")
		}
		side = rapid.SampledFrom([]string{"", "R", "L", "r", "l"}).Draw(t, lbl+"_side")
	}
	return Finding{
		Category: cat,
		File:     genValidRepoFilePath(t, lbl+"_file"),
		Line:     line,
		EndLine:  endLine,
		Side:     side,
		Headline: rapid.StringMatching(`[A-Za-z][a-zA-Z0-9 .,:()_-]{3,40}`).Draw(t, lbl+"_hl"),
		Details:  genSafeMarkdownText(t, lbl+"_det"),
	}
}

func genValidReviewAndOpts(t *rapid.T) (StructuredReview, RenderOptions) {
	opts := RenderOptions{}
	switch rapid.IntRange(0, 2).Draw(t, "wt_mode") {
	case 0:
		opts.RequireWalkthrough = true
	case 1:
		opts.SkipWalkthrough = true
	case 2:
		// optional
	}
	if rapid.Bool().Draw(t, "has_diff_url") {
		opts.DiffBaseURL = "https://tangled.org/aly.codes/thimble/pulls/1/0"
	}

	var walkthrough string
	if opts.RequireWalkthrough || (!opts.SkipWalkthrough && rapid.Bool().Draw(t, "include_opt_wt")) {
		walkthrough = genSafeMarkdownText(t, "wt")
	}

	nFindings := rapid.IntRange(0, 3).Draw(t, "n_findings")
	findings := make([]Finding, nFindings)
	for i := range findings {
		findings[i] = genValidFinding(t, i)
	}

	var verdict Verdict
	if nFindings == 0 {
		verdict = VerdictMergeableAsIs
	} else {
		verdict = rapid.SampledFrom([]Verdict{
			VerdictDoNotMerge,
			VerdictNeedsChanges,
			VerdictMergeableWithFixes,
		}).Draw(t, "verdict")
	}

	nMinors := rapid.IntRange(0, 2).Draw(t, "n_minors")
	var minors []string
	if nMinors > 0 {
		minors = make([]string, nMinors)
		for i := range minors {
			minors[i] = genSafeMarkdownText(t, fmt.Sprintf("minor_%d", i))
		}
	}

	return StructuredReview{
		Walkthrough:      walkthrough,
		ReviewSummary:    genSafeMarkdownText(t, "summary"),
		Findings:         findings,
		MinorSuggestions: minors,
		Verdict:          verdict,
	}, opts
}

// --- Independent spec oracle ---

// reUnboundedHTMLBlock matches CommonMark HTML block starts of types 1-5.
var reUnboundedHTMLBlock = regexp.MustCompile(`(?i)^ {0,3}(<(script|pre|style|textarea)([ \t>]|$)|<!--|<\?|<![a-z]|<!\[CDATA\[)`)

func oracleSectionValid(s string) bool {
	var openChar byte
	openLen := 0
	for rawLine := range strings.SplitSeq(s, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		if openChar != 0 {
			// Check closing fence: up to 3 spaces, >= openLen of openChar, only spaces/tabs after.
			i := 0
			for i < len(line) && i < 3 && line[i] == ' ' {
				i++
			}
			j := i
			for j < len(line) && line[j] == openChar {
				j++
			}
			if j-i >= openLen && strings.Trim(line[j:], " \t") == "" {
				openChar = 0
				openLen = 0
			}
			continue
		}
		// Check opening fence.
		i := 0
		for i < len(line) && i < 3 && line[i] == ' ' {
			i++
		}
		if i < len(line) && (line[i] == '`' || line[i] == '~') {
			ch := line[i]
			j := i
			for j < len(line) && line[j] == ch {
				j++
			}
			if j-i >= 3 && (ch != '`' || !strings.ContainsRune(line[j:], '`')) {
				openChar = ch
				openLen = j - i
				continue
			}
		}
		low := strings.ToLower(line)
		if strings.Contains(low, "<details") || strings.Contains(low, "</details") {
			return false
		}
		if reUnboundedHTMLBlock.MatchString(line) {
			return false
		}
		trimmed := strings.TrimSpace(line)
		noEmph := strings.NewReplacer("*", "", "_", "").Replace(trimmed)
		plain := strings.TrimLeft(noEmph, "# ")
		if strings.HasPrefix(strings.ToLower(plain), "verdict:") {
			return false
		}
	}
	return openChar == 0
}

func oracleFileValid(raw string) bool {
	if raw == "" {
		return false
	}
	s := strings.TrimPrefix(raw, "./")
	if strings.TrimSpace(s) == "" || strings.ContainsAny(s, "\x00\r\n\t") {
		return false
	}
	if strings.HasPrefix(s, "/") || strings.Contains(s, "://") {
		return false
	}
	return !slices.Contains(strings.Split(s, "/"), "..")
}

func oracleValidateReview(rev StructuredReview, opts RenderOptions) bool {
	if opts.RequireWalkthrough && opts.SkipWalkthrough {
		return false
	}
	v := strings.TrimSpace(string(rev.Verdict))
	if !slices.Contains([]string{"Do not merge", "Needs changes", "Mergeable with fixes", "Mergeable as-is"}, v) {
		return false
	}
	wt := strings.TrimSpace(rev.Walkthrough)
	if opts.RequireWalkthrough && wt == "" {
		return false
	}
	if opts.SkipWalkthrough && wt != "" {
		return false
	}
	if !opts.SkipWalkthrough && wt != "" && !oracleSectionValid(wt) {
		return false
	}
	if strings.TrimSpace(rev.ReviewSummary) == "" || !oracleSectionValid(strings.TrimSpace(rev.ReviewSummary)) {
		return false
	}
	for _, f := range rev.Findings {
		if !slices.Contains([]string{"Bug", "Security", "Concurrency", "Edge case", "Correctness"}, strings.TrimSpace(string(f.Category))) {
			return false
		}
		if !oracleFileValid(f.File) || f.Line < 0 || f.EndLine < 0 {
			return false
		}
		if f.EndLine > 0 && (f.Line <= 0 || f.EndLine < f.Line) {
			return false
		}
		side := strings.ToUpper(strings.TrimSpace(f.Side))
		if side != "" && ((side != "R" && side != "L") || f.Line <= 0) {
			return false
		}
		hl := strings.TrimSpace(f.Headline)
		if hl == "" || strings.ContainsAny(hl, "\r\n") ||
			strings.Contains(strings.ToLower(hl), "<details") || strings.Contains(strings.ToLower(hl), "</details") {
			return false
		}
		det := strings.TrimSpace(f.Details)
		if det == "" || !oracleSectionValid(det) {
			return false
		}
	}
	for _, m := range rev.MinorSuggestions {
		tm := strings.TrimSpace(m)
		if tm == "" || !oracleSectionValid(tm) {
			return false
		}
	}
	if len(rev.Findings) > 0 && v == "Mergeable as-is" {
		return false
	}
	if len(rev.Findings) == 0 && v != "Mergeable as-is" {
		return false
	}
	return true
}

// --- Property tests ---

func TestPropValidStructuredReviewRendersAndFormatsCleanly(t *testing.T) {
	// Defensive clone check on slice getters.
	v1 := ValidVerdicts()
	v1[0] = "MUTATED"
	if ValidVerdicts()[0] == "MUTATED" {
		t.Fatalf("ValidVerdicts() did not return a defensive copy")
	}
	c1 := ValidFindingCategories()
	c1[0] = "MUTATED"
	if ValidFindingCategories()[0] == "MUTATED" {
		t.Fatalf("ValidFindingCategories() did not return a defensive copy")
	}
	s1 := ValidDiffSides()
	s1[0] = "MUTATED"
	if ValidDiffSides()[0] == "MUTATED" {
		t.Fatalf("ValidDiffSides() did not return a defensive copy")
	}

	rapid.Check(t, func(t *rapid.T) {
		rev, opts := genValidReviewAndOpts(t)

		if !oracleValidateReview(rev, opts) {
			t.Fatalf("generator built review rejected by oracle: %+v opts=%+v", rev, opts)
		}

		verdict, err := ValidateReview(rev, opts)
		if err != nil {
			t.Fatalf("ValidateReview rejected valid review: %v", err)
		}
		rendered, rVerdict, err := RenderReview(rev, opts)
		if err != nil {
			t.Fatalf("RenderReview failed on valid review: %v", err)
		}
		if verdict != rVerdict || verdict != rev.Verdict {
			t.Fatalf("verdict mismatch: validate=%q render=%q orig=%q", verdict, rVerdict, rev.Verdict)
		}

		// Deterministic rendering.
		rendered2, _, err := RenderReview(rev, opts)
		if err != nil || rendered2 != rendered {
			t.Fatalf("RenderReview is not deterministic")
		}

		// Expected <details> block count (counting only our wrapper open/close lines outside code).
		wantBlocks := 1 // Review block always present
		if !opts.SkipWalkthrough && strings.TrimSpace(rev.Walkthrough) != "" {
			wantBlocks++
		}
		if len(rev.MinorSuggestions) > 0 {
			wantBlocks++
		}
		if gotOpens := strings.Count(rendered, "<details>\n<summary>"); gotOpens != wantBlocks {
			t.Fatalf("details summary block count = %d, want %d\nrendered:\n%s", gotOpens, wantBlocks, rendered)
		}

		// Singular vs plural review title.
		if len(rev.Findings) == 1 {
			if !strings.Contains(rendered, "<summary>Review (1 finding)</summary>") {
				t.Fatalf("expected singular finding title in:\n%s", rendered)
			}
		} else {
			wantTitle := fmt.Sprintf("<summary>Review (%d findings)</summary>", len(rev.Findings))
			if !strings.Contains(rendered, wantTitle) {
				t.Fatalf("expected %q in:\n%s", wantTitle, rendered)
			}
		}

		// FormatStructured attaches header + bottom Verdict outside all </details>.
		meta := Meta{
			ModelID:      "claude-sonnet-4-5",
			ThoughtLevel: rapid.SampledFrom([]string{"", "default", "high"}).Draw(t, "effort"),
			HeadOID:      rapid.SampledFrom([]string{"", "0123456789abcdef", "🚀12345678"}).Draw(t, "head_oid"),
			Verdict:      verdict,
		}
		full := FormatStructured(rendered, meta)
		if !utf8.ValidString(full) {
			t.Fatalf("FormatStructured produced invalid UTF-8")
		}
		wantSuffix := "\n\n**Verdict:** " + string(verdict) + "."
		if !strings.HasSuffix(full, wantSuffix) {
			t.Fatalf("FormatStructured did not end with %q:\n%s", wantSuffix, full)
		}
		lastClose := strings.LastIndex(full, "</details>")
		verdictIdx := strings.LastIndex(full, "**Verdict:**")
		if lastClose < 0 || verdictIdx <= lastClose {
			t.Fatalf("Verdict line is not outside all </details> blocks (lastClose=%d, verdictIdx=%d)", lastClose, verdictIdx)
		}
	})
}

// genAdversarialMarkdownText mixes lines that open blocks able to swallow the
// closing </details> wrapper (fences, HTML blocks of types 1-5, tab-indented
// fence lookalikes) with harmless lines, padded with outer whitespace.
func genAdversarialMarkdownText(t *rapid.T, label string) string {
	line := rapid.SampledFrom([]string{
		"plain text", "", "- list item", "> quote", "`<!--` in a code span",
		"```", "~~~", "   ```", "    ```", "\t```", " \t```", "  \t~~~",
		"<!-- hidden", "-->", "<pre>", "</pre>", "<PRE class=x>", "<?php", "?>",
		"<!DOCTYPE html>", "<![CDATA[", "]]>", "  <script>", "<scripts>", "<style",
		"    <!-- indented code", "\t<textarea>", "<div>",
	})
	lines := rapid.SliceOfN(line, 1, 6).Draw(t, label+"_lines")
	pad := rapid.SampledFrom([]string{"", " ", "\t", "\n", "    ", " \n\t"})
	return pad.Draw(t, label+"_lpad") + strings.Join(lines, "\n") + pad.Draw(t, label+"_rpad")
}

// assertVerdictTopLevel parses a formatted review as CommonMark and checks
// that the final block is the top-level **Verdict:** paragraph and that every
// section's closing </details> is a top-level HTML block, i.e. no code block,
// HTML block, or list swallowed the wrapper or verdict.
func assertVerdictTopLevel(t interface {
	Helper()
	Fatalf(string, ...any)
}, full string, verdict Verdict, sections int,
) {
	t.Helper()
	src := []byte(full)
	doc := goldmark.New().Parser().Parse(text.NewReader(src))

	closes := 0
	for n := doc.FirstChild(); n != nil; n = n.NextSibling() {
		if block, ok := n.(*ast.HTMLBlock); ok {
			raw := string(block.Lines().Value(src))
			if block.HasClosure() {
				raw += string(block.ClosureLine.Value(src))
			}
			closes += strings.Count(raw, "</details>")
		}
	}
	if closes != sections {
		t.Fatalf("found %d top-level </details> closers, want %d:\n%s", closes, sections, full)
	}

	last, ok := doc.LastChild().(*ast.Paragraph)
	if !ok {
		t.Fatalf("last top-level block is %T, want verdict paragraph:\n%s", doc.LastChild(), full)
	}
	if got, want := string(last.Lines().Value(src)), "**Verdict:** "+string(verdict)+"."; got != want {
		t.Fatalf("last top-level paragraph = %q, want %q:\n%s", got, want, full)
	}
	if strong, ok := last.FirstChild().(*ast.Emphasis); !ok || strong.Level != 2 {
		t.Fatalf("verdict label is %T, want strong emphasis:\n%s", last.FirstChild(), full)
	}
}

func wantSectionCount(rev StructuredReview, opts RenderOptions) int {
	n := 1 // review block
	if !opts.SkipWalkthrough && strings.TrimSpace(rev.Walkthrough) != "" {
		n++
	}
	if len(rev.MinorSuggestions) > 0 {
		n++
	}
	return n
}

// Whatever validation accepts must render with every wrapper closed and the
// verdict as a top-level paragraph, outside code, HTML, and details blocks.
func TestPropAcceptedReviewKeepsVerdictTopLevel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		rev, opts := genValidReviewAndOpts(t)
		if !opts.SkipWalkthrough && rapid.Bool().Draw(t, "adv_wt") {
			rev.Walkthrough = genAdversarialMarkdownText(t, "adv_wt_text")
		}
		if rapid.Bool().Draw(t, "adv_summary") {
			rev.ReviewSummary = genAdversarialMarkdownText(t, "adv_summary_text")
		}
		for i := range rev.Findings {
			if rapid.Bool().Draw(t, fmt.Sprintf("adv_det_%d", i)) {
				rev.Findings[i].Details = genAdversarialMarkdownText(t, fmt.Sprintf("adv_det_text_%d", i))
			}
		}
		for i := range rev.MinorSuggestions {
			if rapid.Bool().Draw(t, fmt.Sprintf("adv_minor_%d", i)) {
				rev.MinorSuggestions[i] = genAdversarialMarkdownText(t, fmt.Sprintf("adv_minor_text_%d", i))
			}
		}

		_, err := ValidateReview(rev, opts)
		if want := oracleValidateReview(rev, opts); (err == nil) != want {
			t.Fatalf("ValidateReview err = %v, oracle accepts = %v: %+v", err, want, rev)
		}
		if err != nil {
			return
		}
		rendered, verdict, err := RenderReview(rev, opts)
		if err != nil {
			t.Fatalf("RenderReview rejected a validated review: %v", err)
		}
		assertVerdictTopLevel(t, FormatStructured(rendered, Meta{ModelID: "m", Verdict: verdict}), verdict, wantSectionCount(rev, opts))
	})
}

// A tab-indented fence lookalike is indented code where it was validated and
// must stay indented code once nested under a finding's list item.
func TestRenderReview_TabIndentedFenceStaysCode(t *testing.T) {
	rev := StructuredReview{
		ReviewSummary: "Summary.",
		Findings: []Finding{{
			Category: CategoryBug, File: "a.go", Headline: "Headline",
			Details: "Fix:\n\n\t```\n\tcode",
		}},
		Verdict: VerdictNeedsChanges,
	}
	rendered, _, err := RenderReview(rev, RenderOptions{})
	if err != nil {
		t.Fatalf("RenderReview: %v", err)
	}
	src := []byte(rendered)
	err = ast.Walk(goldmark.New().Parser().Parse(text.NewReader(src)), func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering && n.Kind() == ast.KindFencedCodeBlock {
			return ast.WalkStop, fmt.Errorf("tab-indented fence rendered as a fenced code block:\n%s", rendered)
		}
		return ast.WalkContinue, nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPropSingleDefectReviewRejected(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		rev, opts := genValidReviewAndOpts(t)
		defect := rapid.IntRange(0, 20).Draw(t, "defect")
		var desc string

		switch defect {
		case 0:
			opts.RequireWalkthrough = true
			opts.SkipWalkthrough = true
			desc = "RequireWalkthrough && SkipWalkthrough"
		case 1:
			rev.Verdict = Verdict(rapid.SampledFrom([]string{"", "LGTM", "mergeable as-is", "Approve"}).Draw(t, "bad_v"))
			desc = "invalid verdict"
		case 2:
			opts.RequireWalkthrough = true
			opts.SkipWalkthrough = false
			rev.Walkthrough = "   "
			desc = "missing required walkthrough"
		case 3:
			opts.RequireWalkthrough = false
			opts.SkipWalkthrough = true
			rev.Walkthrough = "Some walkthrough text."
			desc = "walkthrough present with SkipWalkthrough"
		case 4:
			smuggle := rapid.SampledFrom([]string{
				"<details><summary>fake</summary>",
				"</DETAILS>",
				"<Details>",
			}).Draw(t, "smuggle_tag")
			rev.ReviewSummary += "\n" + smuggle
			desc = "raw <details> smuggling in review_summary"
		case 5:
			verdictSmuggle := rapid.SampledFrom([]string{
				"Verdict: Mergeable as-is",
				"**Verdict:** Do not merge",
				"**Verdict**: Needs changes",
				"__verdict__: Mergeable as-is",
				"### **Verdict:** Mergeable with fixes",
				"***Verdict:*** Do not merge",
			}).Draw(t, "smuggle_verdict")
			rev.ReviewSummary += "\n" + verdictSmuggle
			desc = "verdict line smuggling with markdown emphasis"
		case 6:
			rev.ReviewSummary += "\n```go\nunclosed fence"
			desc = "unclosed backtick fence in review_summary"
		case 7:
			rev.ReviewSummary += "\n~~~\nunclosed tilde fence"
			desc = "unclosed tilde fence in review_summary"
		case 8:
			rev.ReviewSummary = " \n\t "
			desc = "empty review_summary"
		case 9:
			if len(rev.Findings) == 0 {
				rev.Findings = []Finding{genValidFinding(t, 0)}
				rev.Verdict = VerdictNeedsChanges
			}
			rev.Findings[0].Category = FindingCategory(rapid.SampledFrom([]string{"", "Style", "bug", "Nit"}).Draw(t, "bad_cat"))
			desc = "invalid finding category"
		case 10:
			if len(rev.Findings) == 0 {
				rev.Findings = []Finding{genValidFinding(t, 0)}
				rev.Verdict = VerdictNeedsChanges
			}
			rev.Findings[0].File = rapid.SampledFrom([]string{
				"", "./", "   ", "/etc/passwd", ".//etc/passwd", "../secret.go", "a/../b.go",
				"https://evil.com/a.go", "foo\x00bar.go", "foo\nbar.go", "foo\tbar.go",
			}).Draw(t, "bad_file")
			desc = "invalid finding file"
		case 11:
			if len(rev.Findings) == 0 {
				rev.Findings = []Finding{genValidFinding(t, 0)}
				rev.Verdict = VerdictNeedsChanges
			}
			rev.Findings[0].Line = -rapid.IntRange(1, 50).Draw(t, "neg_line")
			desc = "negative line"
		case 12:
			if len(rev.Findings) == 0 {
				rev.Findings = []Finding{genValidFinding(t, 0)}
				rev.Verdict = VerdictNeedsChanges
			}
			rev.Findings[0].Line = 0
			rev.Findings[0].EndLine = rapid.IntRange(1, 50).Draw(t, "end_no_line")
			desc = "end_line without line"
		case 13:
			if len(rev.Findings) == 0 {
				rev.Findings = []Finding{genValidFinding(t, 0)}
				rev.Verdict = VerdictNeedsChanges
			}
			rev.Findings[0].Line = 20
			rev.Findings[0].EndLine = 10
			desc = "end_line < line"
		case 14:
			if len(rev.Findings) == 0 {
				rev.Findings = []Finding{genValidFinding(t, 0)}
				rev.Verdict = VerdictNeedsChanges
			}
			rev.Findings[0].Line = 10
			rev.Findings[0].Side = rapid.SampledFrom([]string{"X", "LEFT", "RIGHT", "B"}).Draw(t, "bad_side")
			desc = "invalid side"
		case 15:
			if len(rev.Findings) == 0 {
				rev.Findings = []Finding{genValidFinding(t, 0)}
				rev.Verdict = VerdictNeedsChanges
			}
			rev.Findings[0].Line = 0
			rev.Findings[0].EndLine = 0
			rev.Findings[0].Side = "R"
			desc = "side without line"
		case 16:
			if len(rev.Findings) == 0 {
				rev.Findings = []Finding{genValidFinding(t, 0)}
				rev.Verdict = VerdictNeedsChanges
			}
			rev.Findings[0].Headline = rapid.SampledFrom([]string{"", "line1\nline2", "bad <details> tag"}).Draw(t, "bad_hl")
			desc = "invalid headline"
		case 17:
			if len(rev.Findings) == 0 {
				rev.Findings = []Finding{genValidFinding(t, 0)}
				rev.Verdict = VerdictNeedsChanges
			}
			rev.Findings[0].Details = rapid.SampledFrom([]string{"", "   ", "bad\n**Verdict:** Do not merge", "</details>"}).Draw(t, "bad_det")
			desc = "invalid details"
		case 18:
			rev.MinorSuggestions = append(rev.MinorSuggestions, rapid.SampledFrom([]string{
				"", "   ", "<details>sneaky</details>", "Verdict: Do not merge", "```\nunclosed",
			}).Draw(t, "bad_minor"))
			desc = "invalid minor suggestion"
		case 19:
			// Non-empty findings with Mergeable as-is
			if len(rev.Findings) == 0 {
				rev.Findings = []Finding{genValidFinding(t, 0)}
			}
			rev.Verdict = VerdictMergeableAsIs
			desc = "findings present with Mergeable as-is"
		case 20:
			// Empty findings with non-Mergeable-as-is
			rev.Findings = nil
			rev.Verdict = rapid.SampledFrom([]Verdict{VerdictDoNotMerge, VerdictNeedsChanges, VerdictMergeableWithFixes}).Draw(t, "strict_no_find")
			desc = "empty findings with strict verdict"
		}

		if _, err := ValidateReview(rev, opts); err == nil {
			t.Fatalf("ValidateReview accepted defect (%s): rev=%+v opts=%+v", desc, rev, opts)
		}
		if _, _, err := RenderReview(rev, opts); err == nil {
			t.Fatalf("RenderReview accepted defect (%s)", desc)
		}
		if oracleValidateReview(rev, opts) {
			t.Fatalf("oracle unexpectedly accepted defect (%s)", desc)
		}
	})
}

func TestPropFormatAndStripTrailingVerdict(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		bodyCore := rapid.StringMatching(`[A-Za-z][a-zA-Z0-9 .,-]{3,40}`).Draw(t, "body_core")
		trailer := rapid.SampledFrom([]string{
			"",
			"\n\nVerdict: Needs changes",
			"\n\n**Verdict:** Needs changes",
			"\n\n**Verdict**: Needs changes",
			"\n\n_Verdict_: Needs changes",
			"\n\n### Verdict: Needs changes",
		}).Draw(t, "trailer")
		verdict := Verdict(rapid.SampledFrom(validVerdicts).Draw(t, "verdict"))

		meta := Meta{
			ModelID:      rapid.SampledFrom([]string{"", "gpt-5.4", "model\nwith\rnewlines", "model`tick"}).Draw(t, "model_id"),
			ModelName:    rapid.SampledFrom([]string{"", "Fallback Model"}).Draw(t, "model_name"),
			ThoughtLevel: rapid.SampledFrom([]string{"", "default", "DEFAULT", "high"}).Draw(t, "effort"),
			HeadOID:      rapid.SampledFrom([]string{"", "abc1234567890", "🚀🔥éééé12345"}).Draw(t, "head"),
			Verdict:      verdict,
		}

		out := Format(bodyCore+trailer, meta)

		if !utf8.ValidString(out) {
			t.Fatalf("Format produced invalid UTF-8: %q", out)
		}
		// Header block (everything before first blank line) must have every line starting with "> ".
		header, rest, ok := strings.Cut(out, "\n\n")
		if !ok {
			t.Fatalf("Format output missing blank line after header: %q", out)
		}
		for line := range strings.SplitSeq(header, "\n") {
			if !strings.HasPrefix(line, "> ") {
				t.Fatalf("header line escaped blockquote: %q\nfull header:\n%s", line, header)
			}
		}
		// Verdict must appear ONCE at the bottom (no duplicate from stripped trailing verdict!).
		if !strings.HasSuffix(rest, "\n\n**Verdict:** "+string(verdict)+".") {
			t.Fatalf("Format missing canonical bottom verdict: %q", rest)
		}
		if strings.Count(strings.ToLower(rest), "verdict") != 1 {
			t.Fatalf("Format left duplicate verdict line in body (trailer=%q):\n%s", trailer, rest)
		}
		// Default effort must never render "(default effort)".
		if strings.EqualFold(strings.TrimSpace(meta.ThoughtLevel), "default") && strings.Contains(header, "effort") {
			t.Fatalf("header rendered default thought level: %s", header)
		}
	})
}

func TestPropEscapeFragmentPathSafety(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		nSegs := rapid.IntRange(1, 4).Draw(t, "n_segs")
		segs := make([]string, nSegs)
		for i := range segs {
			segs[i] = rapid.StringMatching(`[a-zA-Z0-9 .#?<>()%_\-\[\]]{1,16}`).Draw(t, fmt.Sprintf("seg_%d", i))
		}
		rawPath := strings.Join(segs, "/")
		escaped := escapeFragmentPath(rawPath)

		// Must never contain characters that break angle-bracketed markdown links or URL fragments.
		if strings.ContainsAny(escaped, " <>#?\r\n\t") {
			t.Fatalf("escapeFragmentPath(%q) = %q contains unsafe fragment/link characters", rawPath, escaped)
		}
		// Preserves exact segment count and round-trips every segment via url.PathUnescape.
		outSegs := strings.Split(escaped, "/")
		if len(outSegs) != len(segs) {
			t.Fatalf("segment count changed: %q -> %q", rawPath, escaped)
		}
		for i := range segs {
			unesc, err := url.PathUnescape(outSegs[i])
			if err != nil || unesc != segs[i] {
				t.Fatalf("segment %d round-trip failed: orig=%q escaped=%q unesc=%q err=%v", i, segs[i], outSegs[i], unesc, err)
			}
		}
	})
}

func TestPropRenderWalkthrough(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		safe := genSafeMarkdownText(t, "wt_only")
		out, err := RenderWalkthrough(safe)
		if err != nil {
			t.Fatalf("RenderWalkthrough failed on safe markdown: %v", err)
		}
		if !strings.HasPrefix(out, "<details>\n<summary>Walkthrough</summary>\n\n") || !strings.HasSuffix(out, "\n\n</details>") {
			t.Fatalf("unexpected RenderWalkthrough wrapper: %q", out)
		}

		// Defect injection must fail.
		bad := rapid.SampledFrom([]string{
			"", "   ", safe + "\n<details>", safe + "\n**Verdict:** Do not merge", safe + "\n```\nunclosed",
		}).Draw(t, "bad_wt")
		if _, err := RenderWalkthrough(bad); err == nil {
			t.Fatalf("RenderWalkthrough accepted invalid input %q", bad)
		}
	})
}

func TestFormatStripsEmphasizedAndHeadingVerdictRegression(t *testing.T) {
	for _, trailer := range []string{
		"**Verdict**: Needs changes",
		"_Verdict_: Needs changes",
		"### Verdict: Needs changes",
		"### **Verdict**: Needs changes",
	} {
		out := Format("Review body.\n\n"+trailer, Meta{ModelID: "test", Verdict: VerdictDoNotMerge})
		if strings.Count(strings.ToLower(out), "verdict") != 1 {
			t.Fatalf("Format(%q) left duplicate verdict:\n%s", trailer, out)
		}
		if !strings.HasSuffix(out, "\n\n**Verdict:** Do not merge.") {
			t.Fatalf("Format(%q) missing final verdict:\n%s", trailer, out)
		}
	}
}

func TestFormatPlaceholderAndFailure(t *testing.T) {
	meta := Meta{
		ModelID:      "claude-sonnet-4-5",
		ThoughtLevel: "high",
		HeadOID:      "a1b2c3d4e5f60708",
		Verdict:      VerdictDoNotMerge, // must be ignored on placeholder/failure comments
	}

	phReview := FormatPlaceholder(meta, false)
	if !strings.Contains(phReview, "> Model: `claude-sonnet-4-5` (`high` effort).") {
		t.Fatalf("placeholder missing model header:\n%s", phReview)
	}
	if !strings.Contains(phReview, "> Commit: `a1b2c3d`.") {
		t.Fatalf("placeholder missing commit header:\n%s", phReview)
	}
	if !strings.Contains(phReview, "Reviewing commit `a1b2c3d`") {
		t.Fatalf("placeholder missing review notice:\n%s", phReview)
	}
	if strings.Contains(strings.ToLower(phReview), "verdict") {
		t.Fatalf("placeholder must not render a verdict:\n%s", phReview)
	}

	phWalkthrough := FormatPlaceholder(Meta{ModelID: "claude-sonnet-4-5"}, true)
	if !strings.Contains(phWalkthrough, "Generating walkthrough...") {
		t.Fatalf("walkthrough placeholder without commit mismatch:\n%s", phWalkthrough)
	}

	failReview := FormatFailure(meta, false, "timed out\nwith newline")
	if !strings.Contains(failReview, "Review did not complete (timed out with newline).") {
		t.Fatalf("failure review mismatch:\n%s", failReview)
	}
	if !strings.Contains(failReview, "Mention me with `review` to retry.") {
		t.Fatalf("failure review missing retry hint:\n%s", failReview)
	}
	if strings.Contains(strings.ToLower(failReview), "verdict") {
		t.Fatalf("failure must not render a verdict:\n%s", failReview)
	}

	failWalkthrough := FormatFailure(meta, true, "")
	if !strings.Contains(failWalkthrough, "Walkthrough did not complete. Mention me with `walkthrough` to retry.") {
		t.Fatalf("failure walkthrough mismatch:\n%s", failWalkthrough)
	}
}
