package markdown

import (
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"pgregory.net/rapid"
)

// Independent CommonMark fenced-code-block reference oracle implemented via
// regular expressions (sharing zero code with markdown.go).
var (
	reBacktickOpen = regexp.MustCompile(`^ {0,3}(` + "`" + `{3,})([^` + "`" + `]*)$`)
	reTildeOpen    = regexp.MustCompile(`^ {0,3}(~{3,})(.*)$`)
	reCloseLine    = regexp.MustCompile(`^ {0,3}(` + "`" + `{3,}|~{3,})[ \t]*$`)
)

type refFenceOracle struct {
	openChar byte
	openLen  int
}

func (o *refFenceOracle) inFence() bool {
	return o.openChar != 0
}

func (o *refFenceOracle) step(rawLine string) bool {
	line := strings.TrimRight(rawLine, "\r")
	if o.openChar != 0 {
		if m := reCloseLine.FindStringSubmatch(line); m != nil {
			run := m[1]
			if run[0] == o.openChar && len(run) >= o.openLen {
				o.openChar = 0
				o.openLen = 0
			}
		}
		return true
	}
	if m := reBacktickOpen.FindStringSubmatch(line); m != nil {
		o.openChar = '`'
		o.openLen = len(m[1])
		return true
	}
	if m := reTildeOpen.FindStringSubmatch(line); m != nil {
		o.openChar = '~'
		o.openLen = len(m[1])
		return true
	}
	return false
}

// Independent CommonMark §6.1 inline code span decoder for round-trip verification
// of InlineCodeSpan(s).
func refDecodeInlineCodeSpan(raw string) (string, bool) {
	if len(raw) < 2 || raw[0] != '`' {
		return "", false
	}
	openLen := 0
	for openLen < len(raw) && raw[openLen] == '`' {
		openLen++
	}
	i := openLen
	for i < len(raw) {
		if raw[i] != '`' {
			i++
			continue
		}
		start := i
		for i < len(raw) && raw[i] == '`' {
			i++
		}
		if i-start == openLen {
			// Must close at the exact end of the string for a single code span.
			if i != len(raw) {
				return "", false
			}
			inner := raw[openLen:start]
			if len(inner) >= 2 && inner[0] == ' ' && inner[len(inner)-1] == ' ' && strings.Trim(inner, " ") != "" {
				inner = inner[1 : len(inner)-1]
			}
			return inner, true
		}
	}
	return "", false
}

