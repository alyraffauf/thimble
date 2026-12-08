package checks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// analyzer describes one static analyzer. External analyzers set binary,
// args, and parse; in-process ones set builtin.
type analyzer struct {
	name string
	// match reports whether the analyzer applies to a repo-relative path.
	match func(p string) bool
	// wholeFile keeps findings anywhere in a changed file instead of only on
	// changed lines.
	wholeFile bool

	binary string
	// helpers are other binaries the analyzer runs itself (found via PATH).
	helpers []string
	args    func(l layout, files []string) []string
	parse   func(stdout []byte) ([]Finding, error)

	builtin func(ctx context.Context, root *os.Root, req Request, files []string) []Finding
}

func (a analyzer) selectFiles(files []string) []string {
	var out []string
	for _, f := range files {
		if a.match(f) {
			out = append(out, f)
		}
	}
	return out
}

// defaultAnalyzers is the fixed analyzer set. Each external tool reads only
// the scratch copy, runs with thimble's own config (never a repository's),
// and parses rather than executes the code it checks.
func defaultAnalyzers() []analyzer {
	return []analyzer{
		{
			name:    "gitleaks",
			match:   func(string) bool { return true },
			binary:  "gitleaks",
			args:    gitleaksArgs,
			parse:   parseGitleaks,
			helpers: nil,
		},
		{
			name:   "shellcheck",
			match:  hasExt(".sh", ".bash", ".ksh", ".bats"),
			binary: "shellcheck",
			args: func(_ layout, files []string) []string {
				// --norc ignores any .shellcheckrc; SC1091 only says a
				// sourced file outside the scratch copy was not followed.
				return append([]string{"--norc", "--format=json1", "--severity=info", "--exclude=SC1091", "--"}, files...)
			},
			parse: parseShellcheck,
		},
		{
			name:    "actionlint",
			match:   isGitHubWorkflow,
			binary:  "actionlint",
			helpers: []string{"shellcheck"},
			args: func(l layout, files []string) []string {
				return append([]string{"-no-color", "-format", "{{json .}}", "-config-file", filepath.Join(l.config, "actionlint.yaml")}, files...)
			},
			parse: parseActionlint,
		},
		{
			name:   "ruff",
			match:  hasExt(".py", ".pyi"),
			binary: "ruff",
			args: func(_ layout, files []string) []string {
				// --isolated ignores pyproject.toml/ruff.toml. The selection
				// is pyflakes, syntax/runtime errors, and bugbear: likely
				// bugs, not style.
				return append([]string{"check", "--isolated", "--no-cache", "--exit-zero", "--output-format=json", "--select=E4,E7,E9,F,B", "--"}, files...)
			},
			parse: parseRuff,
		},
		{
			name:   "biome",
			match:  hasExt(".js", ".jsx", ".mjs", ".cjs", ".ts", ".tsx", ".mts", ".cts"),
			binary: "biome",
			args: func(l layout, files []string) []string {
				return append([]string{"lint", "--config-path=" + l.config, "--reporter=json", "--colors=off", "--max-diagnostics=none", "--"}, files...)
			},
			parse: parseBiome,
		},
		{
			name:   "deadnix",
			match:  hasExt(".nix"),
			binary: "deadnix",
			args: func(_ layout, files []string) []string {
				// -L: unused callPackage-style pattern names are idiomatic.
				return append([]string{"--output-format=json", "--no-lambda-pattern-names", "--"}, files...)
			},
			parse: parseDeadnix,
		},
		{
			name:      "syntax",
			match:     syntaxCheckable,
			wholeFile: true,
			builtin:   runSyntaxChecks,
		},
		{
			name:      "conflict-markers",
			match:     func(string) bool { return true },
			wholeFile: false,
			builtin:   runConflictMarkerCheck,
		},
	}
}

