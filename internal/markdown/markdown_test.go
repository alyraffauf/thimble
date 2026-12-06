package markdown_test

import (
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/markdown"
)

func TestHasUnclosedFence(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want bool
	}{
		{"plain", "hello\nworld", false},
		{"closed_backticks", "```go\nfmt.Println()\n```", false},
		{"unclosed_backticks", "```go\nfmt.Println()", true},
		{"shorter_close_does_not_close", "````\n```\nstill code", true},
		{"trailing_text_does_not_close", "```\n``` extra\nstill code", true},
		{"tilde_closed_by_longer", "~~~\ncode\n~~~~", false},
		{"tilde_not_closed_by_backticks", "~~~\n```\nstill code", true},
		{"four_space_indent_not_fence", "    ```go\nnot a fence", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := markdown.HasUnclosedFence(tc.in); got != tc.want {
				t.Fatalf("HasUnclosedFence(%q) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

func TestStripCodeMultiBacktickAndMultiline(t *testing.T) {
	in := strings.Join([]string{
		"before ``code with ` and @bot review`` after",
		"```",
		"@bot review",
		"``` not closing",
		"@bot pause",
		"```",
		"``multiline",
		"@bot resume",
		"span`` real @bot review",
	}, "\n")

	stripped := markdown.StripCode(in)
	if strings.Contains(stripped, "@bot pause") {
		t.Fatalf("expected fenced @bot pause to be stripped: %q", stripped)
	}
	if strings.Contains(stripped, "@bot resume") {
		t.Fatalf("expected multiline inline code @bot resume to be stripped: %q", stripped)
	}
	if !strings.Contains(stripped, "real @bot review") {
		t.Fatalf("expected prose @bot review to remain: %q", stripped)
	}
	if strings.Count(stripped, "@bot review") != 1 {
		t.Fatalf("expected exactly one @bot review in prose, got %q", stripped)
	}
}

func TestWrapFenceAndInlineCodeSpan(t *testing.T) {
	wrapped := markdown.WrapFence("hello\n```\nworld", "md")
	if !strings.HasPrefix(wrapped, "````md\n") || !strings.HasSuffix(wrapped, "\n````") {
		t.Fatalf("unexpected WrapFence output: %q", wrapped)
	}
	if markdown.HasUnclosedFence(wrapped) {
		t.Fatalf("WrapFence produced unclosed fence: %q", wrapped)
	}

	span := markdown.InlineCodeSpan("a`b.go")
	if span != "``a`b.go``" {
		t.Fatalf("InlineCodeSpan = %q, want %q", span, "``a`b.go``")
	}
	edge := markdown.InlineCodeSpan("`lead.go`")
	if edge != "`` `lead.go` ``" {
		t.Fatalf("InlineCodeSpan edge = %q, want %q", edge, "`` `lead.go` ``")
	}
}
