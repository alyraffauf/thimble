package checks

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/scanner"
	"go/token"
	"io"
	"os"
	"path"
	"strings"

	toml "github.com/pelletier/go-toml/v2"
	yaml "go.yaml.in/yaml/v3"

	"github.com/alyraffauf/thimble/internal/gitcmd"
)

// jsoncNames are JSON files whose tools accept comments or trailing commas,
// so strict JSON parsing would report false syntax errors.
var jsoncNames = []string{"tsconfig", "jsconfig", "devcontainer", ".eslintrc", ".babelrc", "deno", "biome", "turbo"}

func syntaxCheckable(p string) bool {
	switch strings.ToLower(path.Ext(p)) {
	case ".go", ".toml", ".yaml", ".yml":
		return true
	case ".json":
		return !isJSONC(p)
	}
	return false
}

func isJSONC(p string) bool {
	if strings.HasPrefix(p, ".vscode/") || strings.Contains(p, "/.vscode/") || strings.HasPrefix(p, ".devcontainer/") {
		return true
	}
	base := strings.ToLower(path.Base(p))
	for _, n := range jsoncNames {
		if strings.HasPrefix(base, n) {
			return true
		}
	}
	return false
}

// runSyntaxChecks parses each changed Go, JSON, TOML, and YAML file. A parse
// error is reported only when the base version parsed (or the file is new),
// so files that were already broken stay quiet.
func runSyntaxChecks(ctx context.Context, root *os.Root, req Request, files []string) []Finding {
	var out []Finding
	for _, p := range files {
		if ctx.Err() != nil {
			break
		}
		content, err := readFromRoot(root, p)
		if err != nil {
			continue
		}
		f, bad := syntaxError(p, content)
		if !bad {
			continue
		}
		if base, ok := baseContent(ctx, req, p); ok {
			if _, baseBad := syntaxError(p, base); baseBad {
				continue
			}
		}
		out = append(out, f)
	}
	return out
}

// syntaxError parses content by file type and returns a finding for the
// first error.
func syntaxError(p string, content []byte) (Finding, bool) {
	f := Finding{Severity: "error", Path: p}
	switch strings.ToLower(path.Ext(p)) {
	case ".go":
		_, err := parser.ParseFile(token.NewFileSet(), p, content, parser.SkipObjectResolution)
		if err == nil {
			return f, false
		}
		f.Rule = "go-syntax"
		var list scanner.ErrorList
		if errors.As(err, &list) && len(list) > 0 {
			f.Line, f.Column, f.Message = list[0].Pos.Line, list[0].Pos.Column, list[0].Msg
		} else {
			f.Message = err.Error()
		}
	case ".json":
		var v json.RawMessage
		err := json.Unmarshal(content, &v)
		if err == nil {
			return f, false
		}
		f.Rule = "json-syntax"
		f.Message = err.Error()
		if se, ok := errors.AsType[*json.SyntaxError](err); ok {
			f.Line = lineAt(content, se.Offset)
		}
	case ".toml":
		var v map[string]any //nolint:forbidigo // arbitrary TOML document syntax validation
		err := toml.Unmarshal(content, &v)
		if err == nil {
			return f, false
		}
		f.Rule = "toml-syntax"
		f.Message = err.Error()
		if de, ok := errors.AsType[*toml.DecodeError](err); ok {
			f.Line, f.Column = de.Position()
		}
	case ".yaml", ".yml":
		// Templated YAML (Helm, Jinja) is not YAML until rendered.
		if bytes.Contains(content, []byte("{{")) || bytes.Contains(content, []byte("{%")) {
			return f, false
		}
		dec := yaml.NewDecoder(bytes.NewReader(content))
		for {
			var v yaml.Node
			err := dec.Decode(&v)
			if errors.Is(err, io.EOF) {
				return f, false
			}
			if err != nil {
				f.Rule = "yaml-syntax"
				f.Message = err.Error()
				break
			}
		}
	default:
		return f, false
	}
	return f, true
}

// baseContent reads p at the PR base. ok is false when the file is new or
// unreadable.
func baseContent(ctx context.Context, req Request, p string) ([]byte, bool) {
	if strings.TrimSpace(req.BaseOID) == "" {
		return nil, false
	}
	out, truncated, err := gitcmd.RunCapped(ctx, req.Dir, gitcmd.Env(), maxFileBytes, "cat-file", "blob", req.BaseOID+":"+p)
	if err != nil || truncated {
		return nil, false
	}
	return out, true
}

func lineAt(content []byte, offset int64) int {
	if offset < 0 || offset > int64(len(content)) {
		return 0
	}
	return bytes.Count(content[:offset], []byte{'\n'}) + 1
}

// runConflictMarkerCheck reports leftover merge conflict markers. A file must
// contain both an opening and a closing marker line, which keeps Markdown
// setext headings and similar "=======" lines from matching.
func runConflictMarkerCheck(ctx context.Context, root *os.Root, _ Request, files []string) []Finding {
	var out []Finding
	for _, p := range files {
		if ctx.Err() != nil {
			break
		}
		content, err := readFromRoot(root, p)
		if err != nil || bytes.IndexByte(content, 0) >= 0 {
			continue
		}
		if !bytes.Contains(content, []byte("<<<<<<< ")) || !bytes.Contains(content, []byte(">>>>>>> ")) {
			continue
		}
		for i, line := range strings.Split(string(content), "\n") {
			if strings.HasPrefix(line, "<<<<<<< ") {
				out = append(out, Finding{
					Rule:     "conflict-marker",
					Severity: "error",
					Path:     p,
					Line:     i + 1,
					Message:  fmt.Sprintf("Unresolved merge conflict marker %q.", strings.TrimRight(line, "\r")),
				})
			}
		}
	}
	return out
}
