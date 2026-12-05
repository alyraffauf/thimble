package reviewformat

import (
	"fmt"
	"strings"

	"github.com/alyraffauf/thimble/internal/scope"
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

// ValidVerdicts lists the allowed review verdicts in descending severity order.
var ValidVerdicts = []string{
	string(VerdictDoNotMerge),
	string(VerdictNeedsChanges),
	string(VerdictMergeableWithFixes),
	string(VerdictMergeableAsIs),
}

// ParseVerdict validates a verdict string against ValidVerdicts.
func ParseVerdict(raw string) (Verdict, error) {
	v := strings.TrimSpace(raw)
	for _, allowed := range ValidVerdicts {
		if v == allowed {
			return Verdict(allowed), nil
		}
	}
	return "", fmt.Errorf("invalid verdict %q: must be one of %s", raw, strings.Join(ValidVerdicts, ", "))
}

// Meta carries deterministic bot, model, and commit provenance attached to
// every review comment posted by thimble.
type Meta struct {
	Trigger      scope.TriggerKind
	TriggerActor string
	ModelID      string
	ModelName    string
	ThoughtLevel string
	AgentName    string
	AgentVersion string
	HeadOID      string
	Verdict      Verdict
}

// Format wraps an agent-generated Markdown review body with a single note
// callout header containing bot disclosure, model, and commit provenance.
// When meta.Verdict is set to a valid Verdict, Format renders it outside all
// collapsible sections at the bottom as "**Verdict:** <choice>".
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
	if trimmed == "" {
		trimmed = "_No review findings reported._"
	}
	out := buildHeader(meta) + "\n\n" + trimmed
	if verdict != "" {
		out += "\n\n**Verdict:** " + string(verdict)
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
	plain := strings.TrimLeft(last, "*_ ")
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
	s = sanitizeInline(s)
	if !strings.Contains(s, "`") {
		return "`" + s + "`"
	}
	return "`` " + strings.ReplaceAll(s, "``", "` `") + " ``"
}
