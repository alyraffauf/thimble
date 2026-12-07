package checks

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// TestPropUnifiedZeroDiffRoundTrip renders random per-file hunks the way
// `git diff -U0` prints them and checks the parser recovers exactly the
// added head-side ranges, including C-quoted paths and pure deletions.
func TestPropUnifiedZeroDiffRoundTrip(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		names := rapid.SliceOfNDistinct(
			rapid.SampledFrom([]string{"a.go", "dir/b.sh", "sp ace.py", "tab\there.nix", `quo"te.js`, "ünï.toml"}),
			1, 4, rapid.ID[string],
		).Draw(t, "files")
		want := map[string][]lineRange{}
		var b strings.Builder
		for _, name := range names {
			fmt.Fprintf(&b, "diff --git a/%s b/%s\nindex 1..2 100644\n--- a/%s\n+++ %s\n", name, name, name, gitQuote("b/"+name))
			want[name] = nil
			line := 1
			for range rapid.IntRange(0, 4).Draw(t, "hunks") {
				line += rapid.IntRange(0, 20).Draw(t, "gap")
				count := rapid.IntRange(0, 5).Draw(t, "count")
				oldCount := rapid.IntRange(0, 3).Draw(t, "oldCount")
				if count == 0 && oldCount == 0 {
					oldCount = 1
				}
				newSpec := strconv.Itoa(line)
				if count != 1 {
					newSpec += "," + strconv.Itoa(count)
				}
				fmt.Fprintf(&b, "@@ -%d,%d +%s @@ func ctx()\n", line, oldCount, newSpec)
				for range oldCount {
					b.WriteString("-old\n")
				}
				for range count {
					// Added lines that render like headers must not
					// confuse the parser.
					b.WriteString(rapid.SampledFrom([]string{"+++ b/evil\n", "+@@ -1 +999,9 @@\n", "+diff --git a/x b/x\n", "+code\n"}).Draw(t, "added"))
				}
				if count > 0 {
					want[name] = append(want[name], lineRange{line, line + count - 1})
					line += count
				}
			}
		}
		got := parseUnifiedZeroDiff([]byte(b.String()))
		if !got.complete {
			t.Fatalf("parse marked incomplete")
		}
		if len(got.files) != len(want) {
			t.Fatalf("files = %v, want %v", keys(got.files), keys(want))
		}
		for name, ranges := range want {
			if !slices.Equal(got.files[name], ranges) {
				t.Fatalf("%q ranges = %v, want %v", name, got.files[name], ranges)
			}
		}
	})
}

// gitQuote mimics git's default (core.quotePath=true) C-style quoting of
// diff header paths: control bytes, quotes, backslashes, and non-ASCII bytes
// force quoting, and non-ASCII bytes become octal escapes.
func gitQuote(p string) string {
	var b strings.Builder
	quoted := false
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '\t':
			b.WriteString(`\t`)
			quoted = true
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
			quoted = true
		case c < 0x20 || c >= 0x80:
			fmt.Fprintf(&b, `\%03o`, c)
			quoted = true
		default:
			b.WriteByte(c)
		}
	}
	if !quoted {
		return p
	}
	return `"` + b.String() + `"`
}

func keys(m map[string][]lineRange) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func TestFilterToChangedLines(t *testing.T) {
	set := changedLineSet{
		files: map[string][]lineRange{
			"a.sh":       {{10, 12}},
			"deleted.sh": nil,
		},
		complete: true,
	}
	findings := []Finding{
		{Path: "a.sh", Line: 11},             // on a changed line
		{Path: "a.sh", Line: 9, EndLine: 10}, // range overlaps a changed line
		{Path: "a.sh", Line: 3},              // untouched line
		{Path: "a.sh", Line: 0},              // whole-file finding
		{Path: "deleted.sh", Line: 1},        // file with only deletions
		{Path: "not-in-diff.sh", Line: 1},    // complete diff: not changed
	}
	kept, dropped := filterToChangedLines(findings, set, false)
	wantKept := []Finding{findings[0], findings[1], findings[3]}
	if !slices.Equal(kept, wantKept) || dropped != 3 {
		t.Fatalf("kept %+v dropped %d; want %+v dropped 3", kept, dropped, wantKept)
	}

	// An incomplete diff keeps findings in files it has no record of.
	set.complete = false
	kept, _ = filterToChangedLines(findings, set, false)
	if !slices.Contains(kept, findings[5]) {
		t.Fatalf("incomplete diff dropped a finding in an unknown file: %+v", kept)
	}

	// wholeFile analyzers keep everything.
	kept, dropped = filterToChangedLines(findings, set, true)
	if len(kept) != len(findings) || dropped != 0 {
		t.Fatalf("wholeFile kept %d dropped %d", len(kept), dropped)
	}
}
