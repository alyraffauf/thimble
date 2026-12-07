package markdown

import (
	"bytes"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

// blockParser parses CommonMark block structure only. Inline code spans are
// found by maskInlineCode in linear time instead, because goldmark's inline
// code span parser rescans the rest of a paragraph for every unmatched
// backtick run.
var blockParser = parser.NewParser(parser.WithBlockParsers(parser.DefaultBlockParsers()...))

// prose is Markdown source split into lines, with each line's code status and
// a copy of the source in which inline code spans are blanked.
type prose struct {
	root       ast.Node
	masked     []byte // source with inline code span bytes replaced by spaces
	lineStarts []int  // byte offset of each line in the source
	codeLine   []bool // whether each line belongs to a code block
}

func parseProse(md string) *prose {
	src := []byte(md)
	p := &prose{
		root:       blockParser.Parse(text.NewReader(src)),
		masked:     bytes.Clone(src),
		lineStarts: []int{0},
	}
	for i, c := range src {
		if c == '\n' {
			p.lineStarts = append(p.lineStarts, i+1)
		}
	}
	p.codeLine = make([]bool, len(p.lineStarts))

	// Blocks in document order; a code block spans from its own start to the
	// start of the next block (covering fence lines, which goldmark does not
	// record, and an unclosed fence running to its container's end).
	var blocks []ast.Node
	_ = ast.Walk(p.root, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering && n.Type() == ast.TypeBlock && n != p.root && blockStart(n) >= 0 {
			blocks = append(blocks, n)
		}
		return ast.WalkContinue, nil
	})
	for i, n := range blocks {
		switch n.Kind() {
		case ast.KindCodeBlock, ast.KindFencedCodeBlock:
			endLine := len(p.codeLine)
			if i+1 < len(blocks) {
				endLine = p.lineOf(blockStart(blocks[i+1]))
			}
			for line := p.lineOf(blockStart(n)); line < endLine; line++ {
				p.codeLine[line] = true
			}
		case ast.KindHTMLBlock:
		default:
			if n.Lines().Len() > 0 {
				maskInlineCode(p.masked, n.Lines())
			}
		}
	}
	return p
}

// blockStart returns the source offset where block n starts, or -1.
func blockStart(n ast.Node) int {
	if pos := n.Pos(); pos >= 0 {
		return pos
	}
	if n.Lines().Len() > 0 {
		return n.Lines().At(0).Start
	}
	return -1
}

func (p *prose) lineOf(offset int) int {
	lo, hi := 0, len(p.lineStarts)
	for hi-lo > 1 {
		if mid := (lo + hi) / 2; p.lineStarts[mid] <= offset {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo
}

// line returns masked line i without its line ending.
func (p *prose) line(i int) string {
	end := len(p.masked)
	if i+1 < len(p.lineStarts) {
		end = p.lineStarts[i+1] - 1
	}
	return strings.TrimRight(string(p.masked[p.lineStarts[i]:end]), "\r")
}

// maskInlineCode blanks CommonMark inline code spans (backtick delimiters
// included) within one text block's lines, keeping line endings. A run opens a
// span only if a later run of the same length exists in the block; recording
// each length's last run up front keeps this linear.
func maskInlineCode(buf []byte, lines *text.Segments) {
	lastRun := make(map[int]int)
	for i := range lines.Len() {
		seg := lines.At(i)
		for j := seg.Start; j < seg.Stop; {
			if buf[j] != '`' {
				j++
				continue
			}
			start := j
			for j < seg.Stop && buf[j] == '`' {
				j++
			}
			lastRun[j-start] = start
		}
	}

	open := 0 // length of the run that opened the current span
	for i := range lines.Len() {
		seg := lines.At(i)
		for j := seg.Start; j < seg.Stop; {
			if buf[j] != '`' {
				if open > 0 {
					blank(buf, j, j+1)
				}
				j++
				continue
			}
			start := j
			for j < seg.Stop && buf[j] == '`' {
				j++
			}
			if n := j - start; open == 0 {
				if lastRun[n] <= start {
					continue // no closing run: literal backticks
				}
				open = n
			} else if n == open {
				open = 0
			}
			blank(buf, start, j)
		}
	}
}

func blank(buf []byte, from, to int) {
	for i := from; i < to; i++ {
		if buf[i] != '\n' && buf[i] != '\r' {
			buf[i] = ' '
		}
	}
}

// StripCode removes CommonMark code from text: every line of a fenced or
// indented code block (wherever it is nested, fence lines included) becomes
// empty, and inline code spans are replaced with spaces. Line count and the
// remaining text keep their positions, minus trailing carriage returns, so
// line-oriented scanners see only prose.
func StripCode(md string) string {
	p := parseProse(md)
	lines := make([]string, len(p.lineStarts))
	for i := range lines {
		if !p.codeLine[i] {
			lines[i] = p.line(i)
		}
	}
	return strings.Join(lines, "\n")
}

// TopLevelParagraphLines returns the full source lines (leading indentation
// included, line endings removed) of paragraphs that are direct children of
// the document, so text inside lists, block quotes (including lazy
// continuation lines), code blocks, HTML blocks, and headings is excluded.
// Inline code spans are replaced with spaces.
func TopLevelParagraphLines(md string) []string {
	p := parseProse(md)
	var out []string
	for n := p.root.FirstChild(); n != nil; n = n.NextSibling() {
		if n.Kind() != ast.KindParagraph {
			continue
		}
		for i := range n.Lines().Len() {
			out = append(out, p.line(p.lineOf(n.Lines().At(i).Start)))
		}
	}
	return out
}
