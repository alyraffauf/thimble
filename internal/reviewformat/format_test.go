package reviewformat_test

import (
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/scope"
)

func TestFormatRendersDisclosureAndMetadataFooter(t *testing.T) {
	got := reviewformat.Format("## Findings\n\n- `cache.go:21`: missing mutex lock", reviewformat.Meta{
		Trigger:      scope.TriggerNewPR,
		ModelID:      "opencode/subq-savant-1.4-free",
		ModelName:    "OpenCode / SubQ Savant 1.4 Free",
		ThoughtLevel: "high",
		AgentName:    "OpenCode",
		AgentVersion: "2.4.4",
		HeadOID:      "870925557120ca0e55a986157b37a25cf7a0b24f",
	})

	for _, want := range []string{
		"> **Automated review by [thimble](https://github.com/alyraffauf/thimble)**",
		"AI bot review",
		"## Findings",
		"Posted by **thimble** (automated bot)",
		"Model: `opencode/subq-savant-1.4-free` (`high` effort)",
		"Harness: `OpenCode 2.4.4`",
		"Commit: `8709255`",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("formatted review missing %q:\n%s", want, got)
		}
	}

	// Regression: multibyte UTF-8 HeadOID must truncate by rune count, not raw bytes.
	gotUTF8 := reviewformat.Format("ok", reviewformat.Meta{HeadOID: "ǅᾈःabcdef"})
	if !strings.Contains(gotUTF8, "Commit: `ǅᾈःabcd`") {
		t.Fatalf("unexpected UTF-8 shortSHA output:\n%s", gotUTF8)
	}
}
