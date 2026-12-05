package scope

import (
	"slices"
	"strings"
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
// top-level Markdown comment text while ignoring fenced code blocks, indented
// code blocks, and blockquotes.
//
// Only standalone single-word commands (`review`, `rereview`, `full`,
// `walkthrough`, `pause`, `resume`, with optional leading `/`) at the start of
// an unquoted line are recognized so freeform mentions, quotes, and prose never
// invoke the bot or LLM.
func ParseMentionCommand(text string, botHandles []string) MentionCommand {
	normalizedBots := make(map[string]struct{}, len(botHandles))
	for _, h := range botHandles {
		if nh := normalizeHandle(h); nh != "" {
			normalizedBots[nh] = struct{}{}
		}
	}

	var (
		inFence     bool
		fenceMarker byte
		fenceLen    int
	)
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		// Ignore indented code blocks (4+ spaces or leading tab) outside fences.
		if !inFence && isIndentedCode(line) {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if marker, n, ok := parseFence(trimmed); ok {
			if !inFence {
				inFence = true
				fenceMarker = marker
				fenceLen = n
			} else if marker == fenceMarker && n >= fenceLen && strings.TrimSpace(trimmed[n:]) == "" {
				inFence = false
				fenceMarker = 0
				fenceLen = 0
			}
			continue
		}
		if inFence || trimmed == "" {
			continue
		}
		// Never execute quoted directives (e.g. `> @thimble pause`).
		if strings.HasPrefix(trimmed, ">") {
			continue
		}

		rest, ok := leadingBotMention(trimmed, normalizedBots)
		if !ok {
			continue
		}
		if cmd := classifyDirective(rest); cmd != CommandNone {
			return cmd
		}
	}
	return CommandNone
}

func isIndentedCode(line string) bool {
	if strings.HasPrefix(line, "\t") {
		return true
	}
	spaces := 0
	for i := 0; i < len(line) && line[i] == ' '; i++ {
		spaces++
	}
	return spaces >= 4
}

func parseFence(trimmed string) (byte, int, bool) {
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	// Backtick fence info strings cannot contain backticks per CommonMark.
	if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

// leadingBotMention checks that line starts with a `@handle` token matching
// botHandles (or any `@handle` if botHandles is empty) and returns the
// remaining text on the line after stripping leading separator punctuation.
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
