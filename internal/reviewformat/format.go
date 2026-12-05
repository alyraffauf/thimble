package reviewformat

import (
	"fmt"
	"strings"

	"github.com/alyraffauf/thimble/internal/scope"
)

const projectURL = "https://tangled.org/aly.codes/thimble"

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
}

// Format wraps an agent-generated Markdown review body with a single note
// callout header containing bot disclosure, model, and commit provenance.
func Format(body string, meta Meta) string {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		trimmed = "_No review findings reported._"
	}
	return buildHeader(meta) + "\n\n" + trimmed
}

func buildHeader(meta Meta) string {
	bodyLines := []string{
		fmt.Sprintf("> 🤖 **Automated review by [thimble](%s), please verify findings**", projectURL),
		"> Model: " + formatModel(meta),
	}
	if shortHead := shortSHA(meta.HeadOID); shortHead != "" {
		bodyLines = append(bodyLines, "> Commit: "+inlineCode(shortHead))
	}
	// CommonMark collapses single newlines inside a blockquote into spaces;
	// two trailing spaces produce explicit hard line breaks between lines.
	return "> [!NOTE]\n" + strings.Join(bodyLines, "  \n")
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