// Constructive generator producing rich Markdown lines: valid opening/closing
// fences (backticks & tildes, len 3..8, 0..3 spaces), near-misses (4+ spaces,
// len 1..2, backtick in backtick info string, trailing non-ws on close),
// nested fence patterns, inline code spans, and plain text.
func genMarkdownLine() *rapid.Generator[string] {
	infoRunes := rapid.RuneFrom([]rune("abcdefghijklmnopqrstuvwxyz0123456789 _-./:#"))
	textRunes := rapid.RuneFrom([]rune("abcdefghijklmnopqrstuvwxyz0123456789 \t`~!*()[]{}"))
	return rapid.Custom(func(t *rapid.T) string {
		kind := rapid.IntRange(0, 8).Draw(t, "line_kind")
		var line string
		switch kind {
		case 0: // valid backtick opening fence (0..3 spaces, 3..8 ticks, no ticks in info)
			indent := strings.Repeat(" ", rapid.IntRange(0, 3).Draw(t, "indent"))
			ticks := strings.Repeat("`", rapid.IntRange(3, 8).Draw(t, "ticks"))
			info := rapid.StringOfN(infoRunes, 0, 12, -1).Draw(t, "info")
			line = indent + ticks + info
		case 1: // valid tilde opening fence (0..3 spaces, 3..8 tildes, info may have ticks/tildes)
			indent := strings.Repeat(" ", rapid.IntRange(0, 3).Draw(t, "indent"))
			tildes := strings.Repeat("~", rapid.IntRange(3, 8).Draw(t, "tildes"))
			info := rapid.StringOfN(textRunes, 0, 12, -1).Draw(t, "info")
			line = indent + tildes + info
		case 2: // valid closing fence candidate (0..3 spaces, 3..8 chars, optional trailing spaces/tabs)
			indent := strings.Repeat(" ", rapid.IntRange(0, 3).Draw(t, "indent"))
			ch := rapid.SampledFrom([]string{"`", "~"}).Draw(t, "ch")
			run := strings.Repeat(ch, rapid.IntRange(3, 8).Draw(t, "run"))
			trail := rapid.StringOfN(rapid.SampledFrom([]rune{' ', '\t'}), 0, 3, -1).Draw(t, "trail")
			line = indent + run + trail
		case 3: // near-miss: 4..6 leading spaces before fence
			indent := strings.Repeat(" ", rapid.IntRange(4, 6).Draw(t, "indent"))
			ch := rapid.SampledFrom([]string{"`", "~"}).Draw(t, "ch")
			run := strings.Repeat(ch, rapid.IntRange(3, 6).Draw(t, "run"))
			line = indent + run
		case 4: // near-miss: backtick opening with backtick inside info string
			indent := strings.Repeat(" ", rapid.IntRange(0, 3).Draw(t, "indent"))
			ticks := strings.Repeat("`", rapid.IntRange(3, 6).Draw(t, "ticks"))
			info := rapid.StringOfN(infoRunes, 0, 5, -1).Draw(t, "info1") + "`" + rapid.StringOfN(infoRunes, 0, 5, -1).Draw(t, "info2")
			line = indent + ticks + info
		case 5: // near-miss: 1..2 backticks or tildes
			indent := strings.Repeat(" ", rapid.IntRange(0, 3).Draw(t, "indent"))
			ch := rapid.SampledFrom([]string{"`", "~"}).Draw(t, "ch")
			run := strings.Repeat(ch, rapid.IntRange(1, 2).Draw(t, "run"))
			rest := rapid.StringOfN(textRunes, 0, 10, -1).Draw(t, "rest")
			line = indent + run + rest
		case 6: // blank / whitespace-only line
			line = rapid.StringOfN(rapid.SampledFrom([]rune{' ', '\t'}), 0, 4, -1).Draw(t, "blank")
		case 7: // line with inline code span or stray backticks
			prefix := rapid.StringOfN(infoRunes, 0, 6, -1).Draw(t, "pre")
			n := rapid.IntRange(1, 4).Draw(t, "n")
			ticks := strings.Repeat("`", n)
			mid := rapid.StringOfN(infoRunes, 1, 8, -1).Draw(t, "mid")
			suffix := rapid.StringOfN(infoRunes, 0, 6, -1).Draw(t, "suf")
			if rapid.Bool().Draw(t, "closed") {
				line = prefix + ticks + mid + ticks + suffix
			} else {
				line = prefix + ticks + mid + suffix
			}
		case 8: // plain text
			line = rapid.StringOfN(textRunes, 0, 20, -1).Draw(t, "plain")
		}
		if rapid.Bool().Draw(t, "with_cr") {
			line += "\r"
		}
		return line
	})
}

// --- Properties ---

type fenceTrackerSM struct {
	sut   FenceTracker
	model refFenceOracle
}

func (sm *fenceTrackerSM) StepLine(t *rapid.T) {
	line := genMarkdownLine().Draw(t, "line")
	got := sm.sut.Step(line)
	want := sm.model.step(line)
	if got != want {
		t.Fatalf("Step(%q) = %v, want %v (inFence sut=%v model=%v)", line, got, want, sm.sut.InFence(), sm.model.inFence())
	}
}

func (sm *fenceTrackerSM) Check(t *rapid.T) {
	if sm.sut.InFence() != sm.model.inFence() {
		t.Fatalf("InFence() = %v, want %v", sm.sut.InFence(), sm.model.inFence())
	}
}

func TestPropFenceTracker_StateMachineOracle(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		sm := &fenceTrackerSM{}
		t.Repeat(rapid.StateMachineActions(sm))
	})
}

func TestPropHasUnclosedFence_DifferentialOracle(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		lines := rapid.SliceOfN(genMarkdownLine(), 0, 25).Draw(t, "lines")
		doc := strings.Join(lines, "\n")

		var oracle refFenceOracle
		for _, line := range lines {
			oracle.step(line)
		}
		if got := HasUnclosedFence(doc); got != oracle.inFence() {
			t.Fatalf("HasUnclosedFence(%q) = %v, want %v", doc, got, oracle.inFence())
		}
	})
}

