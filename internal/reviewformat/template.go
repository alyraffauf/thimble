package reviewformat

import (
	"errors"
	"fmt"
	"strings"
)

// FindingCategory classifies the impact of a substantive review finding.
type FindingCategory string

const (
	CategoryBug         FindingCategory = "Bug"
	CategorySecurity    FindingCategory = "Security"
	CategoryConcurrency FindingCategory = "Concurrency"
	CategoryEdgeCase    FindingCategory = "Edge case"
	CategoryCorrectness FindingCategory = "Correctness"
)

// ValidFindingCategories lists the allowed finding impact categories.
var ValidFindingCategories = []string{
	string(CategoryBug),
	string(CategorySecurity),
	string(CategoryConcurrency),
	string(CategoryEdgeCase),
	string(CategoryCorrectness),
}

// ValidDiffSides lists the allowed Tangled diff anchor sides (R=head, L=base).
var ValidDiffSides = []string{"R", "L"}

// ParseFindingCategory validates a finding category against ValidFindingCategories.
func ParseFindingCategory(raw string) (FindingCategory, error) {
	v := strings.TrimSpace(raw)
	for _, allowed := range ValidFindingCategories {
		if v == allowed {
			return FindingCategory(allowed), nil
		}
	}
	return "", fmt.Errorf("invalid finding category %q: must be one of %s", raw, strings.Join(ValidFindingCategories, ", "))
}

// Finding represents a single substantive review finding.
type Finding struct {
	Category FindingCategory `json:"category"`
	File     string          `json:"file"`
	Line     int             `json:"line,omitempty"`
	EndLine  int             `json:"end_line,omitempty"`
	Side     string          `json:"side,omitempty"` // "R" (head, default) or "L" (base/deleted)
	Headline string          `json:"headline"`
	Details  string          `json:"details"`
}

// StructuredReview holds the strongly-validated sections of a full PR review.
type StructuredReview struct {
	Walkthrough      string    `json:"walkthrough,omitempty"`
	ReviewSummary    string    `json:"review_summary"`
	Findings         []Finding `json:"findings"`
	MinorSuggestions []string  `json:"minor_suggestions,omitempty"`
	Verdict          Verdict   `json:"verdict"`
}

// RenderOptions controls template validation and link generation.
type RenderOptions struct {
	RequireWalkthrough bool
	SkipWalkthrough    bool
	DiffBaseURL        string
}

