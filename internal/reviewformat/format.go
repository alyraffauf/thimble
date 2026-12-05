package reviewformat

import (
	"fmt"
	"strings"

	"github.com/alyraffauf/thimble/internal/scope"
)

const projectURL = "https://github.com/alyraffauf/thimble"

// Meta carries deterministic bot, model, harness, and commit provenance
// attached to every review comment posted by thimble.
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

// Format wraps an agent-generated Markdown review body with a consistent bot
// disclosure callout and a provenance footer reporting the exact active model
// and harness.
func Format(body string, meta Meta) string {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		trimmed = "_No review findings reported._"
	}

	var out strings.Builder
	out.WriteString(buildHeader(meta))
	out.WriteString("\n\n")
	out.WriteString(trimmed)
	out.WriteString("\n\n---\n\n")
	out.WriteString(buildFooter(meta))
	return out.String()
}

func buildHeader(meta Meta) string {
	shortHead := shortSHA(meta.HeadOID)
	switch meta.Trigger {
	case scope.TriggerNewPatch:
		if shortHead != "" {
			return fmt.Sprintf(
				"> **Automated re-review by [thimble](%s)** · AI bot review for patch %s; please verify findings.",
				projectURL, inlineCode(shortHead),
			)
		}
		return fmt.Sprintf(
			"> **Automated re-review by [thimble](%s)** · AI bot review for updated patch; please verify findings.",
			projectURL,
		)
	case scope.TriggerMention:
		actor := strings.TrimPrefix(strings.TrimSpace(meta.TriggerActor), "@")
		if actor != "" {
			return fmt.Sprintf(
				"> **Automated reply by [thimble](%s)** · AI bot reply to @%s; please verify findings.",
				projectURL, sanitizeInline(actor),
			)
		}
		return fmt.Sprintf(
			"> **Automated reply by [thimble](%s)** · AI bot reply; please verify findings.",
			projectURL,
		)
	default:
		return fmt.Sprintf(
			"> **Automated review by [thimble](%s)** · AI bot review; please verify findings.",
			projectURL,
		)
	}
}

func buildFooter(meta Meta) string {
	parts := []string{
		"Posted by **thimble** (automated bot)",
		"Model: " + formatModel(meta),
	}

	if harness := formatHarness(meta.AgentName, meta.AgentVersion); harness != "" {
		parts = append(parts, "Harness: "+inlineCode(harness))
	}
	if shortHead := shortSHA(meta.HeadOID); shortHead != "" {
		parts = append(parts, "Commit: "+inlineCode(shortHead))
	}

	return "_" + strings.Join(parts, " · ") + "_"
}

func formatModel(meta Meta) string {
	model := strings.TrimSpace(meta.ModelID)
	if model == "" {
		model = strings.TrimSpace(meta.ModelName)
	}
	if model == "" {
		return "unknown (harness default)"
	}
	formatted := inlineCode(model)
	effort := strings.TrimSpace(meta.ThoughtLevel)
	if effort != "" && !strings.EqualFold(effort, "default") {
		formatted += " (" + inlineCode(effort) + " effort)"
	}
	return formatted
}

func formatHarness(name, version string) string {
	name = sanitizeInline(name)
	version = sanitizeInline(version)
	switch {
	case name != "" && version != "":
		return name + " " + version
	case name != "":
		return name
	default:
		return ""
	}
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
