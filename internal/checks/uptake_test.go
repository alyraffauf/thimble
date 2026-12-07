package checks

import (
	"testing"

	"pgregory.net/rapid"
)

func TestUptakeMatchesNearbyFindingsInTheSameFile(t *testing.T) {
	report := Report{Results: []ToolResult{
		{Tool: "ruff", Findings: []Finding{
			{Path: "app/main.py", Line: 10},
			{Path: "app/main.py", Line: 40, EndLine: 44},
			{Path: "app/other.py", Line: 10},
		}},
		{Tool: "gitleaks", Findings: []Finding{
			{Path: "app/main.py", Line: 11},
			// Line-less findings never match.
			{Path: "app/main.py"},
		}},
		{Tool: "biome", Findings: []Finding{{Path: "web/a.js", Line: 3}}},
	}}
	u := report.Uptake([]Location{
		{Path: "app/main.py", Line: 12},              // within 2 of 10, and of 11
		{Path: "app/main.py", Line: 36, EndLine: 38}, // 2 before the 40-44 range
		{Path: "web/a.js", Line: 6},                  // 3 away: too far
		{Path: "app/main.py"},                        // whole-file remark: ignored
		{Path: "app/missing.py", Line: 10},           // no finding in that file
		{Path: "", Line: 10},                         // no path: ignored
	})
	if u.Locations != 4 {
		t.Errorf("Locations = %d, want 4 line-anchored locations", u.Locations)
	}
	if u.Overlapping != 2 {
		t.Errorf("Overlapping = %d, want 2", u.Overlapping)
	}
	want := map[string]int{"ruff": 2, "gitleaks": 1}
	if len(u.Cited) != len(want) || u.Cited["ruff"] != 2 || u.Cited["gitleaks"] != 1 {
		t.Errorf("Cited = %v, want %v", u.Cited, want)
	}
}

// TestPropUptakeCountsStayWithinWhatWasCompared checks the bounds the
// dashboard ratios rely on: cited findings never exceed the findings shown,
// and overlapping locations never exceed the locations compared.
func TestPropUptakeCountsStayWithinWhatWasCompared(t *testing.T) {
	genPath := rapid.SampledFrom([]string{"", "a.go", "b.go"})
	rapid.Check(t, func(t *rapid.T) {
		var report Report
		shown := map[string]int{}
		for _, tool := range []string{"ruff", "biome"} {
			fs := rapid.SliceOf(rapid.Custom(func(t *rapid.T) Finding {
				return Finding{Path: genPath.Draw(t, "path"), Line: rapid.IntRange(-1, 30).Draw(t, "line"), EndLine: rapid.IntRange(-1, 30).Draw(t, "end")}
			})).Draw(t, tool)
			shown[tool] = len(fs)
			report.Results = append(report.Results, ToolResult{Tool: tool, Findings: fs})
		}
		locs := rapid.SliceOf(rapid.Custom(func(t *rapid.T) Location {
			return Location{Path: genPath.Draw(t, "path"), Line: rapid.IntRange(-1, 30).Draw(t, "line"), EndLine: rapid.IntRange(-1, 30).Draw(t, "end")}
		})).Draw(t, "locs")

		u := report.Uptake(locs)
		if u.Overlapping > u.Locations || u.Locations > len(locs) {
			t.Fatalf("overlapping %d of %d locations (%d given)", u.Overlapping, u.Locations, len(locs))
		}
		cited := 0
		for tool, n := range u.Cited {
			if n > shown[tool] {
				t.Fatalf("%s: %d cited of %d shown", tool, n, shown[tool])
			}
			cited += n
		}
		if (cited == 0) != (u.Overlapping == 0) {
			t.Fatalf("cited %d findings but %d overlapping locations", cited, u.Overlapping)
		}
		// A review that repeats every anchored finding's exact location cites
		// all of them.
		var echo []Location
		anchored := map[string]int{}
		for _, res := range report.Results {
			for _, f := range res.Findings {
				if f.Path != "" && f.Line > 0 {
					echo = append(echo, Location{Path: f.Path, Line: f.Line, EndLine: f.EndLine})
					anchored[res.Tool]++
				}
			}
		}
		e := report.Uptake(echo)
		for tool, n := range anchored {
			if e.Cited[tool] != n {
				t.Fatalf("echoed review cites %d of %d %s findings", e.Cited[tool], n, tool)
			}
		}
	})
}