// ValidateReview checks all fields and cross-field invariants of a StructuredReview.
func ValidateReview(rev StructuredReview, opts RenderOptions) error {
	if opts.RequireWalkthrough && opts.SkipWalkthrough {
		return errors.New("invalid render options: RequireWalkthrough and SkipWalkthrough cannot both be true")
	}

	verdict, err := ParseVerdict(string(rev.Verdict))
	if err != nil {
		return err
	}

	if opts.RequireWalkthrough {
		if strings.TrimSpace(rev.Walkthrough) == "" {
			return errors.New("walkthrough is required for this review")
		}
	}
	if !opts.SkipWalkthrough && strings.TrimSpace(rev.Walkthrough) != "" {
		if err := validateSectionMarkdown("walkthrough", rev.Walkthrough); err != nil {
			return err
		}
	}

	summary := strings.TrimSpace(rev.ReviewSummary)
	if summary == "" {
		return errors.New("review_summary is required and must not be empty")
	}
	if err := validateSectionMarkdown("review_summary", summary); err != nil {
		return err
	}

	for i, f := range rev.Findings {
		if _, err := ParseFindingCategory(string(f.Category)); err != nil {
			return fmt.Errorf("findings[%d]: %w", i, err)
		}
		if _, err := normalizeFindingFile(f.File); err != nil {
			return fmt.Errorf("findings[%d].file: %w", i, err)
		}
		if f.Line < 0 {
			return fmt.Errorf("findings[%d].line must be >= 0", i)
		}
		if f.EndLine < 0 {
			return fmt.Errorf("findings[%d].end_line must be >= 0", i)
		}
		if f.EndLine > 0 {
			if f.Line <= 0 {
				return fmt.Errorf("findings[%d].end_line requires line > 0", i)
			}
			if f.EndLine < f.Line {
				return fmt.Errorf("findings[%d].end_line (%d) must be >= line (%d)", i, f.EndLine, f.Line)
			}
		}
		side := strings.ToUpper(strings.TrimSpace(f.Side))
		if side != "" {
			if side != "R" && side != "L" {
				return fmt.Errorf("findings[%d].side %q: must be R or L", i, f.Side)
			}
			if f.Line <= 0 {
				return fmt.Errorf("findings[%d].side requires line > 0", i)
			}
		}
		headline := strings.TrimSpace(f.Headline)
		if headline == "" {
			return fmt.Errorf("findings[%d].headline is required", i)
		}
		if strings.ContainsAny(headline, "\r\n") {
			return fmt.Errorf("findings[%d].headline must be a single line", i)
		}
		if containsRawDetailsTag(headline) {
			return fmt.Errorf("findings[%d].headline must not contain raw <details> tags", i)
		}
		details := strings.TrimSpace(f.Details)
		if details == "" {
			return fmt.Errorf("findings[%d].details is required", i)
		}
		if err := validateSectionMarkdown(fmt.Sprintf("findings[%d].details", i), details); err != nil {
			return err
		}
	}

	for i, s := range rev.MinorSuggestions {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			return fmt.Errorf("minor_suggestions[%d] must not be empty", i)
		}
		if err := validateSectionMarkdown(fmt.Sprintf("minor_suggestions[%d]", i), trimmed); err != nil {
			return err
		}
	}

	if len(rev.Findings) > 0 && verdict == VerdictMergeableAsIs {
		return errors.New(`verdict cannot be "Mergeable as-is" when substantive findings are present; move non-blocking items to minor_suggestions or choose a stricter verdict`)
	}
	if len(rev.Findings) == 0 && verdict != VerdictMergeableAsIs {
		return fmt.Errorf("verdict %q requires at least one substantive finding in findings; otherwise choose %q", verdict, VerdictMergeableAsIs)
	}

	return nil
}

// RenderReview validates rev and renders the collapsible Markdown review body
// (without the bot header or bottom verdict line, which Format attaches).
func RenderReview(rev StructuredReview, opts RenderOptions) (string, error) {
	if err := ValidateReview(rev, opts); err != nil {
		return "", err
	}

	var sections []string

	if !opts.SkipWalkthrough {
		if wt := strings.TrimSpace(rev.Walkthrough); wt != "" {
			sections = append(sections, renderDetailsBlock("Walkthrough", wt))
		}
	}

	var reviewBody strings.Builder
	reviewBody.WriteString(strings.TrimSpace(rev.ReviewSummary))
	if len(rev.Findings) > 0 {
		diffBaseURL := strings.TrimSpace(opts.DiffBaseURL)
		reviewBody.WriteString("\n\n")
		for i, f := range rev.Findings {
			if i > 0 {
				reviewBody.WriteString("\n\n")
			}
			file, _ := normalizeFindingFile(f.File)
			loc := formatFindingLocation(file, f.Line, f.EndLine, f.Side, diffBaseURL)
			fmt.Fprintf(&reviewBody, "- **%s** (%s): %s\n\n%s",
				strings.TrimSpace(string(f.Category)),
				loc,
				strings.TrimSpace(f.Headline),
				indentListContinuation(strings.TrimSpace(f.Details)),
			)
		}
	}

	reviewTitle := fmt.Sprintf("Review (%d findings)", len(rev.Findings))
	if len(rev.Findings) == 1 {
		reviewTitle = "Review (1 finding)"
	}
	sections = append(sections, renderDetailsBlock(reviewTitle, reviewBody.String()))

	if len(rev.MinorSuggestions) > 0 {
		var minors strings.Builder
		for i, item := range rev.MinorSuggestions {
			if i > 0 {
				minors.WriteString("\n")
			}
			minors.WriteString(formatBulletItem(strings.TrimSpace(item)))
		}
		minorTitle := fmt.Sprintf("Minor suggestions (%d)", len(rev.MinorSuggestions))
		sections = append(sections, renderDetailsBlock(minorTitle, minors.String()))
	}

	return strings.Join(sections, "\n\n"), nil
}

