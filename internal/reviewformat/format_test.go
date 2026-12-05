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
		"> [!NOTE]",
		"> 🤖 **Automated review by [thimble](https://tangled.org/aly.codes/thimble), please verify findings**  ",
		"> Model: `gpt-6.2-sol` (`high` effort)  ",
		"> Commit: `8709255`",
		"",
		"## Findings",
		"",
		"- `cache.go:21`: missing mutex lock",
	}, "\n")
	if got != want {
		t.Fatalf("Format() mismatch:\ngot:\n%s\n\nwant:\n%s", got, want)
	}

	// Regression: multibyte UTF-8 HeadOID must truncate by rune count, not raw bytes.
	gotUTF8 := reviewformat.Format("ok", reviewformat.Meta{HeadOID: "ǅᾈःabcdef"})
	if !strings.Contains(gotUTF8, "> Commit: `ǅᾈःabcd`") {
		t.Fatalf("unexpected UTF-8 shortSHA output:\n%s", gotUTF8)
	}
}
