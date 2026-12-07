package scope

import (
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/lex/tangled"
)

func FuzzParseMentionCommand(f *testing.F) {
	f.Add("@thimble.bsky.social review", "thimble.bsky.social")
	f.Add("@THIMBLE.BSKY.SOCIAL /walkthrough!", "thimble.bsky.social")
	f.Add("```\n@thimble.bsky.social review\n```", "thimble.bsky.social")
	f.Add("~~~\n@thimble.bsky.social pause\n~~~", "thimble.bsky.social")
	f.Add("    @thimble.bsky.social resume", "thimble.bsky.social")
	f.Add("> @thimble.bsky.social review", "thimble.bsky.social")
	f.Add("`@thimble.bsky.social review`", "thimble.bsky.social")
	f.Add("@thimble.bsky.social: /full", "")
	f.Add("- ```\n  @thimble.bsky.social review\n  ```", "thimble.bsky.social")
	f.Add("> quoted\n@thimble.bsky.social review", "thimble.bsky.social")
	f.Add(" \t@thimble.bsky.social review", "thimble.bsky.social")
	f.Add("<!--\n@thimble.bsky.social review\n-->", "thimble.bsky.social")

	f.Fuzz(func(t *testing.T, text, botHandle string) {
		var bots []string
		if botHandle != "" {
			bots = []string{botHandle}
		}
		cmd := ParseMentionCommand(text, bots)
		switch cmd {
		case CommandNone, CommandReview, CommandWalkthrough, CommandPause, CommandResume:
		default:
			t.Fatalf("ParseMentionCommand returned unexpected command %q", cmd)
		}

		// Security invariant: wrapping arbitrary text inside a fence strictly longer
		// than any backtick run in text MUST suppress all commands.
		maxTicks := 0
		cur := 0
		for i := 0; i < len(text); i++ {
			if text[i] == '`' {
				cur++
				if cur > maxTicks {
					maxTicks = cur
				}
			} else {
				cur = 0
			}
		}
		fence := strings.Repeat("`", max(3, maxTicks+1))
		fenced := fence + "\n" + text + "\n" + fence
		if got := ParseMentionCommand(fenced, bots); got != CommandNone {
			t.Fatalf("command %q escaped fenced code block for text %q", got, text)
		}
	})
}

func FuzzExtractMentions(f *testing.F) {
	f.Add("hello @alice.bsky.social and `@bob.bsky.social`", "did:plc:abc", "alice.bsky.social")
	f.Add("email user@example.com and café@example.com", "", "")
	f.Add("🐵@bot.bsky.social —@other.tangled.org", "", "")
	f.Add("```\n@hidden.bsky.social\n```\n@visible.bsky.social", "", "")
	f.Add("``\n@multiline.code\n`` @outside.code", "", "")

	f.Fuzz(func(t *testing.T, text, facetDID, facetHandle string) {
		md := &tangled.MarkupMarkdown{Text: text}
		if facetDID != "" || facetHandle != "" {
			md.Mentions = []*tangled.MarkupMarkdown_Mentions_Elem{
				{
					MarkupMarkdown_MentionUser: &tangled.MarkupMarkdown_MentionUser{
						Did:    facetDID,
						Handle: facetHandle,
					},
				},
			}
		}
		dids, handles := ExtractMentions(md)

		// Uniqueness invariants.
		seenDID := make(map[string]struct{}, len(dids))
		for _, d := range dids {
			if d == "" {
				t.Fatalf("ExtractMentions returned empty DID")
			}
			if _, dup := seenDID[d]; dup {
				t.Fatalf("ExtractMentions returned duplicate DID %q", d)
			}
			seenDID[d] = struct{}{}
		}
		seenHandle := make(map[string]struct{}, len(handles))
		for _, h := range handles {
			if h == "" {
				t.Fatalf("ExtractMentions returned empty handle")
			}
			if h != strings.ToLower(h) {
				t.Fatalf("ExtractMentions returned non-lowercase handle %q", h)
			}
			if _, dup := seenHandle[h]; dup {
				t.Fatalf("ExtractMentions returned duplicate handle %q", h)
			}
			seenHandle[h] = struct{}{}
		}

		// Text-only extraction invariants.
		textHandles := ExtractTextHandles(text)
		for _, h := range textHandles {
			if !strings.Contains(h, ".") || strings.HasPrefix(h, "@") || h != strings.ToLower(h) {
				t.Fatalf("ExtractTextHandles returned invalid handle %q", h)
			}
		}

		// Fenced code suppression invariant.
		maxTicks := 0
		cur := 0
		for i := 0; i < len(text); i++ {
			if text[i] == '`' {
				cur++
				if cur > maxTicks {
					maxTicks = cur
				}
			} else {
				cur = 0
			}
		}
		fence := strings.Repeat("`", max(3, maxTicks+1))
		if escaped := ExtractTextHandles(fence + "\n" + text + "\n" + fence); len(escaped) != 0 {
			t.Fatalf("handles %v escaped fenced code block for text %q", escaped, text)
		}
	})
}
