package reviewformat

import (
	"fmt"
	"slices"
	"strings"

	"github.com/alyraffauf/thimble/internal/markdown"
)

const projectURL = "https://tangled.org/aly.codes/thimble"

// Verdict represents the final review decision rendered outside collapsible
// sections at the bottom of a full pull request review comment.
type Verdict string

const (
	VerdictDoNotMerge         Verdict = "Do not merge"
	VerdictNeedsChanges       Verdict = "Needs changes"
	VerdictMergeableWithFixes Verdict = "Mergeable with fixes"
	VerdictMergeableAsIs      Verdict = "Mergeable as-is"
)

var validVerdicts = []string{
	string(VerdictDoNotMerge),
	string(VerdictNeedsChanges),
	string(VerdictMergeableWithFixes),
	string(VerdictMergeableAsIs),
}

// ValidVerdicts returns a fresh copy of the allowed review verdicts in
// descending severity order.
func ValidVerdicts() []string {
	return slices.Clone(validVerdicts)
}

// ParseVerdict validates a verdict string against ValidVerdicts.
func ParseVerdict(raw string) (Verdict, error) {
	v := strings.TrimSpace(raw)
	for _, allowed := range validVerdicts {
		if v == allowed {
			return Verdict(allowed), nil
		}
	}
	return "", fmt.Errorf("invalid verdict %q: must be one of %s", raw, strings.Join(validVerdicts, ", "))
}

// Meta carries deterministic bot, model, and commit provenance attached to
// every review comment posted by thimble.
type Meta struct {
	ModelID      string
	ModelName    string
	ThoughtLevel string
	AgentName    string
	HeadOID      string
	Verdict      Verdict
}

// Format wraps an agent-generated Markdown review body with a blockquote
// advisory header containing bot disclosure, model, and commit provenance.
// When meta.Verdict is set to a valid Verdict, Format renders it outside all
// collapsible sections at the bottom as "**Verdict:** <choice>.".
func Format(body string, meta Meta) string {
	var verdict Verdict
	if strings.TrimSpace(string(meta.Verdict)) != "" {
		if parsed, err := ParseVerdict(string(meta.Verdict)); err == nil {
			verdict = parsed
		}
	}
	trimmed := strings.TrimSpace(body)
	if verdict != "" {
		trimmed = stripTrailingVerdictLine(trimmed)
	}
	return formatWithHeader(trimmed, meta, verdict)
}

// FormatStructured wraps a body already validated and rendered by RenderReview
// or RenderWalkthrough without reparsing the verdict or stripping legacy trailers.
func FormatStructured(renderedBody string, meta Meta) string {
	return formatWithHeader(strings.TrimSpace(renderedBody), meta, meta.Verdict)
}

// FormatPlaceholder renders the initial in-progress comment posted before a
// review or walkthrough completes, using the same provenance header that the
// final in-place edit will carry.
func FormatPlaceholder(meta Meta, walkthrough bool) string {
	shortHead := shortSHA(meta.HeadOID)
	var body string
	switch {
	case walkthrough && shortHead != "":
		body = fmt.Sprintf("_Generating walkthrough for commit %s... This comment will update in place when finished._", inlineCode(shortHead))
	case walkthrough:
		body = "_Generating walkthrough... This comment will update in place when finished._"
	case shortHead != "":
		body = fmt.Sprintf("_Reviewing commit %s... This comment will update in place when finished._", inlineCode(shortHead))
	default:
		body = "_Reviewing pull request... This comment will update in place when finished._"
	}
	return buildHeader(meta) + "\n\n" + body
}

// FormatFailure renders the terminal comment body written in place when a job
// that posted a placeholder fails before submitting its review or walkthrough.
func FormatFailure(meta Meta, walkthrough bool, reason string) string {
	subject := "Review"
	command := "review"
	if walkthrough {
		subject = "Walkthrough"
		command = "walkthrough"
	}
	cleanReason := sanitizeInline(reason)
	var body string
	if cleanReason != "" {
		body = fmt.Sprintf("_%s did not complete (%s). Mention me with %s to retry._", subject, cleanReason, inlineCode(command))
	} else {
		body = fmt.Sprintf("_%s did not complete. Mention me with %s to retry._", subject, inlineCode(command))
	}
	return buildHeader(meta) + "\n\n" + body
}

func formatWithHeader(body string, meta Meta, verdict Verdict) string {
	if body == "" {
		body = "_No review findings reported._"
	}
	out := buildHeader(meta) + "\n\n" + body
	if verdict != "" {
		out += "\n\n**Verdict:** " + string(verdict) + "."
	}
	return out
}

func stripTrailingVerdictLine(body string) string {
	lines := strings.Split(body, "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return ""
	}
	last := strings.TrimSpace(lines[len(lines)-1])
	noEmphasis := strings.NewReplacer("*", "", "_", "").Replace(last)
	plain := strings.TrimLeft(noEmphasis, "# ")
	if strings.HasPrefix(strings.ToLower(plain), "verdict:") {
		lines = lines[:len(lines)-1]
		for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
			lines = lines[:len(lines)-1]
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

func buildHeader(meta Meta) string {
	bodyLines := []string{
		fmt.Sprintf("> 🤖 **Automated review by [thimble](%s)**.", projectURL),
		"> Model: " + formatModel(meta) + ".",
	}
	if shortHead := shortSHA(meta.HeadOID); shortHead != "" {
		bodyLines = append(bodyLines, "> Commit: "+inlineCode(shortHead)+".")
	}
	// CommonMark collapses single newlines inside a blockquote into spaces;
	// two trailing spaces produce explicit hard line breaks between lines.
	return strings.Join(bodyLines, "  \n")
}

func formatModel(meta Meta) string {
	model := sanitizeInline(meta.ModelID)
	if model == "" {
		model = sanitizeInline(meta.ModelName)
	}
	if model == "" {
		return "unknown"
	}
	formatted := inlineCode(model)
	effort := sanitizeInline(meta.ThoughtLevel)
	if effort != "" && !strings.EqualFold(effort, "default") {
		formatted += " (" + inlineCode(effort) + " effort)"
	}
	return formatted
}

func shortSHA(oid string) string {
	oid = sanitizeInline(oid)
	runes := []rune(oid)
	if len(runes) > 7 {
		return string(runes[:7])
	}
	return oid
}

func sanitizeInline(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return strings.TrimSpace(s)
}

func inlineCode(s string) string {
	return markdown.InlineCodeSpan(sanitizeInline(s))
}
