package reviewformat_test

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/scope"
	"pgregory.net/rapid"
)

func TestFormatInvariants(t *testing.T) {
	metaStr := rapid.OneOf(
		rapid.StringN(0, 32, -1),
		rapid.SampledFrom([]string{"line1\nline2", "bad\r\ninject", "foo`bar\n> quote"}),
	)

	rapid.Check(t, func(t *rapid.T) {
		body := rapid.String().Draw(t, "body")
		meta := reviewformat.Meta{
			Trigger:      rapid.SampledFrom([]scope.TriggerKind{scope.TriggerNone, scope.TriggerNewPR, scope.TriggerNewPatch, scope.TriggerMention}).Draw(t, "trigger"),
			TriggerActor: metaStr.Draw(t, "actor"),
			ModelID:      metaStr.Draw(t, "modelID"),
			ModelName:    metaStr.Draw(t, "modelName"),
			ThoughtLevel: rapid.SampledFrom([]string{"", "default", "DEFAULT", "low", "high", "high\ninject"}).Draw(t, "effort"),
			AgentName:    metaStr.Draw(t, "agent"),
			AgentVersion: metaStr.Draw(t, "version"),
			HeadOID:      metaStr.Draw(t, "headOID"),
		}

		out := reviewformat.Format(body, meta)

		if !utf8.ValidString(out) {
			t.Fatalf("Format produced invalid UTF-8 for HeadOID=%q body=%q", meta.HeadOID, body)
		}

		// Exact framing: single-line header + "\n\n" + body + "\n\n---\n" + single-line footer.
		header, rest, ok := strings.Cut(out, "\n\n")
		if !ok || strings.ContainsAny(header, "\r\n") || !strings.HasPrefix(header, "> **Automated ") {
			t.Fatalf("header malformed or multiline: %q", header)
		}
		idx := strings.LastIndex(rest, "\n\n---\n\n")
		if idx < 0 {
			t.Fatalf("missing footer separator in output:\n%s", out)
		}
		gotBody := rest[:idx]
		footer := rest[idx+len("\n\n---\n\n"):]

		if strings.ContainsAny(footer, "\r\n") {
			t.Fatalf("footer must be a single line (multiline metadata leaked): %q", footer)
		}
		if !strings.Contains(footer, "Posted by **thimble** (automated bot)") || !strings.Contains(footer, "Model: ") {
			t.Fatalf("footer line missing disclosure/model: %q", footer)
		}

		wantBody := strings.TrimSpace(body)
		if wantBody == "" {
			wantBody = "_No review findings reported._"
		}
		if gotBody != wantBody {
			t.Fatalf("body between header and footer mismatch:\n got: %q\nwant: %q", gotBody, wantBody)
		}
		if strings.EqualFold(strings.TrimSpace(meta.ThoughtLevel), "default") && strings.Contains(footer, "effort)") {
			t.Fatalf("default effort should be omitted from footer: %q", footer)
		}
	})
}
