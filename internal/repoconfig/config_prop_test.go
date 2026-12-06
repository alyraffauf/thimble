package repoconfig

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"pgregory.net/rapid"
)

// oracleClipUTF8 independently clips s to at most maxBytes without splitting
// multi-byte UTF-8 runes (does not call gitcmd.ClipUTF8).
func oracleClipUTF8(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		return "", len(s) > 0
	}
	if len(s) <= maxBytes {
		return s, false
	}
	cut := 0
	for i, r := range s {
		sz := utf8.RuneLen(r)
		if sz < 0 {
			sz = 1
		}
		if i+sz > maxBytes {
			break
		}
		cut = i + sz
	}
	return s[:cut], true
}

type generatedTOMLConfig struct {
	raw  []byte
	want Config
}

func genSafeInstructionText(t *rapid.T) string {
	// Include empty/whitespace, short ASCII, multi-byte UTF-8, and oversized >4096 byte text.
	kind := rapid.IntRange(0, 4).Draw(t, "instrKind")
	switch kind {
	case 0:
		return rapid.SampledFrom([]string{"", "   ", "\t\n "}).Draw(t, "blankInstr")
	case 1:
		return rapid.SampledFrom([]string{
			"Check error wrapping.",
			"  Verify SQL parameterization.  ",
			"Line 1\nLine 2\tindented",
			"Review 日本語 comments and 🦀 safety.",
		}).Draw(t, "shortInstr")
	case 2:
		// Build a string right around the 4096-byte boundary using multi-byte UTF-8.
		unit := rapid.SampledFrom([]string{"a", "é", "日", "🦀"}).Draw(t, "unit")
		targetBytes := rapid.IntRange(4088, 4120).Draw(t, "boundaryLen")
		reps := (targetBytes / len(unit)) + 1
		return "  " + strings.Repeat(unit, reps) + "  "
	case 3:
		// Well over 4096 bytes.
		return strings.Repeat("review carefully; ", 300)
	default:
		words := rapid.SliceOfN(rapid.SampledFrom([]string{"check", "auth", "lock", "diff", "utf8:é", "ok"}), 1, 10).Draw(t, "words")
		return strings.Join(words, " ")
	}
}

func genValidTOMLConfig(t *rapid.T) generatedTOMLConfig {
	nIgnore := rapid.IntRange(0, 6).Draw(t, "nIgnore")
	rawIgnores := make([]string, nIgnore)
	wantIgnores := make([]string, 0, nIgnore)
	for i := range rawIgnores {
		if rapid.IntRange(0, 4).Draw(t, "blankIgnore") == 0 {
			rawIgnores[i] = rapid.SampledFrom([]string{"", "   ", "\t"}).Draw(t, "ws")
			continue
		}
		pat := genValidGlobPattern(t, true)
		rawIgnores[i] = pat
		trimmed := strings.TrimSpace(pat)
		if trimmed != "" {
			wantIgnores = append(wantIgnores, trimmed)
		}
	}

	nRules := rapid.IntRange(0, 4).Draw(t, "nRules")
	rawRules := make([]PathInstruction, nRules)
	wantRules := make([]PathInstruction, 0, nRules)
	for i := range rawRules {
		var pat string
		if rapid.IntRange(0, 4).Draw(t, "blankRulePath") == 0 {
			pat = "  "
		} else {
			pat = genValidGlobPattern(t, true)
		}
		instr := genSafeInstructionText(t)
		rawRules[i] = PathInstruction{Path: pat, Instructions: instr}

		tp := strings.TrimSpace(pat)
		ti := strings.TrimSpace(instr)
		if tp != "" && ti != "" {
			if len(ti) > maxPathInstructionBytes {
				clipped, _ := oracleClipUTF8(ti, maxPathInstructionBytes)
				ti = clipped + "\n...[truncated]"
			}
			wantRules = append(wantRules, PathInstruction{Path: tp, Instructions: ti})
		}
	}

	var b strings.Builder
	if len(rawIgnores) > 0 {
		b.WriteString("ignore_paths = [\n")
		for _, p := range rawIgnores {
			fmt.Fprintf(&b, "  %s,\n", strconv.Quote(p))
		}
		b.WriteString("]\n")
	}
	for _, r := range rawRules {
		b.WriteString("\n[[path_instructions]]\n")
		fmt.Fprintf(&b, "path = %s\n", strconv.Quote(r.Path))
		fmt.Fprintf(&b, "instructions = %s\n", strconv.Quote(r.Instructions))
	}

	raw := []byte(b.String())
	if len(raw) > maxConfigFileBytes {
		// Keep valid configs strictly under the 64 KiB cap.
		return generatedTOMLConfig{
			raw:  []byte("ignore_paths = [\"*.lock\"]\n"),
			want: Config{IgnorePaths: []string{"*.lock"}, PathInstructions: []PathInstruction{}},
		}
	}
	return generatedTOMLConfig{
		raw: raw,
		want: Config{
			IgnorePaths:      wantIgnores,
			PathInstructions: wantRules,
		},
	}
}