func TestPropWrapFence_AlwaysClosedAndFullyStripped(t *testing.T) {
	infoRunes := rapid.RuneFrom([]rune("abcdefghijklmnopqrstuvwxyz0123456789 _-./:#~"))
	contentRunes := rapid.RuneFrom([]rune("abcdefghijklmnopqrstuvwxyz0123456789`~ \t\n\r!@#"))

	rapid.Check(t, func(t *rapid.T) {
		content := rapid.StringOfN(contentRunes, 0, 80, -1).Draw(t, "content")
		info := rapid.StringOfN(infoRunes, 0, 16, -1).Draw(t, "info")

		wrapped := WrapFence(content, info)

		// Must be properly closed according to both SUT and independent oracle.
		if HasUnclosedFence(wrapped) {
			t.Fatalf("WrapFence produced unclosed fence:\n%s", wrapped)
		}
		var oracle refFenceOracle
		wrappedLines := strings.Split(wrapped, "\n")
		for i, line := range wrappedLines {
			if !oracle.step(line) {
				t.Fatalf("line %d (%q) escaped fenced block in:\n%s", i, line, wrapped)
			}
		}
		if oracle.inFence() {
			t.Fatalf("independent oracle sees unclosed fence in:\n%s", wrapped)
		}

		// StripCode must strip every line of a wrapped fence block.
		stripped := StripCode(wrapped)
		if strings.Trim(stripped, "\n") != "" {
			t.Fatalf("StripCode(WrapFence(...)) leaked non-newline content: %q", stripped)
		}
		if strings.Count(stripped, "\n") != strings.Count(wrapped, "\n") {
			t.Fatalf("StripCode changed line count: got %d, want %d", strings.Count(stripped, "\n"), strings.Count(wrapped, "\n"))
		}
	})
}

func TestPropInlineCodeSpan_RoundTripAndStrip(t *testing.T) {
	// CommonMark §6.1 has no empty code span syntax, and normalizes line breaks
	// inside code spans to spaces; test all non-empty single-line UTF-8 strings.
	rapid.Check(t, func(t *rapid.T) {
		s := rapid.StringN(1, 64, -1).Filter(func(s string) bool {
			return !strings.ContainsAny(s, "\n\r")
		}).Draw(t, "s")

		span := InlineCodeSpan(s)
		decoded, ok := refDecodeInlineCodeSpan(span)
		if !ok {
			t.Fatalf("InlineCodeSpan(%q) -> %q failed CommonMark decode", s, span)
		}
		if decoded != s {
			t.Fatalf("InlineCodeSpan(%q) -> %q decoded as %q", s, span, decoded)
		}

		// When placed inside non-fence prose (leading text prevents fence parsing),
		// StripCode must strip the entire code span and preserve surrounding text.
		line := "BEFORE " + span + " AFTER"
		stripped := StripCode(line)
		if !strings.HasPrefix(stripped, "BEFORE ") || !strings.HasSuffix(stripped, " AFTER") {
			t.Fatalf("StripCode(%q) = %q did not preserve markers", line, stripped)
		}
		middle := strings.TrimSuffix(strings.TrimPrefix(stripped, "BEFORE "), " AFTER")
		if strings.Trim(middle, " ") != "" {
			t.Fatalf("StripCode(%q) leaked inline code content %q", line, middle)
		}
	})
}

func TestPropStripCode_ParagraphBoundaryAtFencedBlock(t *testing.T) {
	// CommonMark §4.5: a fenced code block interrupts a paragraph without a blank
	// line. An unmatched backtick run before a fenced code block must NOT match a
	// backtick inside the fenced block or corrupt subsequent prose outside the block.
	rapid.Check(t, func(t *rapid.T) {
		fenceChar := rapid.SampledFrom([]string{"`", "~"}).Draw(t, "fence_char")
		fenceLen := rapid.IntRange(3, 6).Draw(t, "fence_len")
		fence := strings.Repeat(fenceChar, fenceLen)
		tickLen := rapid.IntRange(1, 2).Draw(t, "tick_len")
		ticks := strings.Repeat("`", tickLen)

		// Prose before fence has an unmatched backtick run; fence body has a matching
		// backtick run; prose after fence has a marker that MUST survive StripCode.
		marker := "SURVIVING_MARKER_42"
		doc := strings.Join([]string{
			"prefix " + ticks + " stray",
			fence,
			"inside " + ticks + " code",
			fence,
			marker,
		}, "\n")

		got := StripCode(doc)
		gotLines := strings.Split(got, "\n")
		if len(gotLines) != 5 {
			t.Fatalf("StripCode changed line count: got %d lines", len(gotLines))
		}
		if gotLines[0] != "prefix "+ticks+" stray" {
			t.Fatalf("line 0 corrupted: got %q, want %q", gotLines[0], "prefix "+ticks+" stray")
		}
		if gotLines[1] != "" || gotLines[2] != "" || gotLines[3] != "" {
			t.Fatalf("fenced lines not stripped: %q", gotLines[1:4])
		}
		if gotLines[4] != marker {
			t.Fatalf("line after fence was swallowed/corrupted: got %q, want %q", gotLines[4], marker)
		}
	})
}

