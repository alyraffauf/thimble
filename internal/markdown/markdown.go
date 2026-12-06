package markdown

import "strings"

// FenceTracker tracks CommonMark fenced code block state across lines.
// Opening fences allow up to 3 leading spaces and 3+ backticks or tildes;
// backtick info strings may not contain backticks. Closing fences allow up
// to 3 leading spaces, at least as many of the opening fence character, and
// only optional trailing spaces or tabs.
type FenceTracker struct {
	openChar byte
	openLen  int
}

// InFence reports whether the tracker is currently inside an open fenced block.
func (f *FenceTracker) InFence() bool {
	return f.openChar != 0
}

// Step processes one line (with or without trailing \r) and reports whether
// the line is part of a fenced code block (including opening and closing fence
// lines).
func (f *FenceTracker) Step(line string) bool {
	trimmedRight := strings.TrimRight(line, "\r")
	if f.openChar != 0 {
		if isClosingFence(trimmedRight, f.openChar, f.openLen) {
			f.openChar = 0
			f.openLen = 0
		}
		return true
	}
	if ch, n, ok := parseOpeningFence(trimmedRight); ok {
		f.openChar = ch
		f.openLen = n
		return true
	}
	return false
}

// HasUnclosedFence reports whether text ends while still inside an open fenced
// code block.
func HasUnclosedFence(text string) bool {
	var ft FenceTracker
	for _, line := range strings.Split(text, "\n") {
		ft.Step(line)
	}
	return ft.InFence()
}

// WrapFence wraps content in a backtick fenced code block whose delimiter is
// strictly longer than any backtick run in content (minimum 3 backticks).
func WrapFence(content, info string) string {
	maxRun := maxBacktickRun(content)
	fenceLen := max(3, maxRun+1)
	fence := strings.Repeat("`", fenceLen)
	var b strings.Builder
	b.WriteString(fence)
	b.WriteString(info)
	b.WriteByte('\n')
	b.WriteString(content)
	if len(content) > 0 && !strings.HasSuffix(content, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString(fence)
	return b.String()
}

// InlineCodeSpan wraps s in a Markdown inline code span using a backtick
// delimiter strictly longer than any backtick run in s, padding with spaces
// when s starts or ends with a backtick or space.
func InlineCodeSpan(s string) string {
	fence := strings.Repeat("`", maxBacktickRun(s)+1)
	if len(s) > 0 && (s[0] == '`' || s[len(s)-1] == '`' || (s[0] == ' ' && s[len(s)-1] == ' ' && strings.Trim(s, " ") != "")) {
		return fence + " " + s + " " + fence
	}
	return fence + s + fence
}

// StripCode removes fenced code blocks and CommonMark inline code spans
// (including multi-backtick and multiline inline code spans) from text,
// replacing stripped content with spaces while preserving line breaks so
// line-oriented parsers keep exact line structure.
func StripCode(text string) string {
	lines := strings.Split(text, "\n")
	var ft FenceTracker
	var out strings.Builder
	out.Grow(len(text))

	// Track an inline code span across lines if opened with N backticks.
	inlineTicks := 0

	for li, rawLine := range lines {
		if li > 0 {
			out.WriteByte('\n')
		}
		line := strings.TrimRight(rawLine, "\r")

		// Inside a fenced block (only possible when not inside an inline span).
		if inlineTicks == 0 {
			if ft.Step(line) {
				continue
			}
		}

		// Scan the line for multi-backtick inline code spans.
		for i := 0; i < len(line); {
			if line[i] != '`' {
				if inlineTicks == 0 {
					out.WriteByte(line[i])
				} else {
					out.WriteByte(' ')
				}
				i++
				continue
			}
			runStart := i
			for i < len(line) && line[i] == '`' {
				i++
			}
			runLen := i - runStart
			if inlineTicks == 0 {
				// Only open an inline code span if a matching closing run of
				// exact length runLen exists later in the non-fenced text.
				if hasMatchingBacktickRun(lines, li, i, runLen) {
					inlineTicks = runLen
					out.WriteByte(' ')
				} else {
					out.WriteString(line[runStart:i])
				}
			} else if runLen == inlineTicks {
				inlineTicks = 0
				out.WriteByte(' ')
			} else {
				out.WriteByte(' ')
			}
		}
	}
	return out.String()
}

// hasMatchingBacktickRun checks whether an exact run of tickLen backticks
// occurs later in lines starting at (startLine, startCol), stopping at a blank
// line or opening fenced code block (CommonMark inline spans do not cross
// paragraph or fenced-block boundaries).
func hasMatchingBacktickRun(lines []string, startLine, startCol, tickLen int) bool {
	for li := startLine; li < len(lines); li++ {
		line := strings.TrimRight(lines[li], "\r")
		if li > startLine {
			if strings.TrimSpace(line) == "" {
				return false
			}
			if _, _, isFence := parseOpeningFence(line); isFence {
				return false
			}
		}
		col := 0
		if li == startLine {
			col = startCol
		}
		for col < len(line) {
			if line[col] != '`' {
				col++
				continue
			}
			runStart := col
			for col < len(line) && line[col] == '`' {
				col++
			}
			if col-runStart == tickLen {
				return true
			}
		}
	}
	return false
}

func parseOpeningFence(line string) (byte, int, bool) {
	i := skipIndent(line, 3)
	if i >= len(line) {
		return 0, 0, false
	}
	ch := line[i]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	j := i
	for j < len(line) && line[j] == ch {
		j++
	}
	n := j - i
	if n < 3 {
		return 0, 0, false
	}
	if ch == '`' && strings.ContainsRune(line[j:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func isClosingFence(line string, openChar byte, openLen int) bool {
	i := skipIndent(line, 3)
	if i >= len(line) || line[i] != openChar {
		return false
	}
	j := i
	for j < len(line) && line[j] == openChar {
		j++
	}
	if j-i < openLen {
		return false
	}
	for ; j < len(line); j++ {
		if line[j] != ' ' && line[j] != '\t' {
			return false
		}
	}
	return true
}

func skipIndent(line string, maxSpaces int) int {
	i := 0
	for i < len(line) && i < maxSpaces && line[i] == ' ' {
		i++
	}
	return i
}

func maxBacktickRun(s string) int {
	best, cur := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] == '`' {
			cur++
			if cur > best {
				best = cur
			}
		} else {
			cur = 0
		}
	}
	return best
}