func genSingleDefectTOML(t *rapid.T) []byte {
	base := genValidTOMLConfig(t)
	defect := rapid.IntRange(0, 5).Draw(t, "tomlDefect")
	switch defect {
	case 0:
		// Exceed maxConfigFileBytes by 1..512 bytes using valid TOML comments.
		extra := maxConfigFileBytes - len(base.raw) + rapid.IntRange(1, 512).Draw(t, "overBytes")
		pad := "\n# " + strings.Repeat("x", max(0, extra))
		return append(append([]byte(nil), base.raw...), []byte(pad)...)
	case 1:
		// Malformed TOML syntax.
		return append(append([]byte(nil), base.raw...), []byte("\nignore_paths = [\"unclosed\n")...)
	case 2:
		// Invalid glob in ignore_paths.
		bad := genSingleDefectGlobPattern(t)
		for strings.TrimSpace(bad) == "" {
			bad = "bad["
		}
		return []byte(fmt.Sprintf("ignore_paths = [%s]\n", strconv.Quote(bad)))
	case 3:
		// Invalid glob in path_instructions (with non-empty instructions so rule is not skipped).
		bad := genSingleDefectGlobPattern(t)
		for strings.TrimSpace(bad) == "" {
			bad = "dir/["
		}
		return []byte(fmt.Sprintf("[[path_instructions]]\npath = %s\ninstructions = \"check this\"\n", strconv.Quote(bad)))
	case 4:
		// Wrong type for ignore_paths (table instead of string slice).
		return []byte("[ignore_paths]\nfoo = \"bar\"\n")
	default:
		// Wrong type for path_instructions.
		return []byte("path_instructions = \"not-an-array\"\n")
	}
}

func TestPropParseConfigValidDifferential(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		tc := genValidTOMLConfig(t)
		got, err := ParseConfig(tc.raw)
		if err != nil {
			t.Fatalf("ParseConfig failed on valid TOML:\n%s\nerr: %v", string(tc.raw), err)
		}
		if !slices.Equal(got.IgnorePaths, tc.want.IgnorePaths) {
			t.Fatalf("IgnorePaths mismatch:\n got=%q\nwant=%q\nTOML:\n%s", got.IgnorePaths, tc.want.IgnorePaths, string(tc.raw))
		}
		if !slices.Equal(got.PathInstructions, tc.want.PathInstructions) {
			t.Fatalf("PathInstructions mismatch:\n got=%+v\nwant=%+v", got.PathInstructions, tc.want.PathInstructions)
		}

		// Every returned glob must compile cleanly, and instructions must stay bounded & valid UTF-8.
		for _, p := range got.IgnorePaths {
			if _, err := CompileGlob(p); err != nil {
				t.Fatalf("returned IgnorePath %q failed CompileGlob: %v", p, err)
			}
		}
		for _, r := range got.PathInstructions {
			if _, err := CompileGlob(r.Path); err != nil {
				t.Fatalf("returned rule path %q failed CompileGlob: %v", r.Path, err)
			}
			if !utf8.ValidString(r.Instructions) {
				t.Fatalf("rule instruction has invalid UTF-8 after clipping")
			}
			if len(r.Instructions) > maxPathInstructionBytes+len("\n...[truncated]") {
				t.Fatalf("rule instruction exceeded max truncated length: %d", len(r.Instructions))
			}
		}
	})
}

func TestPropParseConfigSingleDefectReject(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		bad := genSingleDefectTOML(t)
		if cfg, err := ParseConfig(bad); err == nil {
			t.Fatalf("ParseConfig unexpectedly succeeded on single-defect TOML (%d bytes): cfg=%+v", len(bad), cfg)
		}
	})
}