func TestPropStripCode_StructuralInvariants(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		lines := rapid.SliceOfN(genMarkdownLine(), 0, 20).Draw(t, "lines")
		doc := strings.Join(lines, "\n")

		got := StripCode(doc)

		// Exact newline count preserved.
		if strings.Count(got, "\n") != strings.Count(doc, "\n") {
			t.Fatalf("newline count changed: got %d, want %d", strings.Count(got, "\n"), strings.Count(doc, "\n"))
		}
		// Valid UTF-8 in -> valid UTF-8 out.
		if utf8.ValidString(doc) && !utf8.ValidString(got) {
			t.Fatalf("StripCode produced invalid UTF-8 from valid UTF-8 input")
		}
		// No trailing \r remains on any line.
		for i, l := range strings.Split(got, "\n") {
			if strings.HasSuffix(l, "\r") {
				t.Fatalf("line %d kept trailing CR: %q", i, l)
			}
		}
	})
}

// --- Native Go Fuzz Targets ---

func FuzzFenceTracker(f *testing.F) {
	seeds := []string{
		"",
		"plain text\nno fences",
		"```go\nfmt.Println(\"hi\")\n```\noutside",
		"   ~~~\n```nested```\n   ~~~   \t\nafter",
		"    ```\nindented 4 spaces is not a fence\n```",
		"```info`with`backtick\nnot a fence",
		"~~~info`with`backtick\nIS a tilde fence\n~~~",
		"````\n```\nstill inside\n````\noutside",
		"```\r\ncrlf\r\n```\r\n",
		"~~~\nunclosed",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, text string) {
		lines := strings.Split(text, "\n")
		var sut FenceTracker
		var oracle refFenceOracle

		for i, line := range lines {
			got := sut.Step(line)
			want := oracle.step(line)
			if got != want {
				t.Fatalf("line %d (%q): FenceTracker.Step = %v, oracle = %v", i, line, got, want)
			}
			if sut.InFence() != oracle.inFence() {
				t.Fatalf("line %d (%q): FenceTracker.InFence = %v, oracle = %v", i, line, sut.InFence(), oracle.inFence())
			}
		}
		if HasUnclosedFence(text) != oracle.inFence() {
			t.Fatalf("HasUnclosedFence = %v, oracle = %v", HasUnclosedFence(text), oracle.inFence())
		}
	})
}

func FuzzStripCode(f *testing.F) {
	seeds := []string{
		"",
		"hello `code` world",
		"hello `` `nested` `` world",
		"unmatched ` backtick\n```go\n`inside`\n```\nafter",
		"unmatched ` backtick\n~~~\n`inside`\n~~~\nafter",
		"multiline `start\nend` after",
		"paragraph `unclosed\n\nnext `paragraph`",
		"```\nline1\nline2\n```\nplain",
		"   ```\r\ncrlf\r\n   ```\r\n",
		"é `日本語` 🚀",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, text string) {
		got := StripCode(text)
		if strings.Count(got, "\n") != strings.Count(text, "\n") {
			t.Fatalf("StripCode changed newline count: %d -> %d", strings.Count(text, "\n"), strings.Count(got, "\n"))
		}
		if utf8.ValidString(text) && !utf8.ValidString(got) {
			t.Fatalf("StripCode broke UTF-8 validity")
		}
		// Any line inside a fenced code block (when not inside a multi-line inline span)
		// that has no backticks in the entire document must be completely empty.
		if !strings.Contains(text, "`") {
			var oracle refFenceOracle
			inLines := strings.Split(text, "\n")
			outLines := strings.Split(got, "\n")
			for i, line := range inLines {
				inFence := oracle.step(line)
				if inFence {
					if outLines[i] != "" {
						t.Fatalf("line %d in tilde fence leaked %q", i, outLines[i])
					}
				} else if outLines[i] != strings.TrimRight(line, "\r") {
					t.Fatalf("line %d outside fence altered: got %q, want %q", i, outLines[i], strings.TrimRight(line, "\r"))
				}
			}
		}
	})
}

func TestRegressionStripCode_UnmatchedBacktickBeforeFence(t *testing.T) {
	doc := "prefix ` stray\n```go\nfmt.Println(\"`\")\n```\n/thimble review"
	got := StripCode(doc)
	want := "prefix ` stray\n\n\n\n/thimble review"
	if got != want {
		t.Fatalf("StripCode:\ngot:  %q\nwant: %q", got, want)
	}
}