// writeAnalyzerConfigs writes thimble-owned analyzer configs so tools never
// fall back to discovering one in the scratch copy.
func writeAnalyzerConfigs(dir string) error {
	files := map[string]string{
		"actionlint.yaml": "",
		"biome.json":      biomeConfig,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// biomeConfig keeps biome's recommended correctness, suspicious, and security
// rules and turns off groups and rules that are about style or opinion.
const biomeConfig = `{
  "vcs": {"enabled": false},
  "files": {"ignoreUnknown": true},
  "formatter": {"enabled": false},
  "assist": {"enabled": false},
  "linter": {
    "enabled": true,
    "rules": {
      "a11y": "off",
      "complexity": "off",
      "nursery": "off",
      "performance": "off",
      "style": "off",
      "suspicious": {"noExplicitAny": "off", "noDoubleEquals": "off"}
    }
  }
}
`

func gitleaksArgs(l layout, _ []string) []string {
	// Scan the whole scratch copy (only changed files). Inline
	// gitleaks:allow comments and .gitleaksignore files are ignored, and
	// matches are redacted so secrets never reach the prompt.
	return []string{
		"dir", "--no-banner", "--no-color", "--redact",
		"--report-format=json", "--report-path=-",
		"--ignore-gitleaks-allow", "--gitleaks-ignore-path=" + l.config,
		"--max-target-megabytes=1", "--exit-code=0", "--log-level=error",
		".",
	}
}

func hasExt(exts ...string) func(string) bool {
	return func(p string) bool {
		ext := strings.ToLower(path.Ext(p))
		return slices.Contains(exts, ext)
	}
}

func isGitHubWorkflow(p string) bool {
	dir, file := path.Split(p)
	return dir == ".github/workflows/" && hasExt(".yml", ".yaml")(file)
}

func lookPath(name string) (string, error) {
	p, err := exec.LookPath(name)
	if err != nil {
		return "", err
	}
	return filepath.Abs(p)
}

// decodeJSONStream decodes consecutive JSON values (newline-delimited or
// concatenated) from b into fn.
func decodeJSONStream[T any](b []byte, fn func(T)) error { //nolint:forbidigo // generic type constraint
	dec := json.NewDecoder(bytes.NewReader(b))
	for {
		var v T
		if err := dec.Decode(&v); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		fn(v)
	}
}

func parseShellcheck(b []byte) ([]Finding, error) {
	var out struct {
		Comments []struct {
			File    string `json:"file"`
			Line    int    `json:"line"`
			EndLine int    `json:"endLine"`
			Column  int    `json:"column"`
			Level   string `json:"level"`
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"comments"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	fs := make([]Finding, 0, len(out.Comments))
	for _, c := range out.Comments {
		if c.Level == "style" {
			continue
		}
		fs = append(fs, Finding{
			Rule:     "SC" + strconv.Itoa(c.Code),
			Severity: normalizeSeverity(c.Level),
			Path:     c.File,
			Line:     c.Line,
			EndLine:  c.EndLine,
			Column:   c.Column,
			Message:  c.Message,
		})
	}
	return fs, nil
}

func parseActionlint(b []byte) ([]Finding, error) {
	var out []struct {
		Message  string `json:"message"`
		Filepath string `json:"filepath"`
		Line     int    `json:"line"`
		Column   int    `json:"column"`
		Kind     string `json:"kind"`
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	fs := make([]Finding, 0, len(out))
	for _, e := range out {
		fs = append(fs, Finding{
			Rule:     e.Kind,
			Severity: "error",
			Path:     e.Filepath,
			Line:     e.Line,
			Column:   e.Column,
			Message:  e.Message,
		})
	}
	return fs, nil
}

func parseRuff(b []byte) ([]Finding, error) {
	var out []struct {
		Code     *string `json:"code"`
		Filename string  `json:"filename"`
		Message  string  `json:"message"`
		Location struct {
			Row    int `json:"row"`
			Column int `json:"column"`
		} `json:"location"`
		EndLocation struct {
			Row int `json:"row"`
		} `json:"end_location"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	fs := make([]Finding, 0, len(out))
	for _, d := range out {
		rule := "syntax-error"
		if d.Code != nil && *d.Code != "" {
			rule = *d.Code
		}
		fs = append(fs, Finding{
			Rule:     rule,
			Severity: "error",
			Path:     d.Filename,
			Line:     d.Location.Row,
			EndLine:  d.EndLocation.Row,
			Column:   d.Location.Column,
			Message:  d.Message,
		})
	}
	return fs, nil
}

func parseBiome(b []byte) ([]Finding, error) {
	var out struct {
		Diagnostics []struct {
			Severity string `json:"severity"`
			Message  string `json:"message"`
			Category string `json:"category"`
			Location struct {
				Path  string `json:"path"`
				Start struct {
					Line   int `json:"line"`
					Column int `json:"column"`
				} `json:"start"`
				End struct {
					Line int `json:"line"`
				} `json:"end"`
			} `json:"location"`
		} `json:"diagnostics"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	fs := make([]Finding, 0, len(out.Diagnostics))
	for _, d := range out.Diagnostics {
		fs = append(fs, Finding{
			Rule:     strings.TrimPrefix(d.Category, "lint/"),
			Severity: normalizeSeverity(d.Severity),
			Path:     d.Location.Path,
			Line:     d.Location.Start.Line,
			EndLine:  d.Location.End.Line,
			Column:   d.Location.Start.Column,
			Message:  d.Message,
		})
	}
	return fs, nil
}

func parseDeadnix(b []byte) ([]Finding, error) {
	type report struct {
		File    string `json:"file"`
		Results []struct {
			Line    int    `json:"line"`
			Column  int    `json:"column"`
			Message string `json:"message"`
		} `json:"results"`
	}
	var fs []Finding
	err := decodeJSONStream(b, func(r report) {
		for _, res := range r.Results {
			fs = append(fs, Finding{
				Rule:     "unused-binding",
				Severity: "warning",
				Path:     r.File,
				Line:     res.Line,
				Column:   res.Column,
				Message:  res.Message,
			})
		}
	})
	return fs, err
}

func parseGitleaks(b []byte) ([]Finding, error) {
	var out []struct {
		RuleID      string `json:"RuleID"`
		Description string `json:"Description"`
		File        string `json:"File"`
		StartLine   int    `json:"StartLine"`
		EndLine     int    `json:"EndLine"`
		StartColumn int    `json:"StartColumn"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("gitleaks report: %w", err)
	}
	fs := make([]Finding, 0, len(out))
	for _, l := range out {
		fs = append(fs, Finding{
			Rule:     l.RuleID,
			Severity: "error",
			Path:     l.File,
			Line:     l.StartLine,
			EndLine:  l.EndLine,
			Column:   l.StartColumn,
			Message:  "Possible secret: " + l.Description,
		})
	}
	return fs, nil
}

func normalizeSeverity(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "error", "deny", "fatal":
		return "error"
	case "warning", "warn":
		return "warning"
	default:
		return "info"
	}
}