func TestParseConfigExactBoundaries(t *testing.T) {
	// Empty and whitespace-only configs yield zero Config without error.
	for _, raw := range [][]byte{nil, {}, []byte("   \n\t\r\n  ")} {
		cfg, err := ParseConfig(raw)
		if err != nil {
			t.Fatalf("ParseConfig(%q) unexpected error: %v", string(raw), err)
		}
		if len(cfg.IgnorePaths) != 0 || len(cfg.PathInstructions) != 0 {
			t.Fatalf("expected empty Config for whitespace input, got %+v", cfg)
		}
	}

	// Exact maxConfigFileBytes (65536) succeeds; 65537 fails.
	prefix := "ignore_paths = [\"*.go\"]\n# "
	exact := []byte(prefix + strings.Repeat("a", maxConfigFileBytes-len(prefix)))
	if len(exact) != maxConfigFileBytes {
		t.Fatalf("setup bug: len=%d", len(exact))
	}
	cfg, err := ParseConfig(exact)
	if err != nil {
		t.Fatalf("ParseConfig at exact limit failed: %v", err)
	}
	if !slices.Equal(cfg.IgnorePaths, []string{"*.go"}) {
		t.Fatalf("unexpected IgnorePaths at exact limit: %q", cfg.IgnorePaths)
	}
	over := append(exact, 'b')
	if _, err := ParseConfig(over); err == nil {
		t.Fatalf("ParseConfig at maxConfigFileBytes+1 should fail")
	}

	// Multi-byte UTF-8 instruction crossing 4096-byte boundary clips cleanly on rune boundary.
	// 1024 * 4 = 4096 bytes of '🦀' fits without truncation; 1025 * 4 = 4100 truncates to 1024 crabs + notice.
	exactEmoji := strings.Repeat("🦀", 1024)
	tomlExact := fmt.Sprintf("[[path_instructions]]\npath = \"*.go\"\ninstructions = %s\n", strconv.Quote(exactEmoji))
	cfgExact, err := ParseConfig([]byte(tomlExact))
	if err != nil {
		t.Fatalf("exact 4096-byte emoji instruction failed: %v", err)
	}
	if len(cfgExact.PathInstructions) != 1 || cfgExact.PathInstructions[0].Instructions != exactEmoji {
		t.Fatalf("exact 4096-byte emoji instruction should not be truncated")
	}

	overEmoji := "x" + exactEmoji // 4097 bytes; byte 4096 falls mid-rune of the 1024th crab!
	tomlOver := fmt.Sprintf("[[path_instructions]]\npath = \"*.go\"\ninstructions = %s\n", strconv.Quote(overEmoji))
	cfgOver, err := ParseConfig([]byte(tomlOver))
	if err != nil {
		t.Fatalf("4097-byte emoji instruction failed: %v", err)
	}
	gotInstr := cfgOver.PathInstructions[0].Instructions
	wantPrefix := "x" + strings.Repeat("🦀", 1023)
	if !utf8.ValidString(gotInstr) || gotInstr != wantPrefix+"\n...[truncated]" {
		t.Fatalf("unexpected clipped multi-byte instruction: len=%d validUTF8=%v suffix=%q",
			len(gotInstr), utf8.ValidString(gotInstr), gotInstr[max(0, len(gotInstr)-24):])
	}
}

// --- Native Go Fuzz Target ---

func FuzzParseRepoConfigTOML(f *testing.F) {
	seeds := []string{
		"",
		"   \n\t",
		"ignore_paths = [\"*.lock\", \"vendor/**\"]\n",
		"ignore_paths = [\".\"]\n",
		"ignore_paths = [\"bad[\"]\n",
		"[[path_instructions]]\npath = \"internal/**/*.go\"\ninstructions = \"Check concurrency.\"\n",
		"[[path_instructions]]\npath = \"  \"\ninstructions = \"ignored\"\n",
		"[[path_instructions]]\npath = \"*.go\"\ninstructions = \"   \"\n",
		"[ignore_paths]\na = 1\n",
		"not valid toml = [",
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		cfg, err := ParseConfig(raw)
		if len(raw) > maxConfigFileBytes {
			if err == nil {
				t.Fatalf("ParseConfig accepted %d bytes (> %d)", len(raw), maxConfigFileBytes)
			}
			return
		}
		if err != nil {
			return
		}
		for _, p := range cfg.IgnorePaths {
			if p == "" || p != strings.TrimSpace(p) {
				t.Fatalf("untrimmed or empty IgnorePath %q", p)
			}
			if _, cerr := CompileGlob(p); cerr != nil {
				t.Fatalf("accepted IgnorePath %q does not compile: %v", p, cerr)
			}
		}
		for _, r := range cfg.PathInstructions {
			if r.Path == "" || r.Path != strings.TrimSpace(r.Path) {
				t.Fatalf("untrimmed or empty rule path %q", r.Path)
			}
			if r.Instructions == "" {
				t.Fatalf("empty rule instructions accepted for %q", r.Path)
			}
			if _, cerr := CompileGlob(r.Path); cerr != nil {
				t.Fatalf("accepted rule path %q does not compile: %v", r.Path, cerr)
			}
			if len(r.Instructions) > maxPathInstructionBytes+len("\n...[truncated]") {
				t.Fatalf("rule instruction exceeded cap: %d", len(r.Instructions))
			}
			if utf8.Valid(raw) && !utf8.ValidString(r.Instructions) {
				t.Fatalf("valid UTF-8 TOML produced invalid UTF-8 instruction")
			}
		}
	})
}
