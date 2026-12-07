package checks

import (
	"testing"
)

// The fixtures are trimmed real outputs from the pinned tool versions, so a
// format change upstream shows up here instead of as silently empty reports.

func TestParseShellcheckDropsStyle(t *testing.T) {
	out := []byte(`{"comments":[` +
		`{"file":"a.sh","line":2,"endLine":2,"column":8,"endColumn":11,"level":"warning","code":2115,"message":"Use \"${var:?}\" to ensure this never expands to / .","fix":null},` +
		`{"file":"a.sh","line":3,"endLine":3,"column":4,"endColumn":8,"level":"info","code":2086,"message":"Double quote to prevent globbing and word splitting.","fix":null},` +
		`{"file":"a.sh","line":4,"endLine":4,"column":6,"endColumn":12,"level":"style","code":2006,"message":"Use $(...) notation instead of legacy backticks.","fix":null}]}`)
	got, err := parseShellcheck(out)
	if err != nil {
		t.Fatal(err)
	}
	want := []Finding{
		{Rule: "SC2115", Severity: "warning", Path: "a.sh", Line: 2, EndLine: 2, Column: 8, Message: `Use "${var:?}" to ensure this never expands to / .`},
		{Rule: "SC2086", Severity: "info", Path: "a.sh", Line: 3, EndLine: 3, Column: 4, Message: "Double quote to prevent globbing and word splitting."},
	}
	assertFindings(t, got, want)
}

func TestParseActionlint(t *testing.T) {
	out := []byte(`[{"message":"\"github.event.issue.title\" is potentially untrusted.","filepath":".github/workflows/ci.yml","line":6,"column":23,"kind":"expression","snippet":"x","end_column":46}]`)
	got, err := parseActionlint(out)
	if err != nil {
		t.Fatal(err)
	}
	assertFindings(t, got, []Finding{{Rule: "expression", Severity: "error", Path: ".github/workflows/ci.yml", Line: 6, Column: 23, Message: `"github.event.issue.title" is potentially untrusted.`}})

	// A clean run prints nothing.
	if got, err := parseActionlint(nil); err != nil || len(got) != 0 {
		t.Fatalf("empty output: got %v, %v", got, err)
	}
}

func TestParseRuff(t *testing.T) {
	out := []byte(`[
  {"cell":null,"code":"F821","end_location":{"column":26,"row":4},"filename":"/tmp/x/src/a.py","fix":null,"location":{"column":12,"row":4},"message":"Undefined name ` + "`undefined_name`" + `","name":"undefined-name","noqa_row":4,"severity":"error","url":"u"},
  {"cell":null,"code":null,"end_location":{"column":1,"row":9},"filename":"/tmp/x/src/b.py","fix":null,"location":{"column":1,"row":9},"message":"SyntaxError: Expected an expression","severity":"error"}
]`)
	got, err := parseRuff(out)
	if err != nil {
		t.Fatal(err)
	}
	assertFindings(t, got, []Finding{
		{Rule: "F821", Severity: "error", Path: "/tmp/x/src/a.py", Line: 4, EndLine: 4, Column: 12, Message: "Undefined name `undefined_name`"},
		{Rule: "syntax-error", Severity: "error", Path: "/tmp/x/src/b.py", Line: 9, EndLine: 9, Column: 1, Message: "SyntaxError: Expected an expression"},
	})
}

func TestParseBiome(t *testing.T) {
	out := []byte(`{"summary":{"changed":0,"unchanged":1,"errors":1,"warnings":1},"diagnostics":[` +
		`{"severity":"warning","message":"This function f is unused.","category":"lint/correctness/noUnusedVariables","location":{"path":"a.js","start":{"line":3,"column":10},"end":{"line":3,"column":11}},"advices":[]},` +
		`{"severity":"error","message":"Use the Number.isNaN function to compare with NaN.","category":"lint/correctness/useIsNan","location":{"path":"web/b.ts","start":{"line":2,"column":36},"end":{"line":2,"column":45}},"advices":[]}],"command":"lint"}`)
	got, err := parseBiome(out)
	if err != nil {
		t.Fatal(err)
	}
	assertFindings(t, got, []Finding{
		{Rule: "correctness/noUnusedVariables", Severity: "warning", Path: "a.js", Line: 3, EndLine: 3, Column: 10, Message: "This function f is unused."},
		{Rule: "correctness/useIsNan", Severity: "error", Path: "web/b.ts", Line: 2, EndLine: 2, Column: 36, Message: "Use the Number.isNaN function to compare with NaN."},
	})
}

func TestParseDeadnixStream(t *testing.T) {
	out := []byte(`{"file":"nix/a.nix","results":[{"column":5,"endColumn":11,"line":2,"message":"Unused let binding: unused"}]}
{"file":"nix/b.nix","results":[{"column":9,"endColumn":12,"line":1,"message":"Unused lambda argument: x"}]}
`)
	got, err := parseDeadnix(out)
	if err != nil {
		t.Fatal(err)
	}
	assertFindings(t, got, []Finding{
		{Rule: "unused-binding", Severity: "warning", Path: "nix/a.nix", Line: 2, Column: 5, Message: "Unused let binding: unused"},
		{Rule: "unused-binding", Severity: "warning", Path: "nix/b.nix", Line: 1, Column: 9, Message: "Unused lambda argument: x"},
	})
}

func TestParseGitleaksNeverCarriesTheSecret(t *testing.T) {
	out := []byte(`[{"RuleID":"github-pat","Description":"Uncovered a GitHub Personal Access Token.","StartLine":2,"EndLine":2,"StartColumn":12,"EndColumn":51,"Match":"REDACTED","Secret":"REDACTED","File":"secrets.txt","Fingerprint":"secrets.txt:github-pat:2"}]`)
	got, err := parseGitleaks(out)
	if err != nil {
		t.Fatal(err)
	}
	assertFindings(t, got, []Finding{{Rule: "github-pat", Severity: "error", Path: "secrets.txt", Line: 2, EndLine: 2, Column: 12, Message: "Possible secret: Uncovered a GitHub Personal Access Token."}})
}

func TestParsersRejectGarbage(t *testing.T) {
	for name, parse := range map[string]func([]byte) ([]Finding, error){
		"shellcheck": parseShellcheck, "actionlint": parseActionlint, "ruff": parseRuff,
		"biome": parseBiome, "deadnix": parseDeadnix, "gitleaks": parseGitleaks,
	} {
		if _, err := parse([]byte("error: something broke\n")); err == nil {
			t.Errorf("%s accepted non-JSON output", name)
		}
	}
}

func TestNormalizeFindingPath(t *testing.T) {
	src := "/tmp/thimble-checks-1/src"
	cases := map[string]string{
		"/tmp/thimble-checks-1/src/pkg/a.py": "pkg/a.py",
		"./scripts/x.sh":                     "scripts/x.sh",
		"nix/a.nix":                          "nix/a.nix",
		"/etc/passwd":                        "",
		"../escape.sh":                       "",
		".":                                  "",
	}
	for in, want := range cases {
		if got := normalizeFindingPath(in, src); got != want {
			t.Errorf("normalizeFindingPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func assertFindings(t *testing.T, got, want []Finding) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d findings, want %d:\n got: %+v\nwant: %+v", len(got), len(want), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("finding %d:\n got: %+v\nwant: %+v", i, got[i], want[i])
		}
	}
}