// RenderWalkthrough validates walkthrough content and wraps it in a collapsed
// <details><summary>Walkthrough</summary> block.
func RenderWalkthrough(walkthrough string) (string, error) {
	trimmed := strings.TrimSpace(walkthrough)
	if trimmed == "" {
		return "", errors.New("walkthrough is required and must not be empty")
	}
	if err := validateSectionMarkdown("walkthrough", trimmed); err != nil {
		return "", err
	}
	return renderDetailsBlock("Walkthrough", trimmed), nil
}

func renderDetailsBlock(summary, content string) string {
	return fmt.Sprintf("<details>\n<summary>%s</summary>\n\n%s\n\n</details>", summary, strings.TrimSpace(content))
}

func formatFindingLocation(file string, line, endLine int, side, diffBaseURL string) string {
	display := file
	if line > 0 {
		if endLine > line {
			display = fmt.Sprintf("%s:%d-%d", file, line, endLine)
		} else {
			display = fmt.Sprintf("%s:%d", file, line)
		}
	}
	code := inlineCode(display)
	if diffBaseURL != "" && line > 0 {
		anchorSide := strings.ToUpper(strings.TrimSpace(side))
		if anchorSide == "" {
			anchorSide = "R"
		}
		return fmt.Sprintf("[%s](<%s#file-%s:%s%d>)", code, diffBaseURL, file, anchorSide, line)
	}
	return code
}

func normalizeFindingFile(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "./")
	if s == "" {
		return "", errors.New("must not be empty")
	}
	if strings.ContainsAny(s, "\r\n\t<>[]()") {
		return "", fmt.Errorf("invalid file path %q: must be a plain repo-relative path", raw)
	}
	if strings.HasPrefix(s, "/") || strings.Contains(s, "://") {
		return "", fmt.Errorf("invalid file path %q: must be a repo-relative path, not an absolute path or URL", raw)
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == ".." {
			return "", fmt.Errorf("invalid file path %q: parent traversal not allowed", raw)
		}
	}
	return s, nil
}

func validateSectionMarkdown(field, s string) error {
	if containsRawDetailsTag(s) {
		return fmt.Errorf("%s must not contain raw <details> or </details> tags; thimble wraps sections automatically", field)
	}
	if containsStandaloneVerdictLine(s) {
		return fmt.Errorf("%s must not contain a Verdict line; pass verdict via the structured verdict parameter", field)
	}
	return nil
}

// containsRawDetailsTag reports whether s contains <details or </details
// outside Markdown fenced code blocks.
func containsRawDetailsTag(s string) bool {
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(line)
		if ch, n := fencePrefix(trimmed); n >= 3 {
			if !inFence {
				inFence = true
				fenceChar = ch
				fenceLen = n
				continue
			}
			if ch == fenceChar && n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
				inFence = false
				fenceChar = 0
				fenceLen = 0
				continue
			}
		}
		if inFence {
			continue
		}
		lower := strings.ToLower(line)
		if strings.Contains(lower, "<details") || strings.Contains(lower, "</details") {
			return true
		}
	}
	return false
}

// containsStandaloneVerdictLine reports whether s contains a non-fenced line
// beginning with "Verdict:" (with optional Markdown emphasis).
func containsStandaloneVerdictLine(s string) bool {
	inFence := false
	fenceChar := byte(0)
	fenceLen := 0
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(line)
		if ch, n := fencePrefix(trimmed); n >= 3 {
			if !inFence {
				inFence = true
				fenceChar = ch
				fenceLen = n
				continue
			}
			if ch == fenceChar && n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
				inFence = false
				fenceChar = 0
				fenceLen = 0
				continue
			}
		}
		if inFence {
			continue
		}
		plain := strings.TrimLeft(trimmed, "*_# ")
		if strings.HasPrefix(strings.ToLower(plain), "verdict:") {
			return true
		}
	}
	return false
}

func fencePrefix(trimmed string) (byte, int) {
	if len(trimmed) < 3 {
		return 0, 0
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0
	}
	return ch, n
}

func indentListContinuation(s string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			lines[i] = ""
		} else {
			lines[i] = "  " + line
		}
	}
	return strings.Join(lines, "\n")
}

func formatBulletItem(s string) string {
	lines := strings.Split(s, "\n")
	lines[0] = "- " + lines[0]
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "" {
			lines[i] = ""
		} else {
			lines[i] = "  " + lines[i]
		}
	}
	return strings.Join(lines, "\n")
}
