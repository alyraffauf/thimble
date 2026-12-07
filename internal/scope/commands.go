package scope

import (
	"slices"
	"strings"

	"github.com/alyraffauf/thimble/internal/markdown"
)

// MentionCommand identifies a recognized slash/keyword directive inside an
// `@mention` PR comment.
type MentionCommand string

const (
	CommandNone        MentionCommand = ""
	CommandReview      MentionCommand = "review"
	CommandWalkthrough MentionCommand = "walkthrough"
	CommandPause       MentionCommand = "pause"
	CommandResume      MentionCommand = "resume"
)

// ParseMentionCommand extracts a recognized `@bot <command>` directive from
// Markdown comment text. Only lines of top-level CommonMark paragraphs count,
// so code (fenced, indented, or inline, at any nesting), block quotes
// (including lazy continuation lines), lists, HTML blocks, and headings never
// carry a directive.
//
// Only standalone single-word commands (`review`, `rereview`, `full`,
// `walkthrough`, `pause`, `resume`, with optional leading `/`) filling a whole
// line indented at most three spaces are recognized, so freeform mentions,
// quotes, and prose never invoke the bot or LLM.
func ParseMentionCommand(text string, botHandles []string) MentionCommand {
	normalizedBots := make(map[string]struct{}, len(botHandles))
	for _, h := range botHandles {
		if nh := normalizeHandle(h); nh != "" {
			normalizedBots[nh] = struct{}{}
		}
	}

	for _, line := range markdown.TopLevelParagraphLines(text) {
		trimmed := strings.TrimLeft(line, " ")
		if len(line)-len(trimmed) > 3 {
			continue // paragraph continuation indented like code
		}
		rest, ok := leadingBotMention(strings.TrimRight(trimmed, " \t"), normalizedBots)
		if !ok {
			continue
		}
		if cmd := classifyDirective(rest); cmd != CommandNone {
			return cmd
		}
	}
	return CommandNone
}

func leadingBotMention(line string, botHandles map[string]struct{}) (string, bool) {
	if !strings.HasPrefix(line, "@") {
		return "", false
	}
	end := 1
	for end < len(line) && isHandleChar(line[end]) {
		end++
	}
	handle := strings.TrimRight(line[1:end], ".,:;!?")
	if handle == "" {
		return "", false
	}
	norm := normalizeHandle(handle)
	if len(botHandles) > 0 {
		if _, ok := botHandles[norm]; !ok {
			return "", false
		}
	}
	rest := line[end:]
	rest = strings.TrimLeft(rest, " \t:,-")
	return rest, true
}

func classifyDirective(rest string) MentionCommand {
	fields := strings.Fields(rest)
	if len(fields) != 1 {
		return CommandNone
	}
	first := strings.ToLower(strings.TrimPrefix(fields[0], "/"))
	first = strings.TrimRight(first, ".,:;!?")

	switch first {
	case "pause":
		return CommandPause
	case "resume":
		return CommandResume
	case "review", "rereview", "full":
		return CommandReview
	case "walkthrough":
		return CommandWalkthrough
	}
	return CommandNone
}

// MentionHandles returns the sorted list of normalized bot handles configured
// on this matcher.
func (m *Matcher) MentionHandles() []string {
	handles := make([]string, 0, len(m.cfg.MentionHandles))
	for h := range m.cfg.MentionHandles {
		handles = append(handles, h)
	}
	slices.Sort(handles)
	return handles
}
