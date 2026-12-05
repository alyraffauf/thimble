package reviewformat_test

import (
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/scope"
)

func TestFormatRendersNoteHeaderWithoutFooter(t *testing.T) {
	got := reviewformat.Format("## Findings\n\n- `cache.go:21`: missing mutex lock", reviewformat.Meta{
		Trigger:      scope.TriggerNewPR,
		ModelID:      "gpt-6.2-sol",
		ThoughtLevel: "high",
		HeadOID:      "870925557120ca0e55a986157b37a25cf7a0b24f",
	})

	want := strings.Join([]string{
		"> 🤖 **Automated review by [thimble](https://tangled.org/aly.codes/thimble)**.",
		"> Model: `gpt-6.2-sol` (`high` effort).",
		"> Commit: `8709255`.",
	}, "  \n") + "\n\n## Findings\n\n- `cache.go:21`: missing mutex lock"
	if got != want {
		t.Fatalf("Format() mismatch:\ngot:\n%s\n\nwant:\n%s", got, want)
	}

	// Regression: multibyte UTF-8 HeadOID must truncate by rune count, not raw bytes.
	gotUTF8 := reviewformat.Format("ok", reviewformat.Meta{HeadOID: "ǅᾈःabcdef"})
	if !strings.Contains(gotUTF8, "> Commit: `ǅᾈःabcd`.") {
		t.Fatalf("unexpected UTF-8 shortSHA output:\n%s", gotUTF8)
	}
}

func TestFormatVerdictAndParseVerdict(t *testing.T) {
	for _, raw := range reviewformat.ValidVerdicts {
		v, err := reviewformat.ParseVerdict(raw)
		if err != nil {
			t.Fatalf("ParseVerdict(%q) unexpected error: %v", raw, err)
		}
		if string(v) != raw {
			t.Fatalf("ParseVerdict(%q) = %q", raw, v)
		}
	}
	for _, bad := range []string{"", "Needs changes.", "Needs changes. extra text", "LGTM"} {
		if _, err := reviewformat.ParseVerdict(bad); err == nil {
			t.Fatalf("ParseVerdict(%q) expected error, got nil", bad)
		}
	}

	got := reviewformat.Format(
		"<details>\n<summary>Review (1 finding)</summary>\n\n- bug\n\n</details>\n\n**Verdict: Needs changes.** Extra explanation that should be stripped.",
		reviewformat.Meta{
			ModelID: "gpt-6.2-sol",
			Verdict: reviewformat.VerdictNeedsChanges,
		},
	)
	if !strings.HasSuffix(got, "</details>\n\n**Verdict:** Needs changes") {
		t.Fatalf("unexpected verdict formatting:\n%s", got)
	}
	if strings.Contains(got, "Extra explanation") {
		t.Fatalf("expected trailing verdict prose to be stripped:\n%s", got)
	}
}
