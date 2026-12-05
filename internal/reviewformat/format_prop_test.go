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

		// Exact framing: blockquote advisory header + "\n\n" + trimmed body (no footer).
		header, gotBody, ok := strings.Cut(out, "\n\n")
		if !ok {
			t.Fatalf("missing header/body separator in output:\n%s", out)
		}

		headerLines := strings.Split(header, "\n")
		if len(headerLines) < 2 || len(headerLines) > 3 {
			t.Fatalf("expected 2 or 3 header lines, got %d:\n%s", len(headerLines), header)
		}
		if strings.Contains(header, "[!NOTE]") {
			t.Fatalf("header should not contain [!NOTE]:\n%s", header)
		}
		if !strings.Contains(headerLines[0], "[thimble](https://tangled.org/aly.codes/thimble)") {
			t.Fatalf("header line 0 missing Tangled repo link: %q", headerLines[0])
		}
		if !strings.HasPrefix(headerLines[1], "> Model: ") {
			t.Fatalf("header line 1 missing Model prefix: %q", headerLines[1])
		}
		if len(headerLines) == 3 && !strings.HasPrefix(headerLines[2], "> Commit: ") {
			t.Fatalf("header line 2 missing Commit prefix: %q", headerLines[2])
		}
		for i, line := range headerLines {
			if strings.ContainsRune(line, '\r') || !strings.HasPrefix(line, "> ") {
				t.Fatalf("header line %d broke blockquote framing: %q", i, line)
			}
			trimmedLine := line
			if i < len(headerLines)-1 {
				if !strings.HasSuffix(line, "  ") {
					t.Fatalf("header line %d missing Markdown hard line break: %q", i, line)
				}
				trimmedLine = strings.TrimSuffix(line, "  ")
			}
			if !strings.HasSuffix(trimmedLine, ".") {
				t.Fatalf("header line %d must end in a period: %q", i, line)
			}
		}

		wantBody := strings.TrimSpace(body)
		if wantBody == "" {
			wantBody = "_No review findings reported._"
		}
		if gotBody != wantBody {
			t.Fatalf("body mismatch:\n got: %q\nwant: %q", gotBody, wantBody)
		}
		if strings.EqualFold(strings.TrimSpace(meta.ThoughtLevel), "default") && strings.Contains(headerLines[1], "effort)") {
			t.Fatalf("default effort should be omitted from header: %q", headerLines[1])
		}
	})
}
