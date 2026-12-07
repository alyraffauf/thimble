package repoconfig

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"pgregory.net/rapid"
)

// --- Independent Differential Oracles (zero production helpers shared) ---

// oracleCleanPath is an independent POSIX path normalizer matching git-style
// slash-separated paths without calling path.Clean or cleanGitPath.
func oracleCleanPath(p string) string {
	if p == "" {
		return ""
	}
	rooted := p[0] == '/'
	var stack []string
	for _, tok := range strings.Split(p, "/") {
		switch tok {
		case "", ".":
			continue
		case "..":
			if len(stack) > 0 && stack[len(stack)-1] != ".." {
				stack = stack[:len(stack)-1]
			} else if !rooted {
				stack = append(stack, "..")
			}
		default:
			stack = append(stack, tok)
		}
	}
	if rooted {
		return "/" + strings.Join(stack, "/")
	}
	if len(stack) == 0 {
		return "."
	}
	return strings.Join(stack, "/")
}

func oracleBaseName(cleaned string) string {
	if cleaned == "" {
		return "."
	}
	if cleaned == "/" {
		return "/"
	}
	idx := strings.LastIndexByte(cleaned, '/')
	if idx < 0 {
		return cleaned
	}
	return cleaned[idx+1:]
}

// oracleValidateSegment validates a single glob segment according to Go's
// path.Match syntax rules from scratch.
func oracleValidateSegment(seg string) bool {
	i := 0
	for i < len(seg) {
		switch seg[i] {
		case '\\':
			i++
			if i >= len(seg) {
				return false
			}
			_, sz := utf8.DecodeRuneInString(seg[i:])
			i += sz
		case '[':
			i++
			if i < len(seg) && seg[i] == '^' {
				i++
			}
			nrange := 0
			closed := false
			for i < len(seg) {
				if seg[i] == ']' && nrange > 0 {
					i++
					closed = true
					break
				}
				if seg[i] == ']' {
					return false
				}
				if seg[i] == '\\' {
					i++
					if i >= len(seg) {
						return false
					}
				}
				_, sz := utf8.DecodeRuneInString(seg[i:])
				i += sz
				if i < len(seg) && seg[i] == '-' {
					i++
					if i >= len(seg) || seg[i] == ']' {
						return false
					}
					if seg[i] == '\\' {
						i++
						if i >= len(seg) {
							return false
						}
					}
					_, sz2 := utf8.DecodeRuneInString(seg[i:])
					i += sz2
				}
				nrange++
			}
			if !closed {
				return false
			}
		default:
			_, sz := utf8.DecodeRuneInString(seg[i:])
			i += sz
		}
	}
	return true
}

// oracleMatchSegment matches a validated single glob segment against text using
// pure top-down recursion with memoization (no path.Match, no rolling DP).
func oracleMatchSegment(seg, text string) bool {
	type key struct{ pi, ti int }
	memo := make(map[key]bool)

	var match func(pi, ti int) bool
	match = func(pi, ti int) bool {
		k := key{pi, ti}
		if v, ok := memo[k]; ok {
			return v
		}
		var res bool
		defer func() { memo[k] = res }()

		if pi == len(seg) {
			res = ti == len(text)
			return res
		}
		switch seg[pi] {
		case '*':
			// '*' matches zero or more non-'/' runes.
			if match(pi+1, ti) {
				res = true
				return res
			}
			if ti < len(text) && text[ti] != '/' {
				_, sz := utf8.DecodeRuneInString(text[ti:])
				res = match(pi, ti+sz)
				return res
			}
			return false
		case '?':
			if ti >= len(text) || text[ti] == '/' {
				return false
			}
			_, sz := utf8.DecodeRuneInString(text[ti:])
			res = match(pi+1, ti+sz)
			return res
		case '\\':
			if pi+1 >= len(seg) || ti >= len(text) {
				return false
			}
			pr, psz := utf8.DecodeRuneInString(seg[pi+1:])
			tr, tsz := utf8.DecodeRuneInString(text[ti:])
			if pr != tr {
				return false
			}
			res = match(pi+1+psz, ti+tsz)
			return res
		case '[':
			if ti >= len(text) || text[ti] == '/' {
				return false
			}
			tr, tsz := utf8.DecodeRuneInString(text[ti:])
			j := pi + 1
			negated := false
			if j < len(seg) && seg[j] == '^' {
				negated = true
				j++
			}
			hit := false
			nrange := 0
			for j < len(seg) {
				if seg[j] == ']' && nrange > 0 {
					j++
					break
				}
				if seg[j] == '\\' {
					j++
				}
				lo, lsz := utf8.DecodeRuneInString(seg[j:])
				j += lsz
				hi := lo
				if j < len(seg) && seg[j] == '-' {
					j++
					if seg[j] == '\\' {
						j++
					}
					var hsz int
					hi, hsz = utf8.DecodeRuneInString(seg[j:])
					j += hsz
				}
				if lo <= tr && tr <= hi {
					hit = true
				}
				nrange++
			}
			if hit == negated {
				return false
			}
			res = match(j, ti+tsz)
			return res
		default:
			if ti >= len(text) {
				return false
			}
			pr, psz := utf8.DecodeRuneInString(seg[pi:])
			tr, tsz := utf8.DecodeRuneInString(text[ti:])
			if pr != tr {
				return false
			}
			res = match(pi+psz, ti+tsz)
			return res
		}
	}

	return match(0, 0)
}

// oracleMatchGlobRecursive is a completely independent recursive + memoized
// glob matcher implementing the documented thimble glob semantics.
func oracleMatchGlobRecursive(pattern, filePath string) (matched bool, valid bool) {
	p := oracleCleanPath(strings.TrimSpace(pattern))
	if p == "" || p == "." {
		return false, false
	}

	isSimple := !strings.Contains(p, "/") && !strings.Contains(p, "**")
	if isSimple {
		if !oracleValidateSegment(p) {
			return false, false
		}
		f := oracleCleanPath(filePath)
		if f == "" || f == "." {
			return false, true
		}
		if oracleMatchSegment(p, f) {
			return true, true
		}
		return oracleMatchSegment(p, oracleBaseName(f)), true
	}

	pSegs := strings.Split(p, "/")
	for _, seg := range pSegs {
		if seg != "**" && !oracleValidateSegment(seg) {
			return false, false
		}
	}

	f := oracleCleanPath(filePath)
	if f == "" || f == "." {
		return false, true
	}
	fSegs := strings.Split(f, "/")

	type key struct{ pi, fi int }
	memo := make(map[key]bool)
	var rec func(pi, fi int) bool
	rec = func(pi, fi int) bool {
		k := key{pi, fi}
		if v, ok := memo[k]; ok {
			return v
		}
		var res bool
		defer func() { memo[k] = res }()

		if pi == len(pSegs) {
			res = fi == len(fSegs)
			return res
		}
		if pSegs[pi] == "**" {
			// Match zero segments OR consume one segment and stay on '**'.
			if rec(pi+1, fi) {
				res = true
				return res
			}
			if fi < len(fSegs) {
				res = rec(pi, fi+1)
				return res
			}
			return false
		}
		if fi >= len(fSegs) {
			return false
		}
		if !oracleMatchSegment(pSegs[pi], fSegs[fi]) {
			return false
		}
		res = rec(pi+1, fi+1)
		return res
	}

	return rec(0, 0), true
}

// oracleMatchGlobRegex is a second independent oracle compiling wildcard globs
// (without '[' or '\') into a single anchored Go regular expression.
func oracleMatchGlobRegex(pattern, filePath string) (matched bool, valid bool) {
	p := oracleCleanPath(strings.TrimSpace(pattern))
	if p == "" || p == "." {
		return false, false
	}

	segToRegex := func(seg string) string {
		var b strings.Builder
		for _, r := range seg {
			switch r {
			case '*':
				b.WriteString("[^/]*")
			case '?':
				b.WriteString("[^/]")
			default:
				b.WriteString(regexp.QuoteMeta(string(r)))
			}
		}
		return b.String()
	}

	f := oracleCleanPath(filePath)
	if f == "" || f == "." {
		return false, true
	}

	if !strings.Contains(p, "/") && !strings.Contains(p, "**") {
		if f == "/" {
			return false, true
		}
		re := regexp.MustCompile("^(?:.*/)?" + segToRegex(p) + "$")
		return re.MatchString(f), true
	}

	// Collapse consecutive "**" segments since **/** == **.
	rawSegs := strings.Split(p, "/")
	var segs []string
	for _, s := range rawSegs {
		if s == "**" && len(segs) > 0 && segs[len(segs)-1] == "**" {
			continue
		}
		segs = append(segs, s)
	}

	var expr strings.Builder
	expr.WriteString("^")
	for i, s := range segs {
		if s == "**" {
			switch {
			case len(segs) == 1:
				expr.WriteString(".*")
			case i == 0:
				expr.WriteString("(?:.*/)?")
			case i == len(segs)-1:
				expr.WriteString("(?:/.*)?")
			default:
				expr.WriteString("(?:/.*)?/")
			}
		} else {
			if i > 0 && segs[i-1] != "**" {
				expr.WriteString("/")
			}
			expr.WriteString(segToRegex(s))
		}
	}
	expr.WriteString("$")

	re := regexp.MustCompile(expr.String())
	return re.MatchString(f), true
}

// --- Constructive Valid + Single-Defect Mutation Generators ---

var globLiteralTokens = []string{
	"a", "b", "c", "foo", "bar", "pkg", "internal", "cmd",
	"main.go", "test_1.go", "README.md", "v1.2", "file name", " spaced ",
	"a-b", "x_y", "docs", "vendor",
}

func genWildcardSegment(t *rapid.T) string {
	kind := rapid.IntRange(0, 6).Draw(t, "segKind")
	switch kind {
	case 0:
		return "**"
	case 1:
		return "*"
	case 2:
		return "*." + rapid.SampledFrom([]string{"go", "md", "toml", "txt", "json"}).Draw(t, "ext")
	case 3:
		return rapid.SampledFrom(globLiteralTokens).Draw(t, "lit")
	case 4:
		// Mix literals with '*' and '?'.
		parts := rapid.SliceOfN(rapid.SampledFrom([]string{"a", "b", "foo", ".", "*", "?", "_", "-"}), 1, 4).Draw(t, "mix")
		return strings.Join(parts, "")
	case 5:
		return "?" + rapid.SampledFrom([]string{"a", ".go", "*", "?"}).Draw(t, "qtail")
	default:
		return rapid.SampledFrom([]string{"foo*", "*bar", "a*b", "a?b", "**foo", "foo**"}).Draw(t, "compound")
	}
}

func genValidGlobPattern(t *rapid.T, allowClasses bool) string {
	nSegs := rapid.IntRange(1, 6).Draw(t, "nSegs")
	segs := make([]string, nSegs)
	for i := range segs {
		if allowClasses && rapid.IntRange(0, 5).Draw(t, "useClass") == 0 {
			segs[i] = rapid.SampledFrom([]string{
				"[a-z]*", "[^0-9]*.go", "file_[0-9].txt", `[a\-b]`, `foo\*bar`, `[a-f][0-9]?`,
			}).Draw(t, "classSeg")
		} else {
			segs[i] = genWildcardSegment(t)
		}
	}

	// Optionally inject repeated slashes, leading './' or '/', trailing '/', and outer whitespace.
	sep := "/"
	if rapid.Bool().Draw(t, "repeatedSlash") {
		sep = "//"
	}
	pat := strings.Join(segs, sep)
	switch rapid.IntRange(0, 4).Draw(t, "prefixKind") {
	case 1:
		pat = "./" + pat
	case 2:
		pat = "/" + pat
	case 3:
		pat = "  " + pat + "\t"
	case 4:
		pat = pat + "/"
	}
	if oracleCleanPath(strings.TrimSpace(pat)) == "" || oracleCleanPath(strings.TrimSpace(pat)) == "." {
		return "*.go"
	}
	return pat
}

func genSingleDefectGlobPattern(t *rapid.T) string {
	defect := rapid.IntRange(0, 6).Draw(t, "defectKind")
	switch defect {
	case 0:
		return ""
	case 1:
		return rapid.SampledFrom([]string{"   ", "\t\n ", ".", "./", ".//.", "a/..", "a/b/../.."}).Draw(t, "emptyDefect")
	case 2:
		// Unclosed character class appended to a valid pattern.
		base := genValidGlobPattern(t, false)
		return strings.TrimSpace(base) + "[abc"
	case 3:
		// Trailing unescaped backslash.
		base := genValidGlobPattern(t, false)
		return strings.TrimSpace(base) + `\`
	case 4:
		// Empty character class [].
		return rapid.SampledFrom([]string{"[]", "[^]", "a/[]/b", "foo[]bar"}).Draw(t, "emptyClass")
	case 5:
		// Dangling range inside character class.
		return rapid.SampledFrom([]string{"[a-]", "dir/[0-]/file.go"}).Draw(t, "danglingRange")
	default:
		// Unclosed class inside middle segment.
		return "a/[unclosed/b.go"
	}
}

func genGitFilePath(t *rapid.T) string {
	if rapid.IntRange(0, 15).Draw(t, "edgePath") == 0 {
		return rapid.SampledFrom([]string{"", ".", "./", "/", " lead.go", "trail.go ", " both ", `dir\file.go`}).Draw(t, "specialPath")
	}
	nSegs := rapid.IntRange(1, 7).Draw(t, "pathDepth")
	segs := make([]string, nSegs)
	for i := range segs {
		segs[i] = rapid.SampledFrom(globLiteralTokens).Draw(t, "pathSeg")
	}
	sep := "/"
	if rapid.IntRange(0, 4).Draw(t, "doubleSlash") == 0 {
		sep = "//"
	}
	p := strings.Join(segs, sep)
	switch rapid.IntRange(0, 4).Draw(t, "pathWrap") {
	case 1:
		p = "./" + p
	case 2:
		p = "/" + p
	case 3:
		p = p + "/"
	}
	return p
}

// --- Rapid Properties ---

func TestPropCompileGlobDifferentialRecursive(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		pattern := genValidGlobPattern(t, true)
		paths := rapid.SliceOfN(rapid.Custom(genGitFilePath), 1, 12).Draw(t, "paths")

		compiled, err := CompileGlob(pattern)
		if err != nil {
			_, oracleValid := oracleMatchGlobRecursive(pattern, "a")
			if oracleValid {
				t.Fatalf("CompileGlob(%q) failed (%v) but recursive oracle accepted it", pattern, err)
			}
			return
		}

		for _, fp := range paths {
			gotCompiled := compiled.Match(fp)
			gotOneShot := MatchGlob(pattern, fp)
			want, valid := oracleMatchGlobRecursive(pattern, fp)
			if !valid {
				t.Fatalf("CompileGlob(%q) succeeded but oracle rejected pattern", pattern)
			}
			if gotCompiled != gotOneShot {
				t.Fatalf("CompileGlob(%q).Match(%q)=%v != MatchGlob=%v", pattern, fp, gotCompiled, gotOneShot)
			}
			if gotCompiled != want {
				t.Fatalf("glob mismatch for pattern=%q path=%q: got=%v want=%v (cleanPat=%q cleanPath=%q)",
					pattern, fp, gotCompiled, want, oracleCleanPath(strings.TrimSpace(pattern)), oracleCleanPath(fp))
			}
		}
	})
}

func TestPropCompileGlobDifferentialRegex(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		pattern := genValidGlobPattern(t, false)
		paths := rapid.SliceOfN(rapid.Custom(genGitFilePath), 1, 10).Draw(t, "paths")

		compiled, err := CompileGlob(pattern)
		if err != nil {
			t.Fatalf("expected valid wildcard pattern %q to compile: %v", pattern, err)
		}
		for _, fp := range paths {
			got := compiled.Match(fp)
			wantRec, validRec := oracleMatchGlobRecursive(pattern, fp)
			wantRe, validRe := oracleMatchGlobRegex(pattern, fp)
			if !validRec || !validRe {
				t.Fatalf("both oracles should accept %q", pattern)
			}
			if got != wantRec || got != wantRe {
				t.Fatalf("oracle disagreement pattern=%q path=%q: prod=%v rec=%v regex=%v",
					pattern, fp, got, wantRec, wantRe)
			}
		}
	})
}

func TestPropCompileGlobSingleDefectReject(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		bad := genSingleDefectGlobPattern(t)
		fp := genGitFilePath(t)

		if _, err := CompileGlob(bad); err == nil {
			t.Fatalf("CompileGlob(%q) succeeded on single-defect invalid pattern", bad)
		}
		if MatchGlob(bad, fp) {
			t.Fatalf("MatchGlob(%q, %q) returned true for invalid pattern", bad, fp)
		}
	})
}

func TestPropGlobAlgebraicInvariants(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		fp := genGitFilePath(t)
		cleanFP := oracleCleanPath(fp)
		nonEmpty := cleanFP != "" && cleanFP != "."

		// '**' matches every non-empty, non-'.' cleaned path, and '**/**' is equivalent.
		if got := MatchGlob("**", fp); got != nonEmpty {
			t.Fatalf("MatchGlob(\"**\", %q) = %v, want %v", fp, got, nonEmpty)
		}
		if MatchGlob("**/**", fp) != MatchGlob("**", fp) {
			t.Fatalf("**/** diverged from ** on %q", fp)
		}

		// Pattern edge whitespace is trimmed, whereas filePath edge whitespace is preserved literally.
		baseName := rapid.SampledFrom([]string{"alpha.go", "beta.md", "gamma"}).Draw(t, "baseName")
		if !MatchGlob("  "+baseName+"\t", baseName) {
			t.Fatalf("trimmed pattern should match %q", baseName)
		}
		if MatchGlob(baseName, " "+baseName) || MatchGlob(baseName, baseName+" ") {
			t.Fatalf("literal pattern %q must not match edge-space-padded filename", baseName)
		}
		if !MatchGlob("*"+baseName+"*", " "+baseName+" ") {
			t.Fatalf("wildcard pattern should still match edge-space-padded filename")
		}

		// Prefix/** matches prefix itself and descendants, never sibling prefix2.
		dir := rapid.SampledFrom([]string{"pkg", "internal/api", "a/b"}).Draw(t, "dir")
		if !MatchGlob(dir+"/**", dir) {
			t.Fatalf("%s/** must match %s (zero segments)", dir, dir)
		}
		if !MatchGlob(dir+"/**", dir+"/x/y.go") {
			t.Fatalf("%s/** must match nested descendant", dir)
		}
		if MatchGlob(dir+"/**", dir+"2/x.go") {
			t.Fatalf("%s/** must not match sibling prefix %s2/x.go", dir, dir)
		}
	})
}

func TestPropFilterPathsAndMatchPathInstructions(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		files := rapid.SliceOfN(rapid.Custom(genGitFilePath), 0, 15).Draw(t, "files")
		validPats := rapid.SliceOfN(rapid.Custom(func(t *rapid.T) string {
			return genValidGlobPattern(t, true)
		}), 0, 5).Draw(t, "validPats")
		badPats := rapid.SliceOfN(rapid.Custom(genSingleDefectGlobPattern), 0, 2).Draw(t, "badPats")
		allPats := append(append([]string(nil), validPats...), badPats...)

		origFiles := append([]string(nil), files...)
		inc, ign, err := FilterPaths(files, allPats)
		if err != nil {
			t.Fatalf("FilterPaths: %v", err)
		}

		// Must not mutate input slice.
		if !slices.Equal(files, origFiles) {
			t.Fatalf("FilterPaths mutated input slice")
		}

		// Compute independent partition via recursive oracle.
		var wantInc, wantIgn []string
		for _, fp := range files {
			matched := false
			for _, pat := range allPats {
				if ok, valid := oracleMatchGlobRecursive(pat, fp); valid && ok {
					matched = true
					break
				}
			}
			if matched {
				wantIgn = append(wantIgn, fp)
			} else {
				wantInc = append(wantInc, fp)
			}
		}
		if !slices.Equal(inc, wantInc) || !slices.Equal(ign, wantIgn) {
			t.Fatalf("FilterPaths mismatch:\n got inc=%q ign=%q\nwant inc=%q ign=%q", inc, ign, wantInc, wantIgn)
		}
		if len(inc)+len(ign) != len(files) {
			t.Fatalf("partition size mismatch: %d + %d != %d", len(inc), len(ign), len(files))
		}

		// MatchPathInstructions differential check.
		rules := make([]PathInstruction, len(allPats))
		for i, pat := range allPats {
			rules[i] = PathInstruction{Path: pat, Instructions: "rule-" + pat}
		}
		gotRules, err := MatchPathInstructions(rules, files)
		if err != nil {
			t.Fatalf("MatchPathInstructions: %v", err)
		}
		var wantRules []MatchedPathInstruction
		for _, r := range rules {
			if _, valid := oracleMatchGlobRecursive(r.Path, "x"); !valid {
				continue
			}
			var matchedFiles []string
			for _, fp := range files {
				if ok, valid := oracleMatchGlobRecursive(r.Path, fp); valid && ok {
					matchedFiles = append(matchedFiles, fp)
				}
			}
			if len(matchedFiles) > 0 {
				wantRules = append(wantRules, MatchedPathInstruction{
					Pattern:      r.Path,
					Instructions: r.Instructions,
					MatchedFiles: matchedFiles,
				})
			}
		}
		if len(gotRules) != len(wantRules) {
			t.Fatalf("MatchPathInstructions len=%d want=%d", len(gotRules), len(wantRules))
		}
		for i := range gotRules {
			if gotRules[i].Pattern != wantRules[i].Pattern ||
				gotRules[i].Instructions != wantRules[i].Instructions ||
				!slices.Equal(gotRules[i].MatchedFiles, wantRules[i].MatchedFiles) {
				t.Fatalf("rule[%d] mismatch: got=%+v want=%+v", i, gotRules[i], wantRules[i])
			}
		}
	})
}

func TestPropCandidateInstructionPaths(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		files := rapid.SliceOfN(rapid.Custom(genGitFilePath), 0, 20).Draw(t, "files")
		got, truncated := CandidateInstructionPaths(files)
		if truncated {
			t.Fatalf("CandidateInstructionPaths(%q) unexpectedly truncated", files)
		}

		// Independent reference computation of ancestor directories.
		ancestors := make(map[string]struct{})
		for _, fp := range files {
			clean := oracleCleanPath(fp)
			if clean == "" || clean == "." || clean == "/" {
				continue
			}
			cur := clean
			for {
				idx := strings.LastIndexByte(cur, '/')
				if idx <= 0 {
					break
				}
				cur = cur[:idx]
				if cur == "." || cur == "/" || cur == "" {
					break
				}
				ancestors[cur] = struct{}{}
			}
		}
		dirs := make([]string, 0, len(ancestors))
		for d := range ancestors {
			dirs = append(dirs, d)
		}
		slices.SortFunc(dirs, func(a, b string) int {
			da := strings.Count(a, "/")
			db := strings.Count(b, "/")
			if da != db {
				return da - db
			}
			return strings.Compare(a, b)
		})
		want := make([]string, 0, 2+2*len(dirs))
		want = append(want, "AGENTS.md", "CLAUDE.md")
		for _, d := range dirs {
			want = append(want, d+"/AGENTS.md", d+"/CLAUDE.md")
		}

		if !slices.Equal(got, want) {
			t.Fatalf("CandidateInstructionPaths(%q):\n got=%q\nwant=%q", files, got, want)
		}
	})
}

// --- Native Go Fuzz Target ---

func FuzzCompileGlobMatch(f *testing.F) {
	seeds := [][2]string{
		{"*.go", "main.go"},
		{"*.go", "internal/pkg/main.go"},
		{"**/*.go", "a/b/c/main.go"},
		{"a/**/b", "a/b"},
		{"a/**/b", "a/x/y/b"},
		{"a/**", "a"},
		{"**/a", "a"},
		{"**/**", "a/b/c"},
		{"a//b/", "./a/b"},
		{"/a/b", "/a/b"},
		{"[a-z]?.go", "a1.go"},
		{"[z-a]", "m"},
		{"[^0-9]*", "abc"},
		{`foo\*bar`, "foo*bar"},
		{"bad[", "bad["},
		{`trail\`, "trail"},
		{"", "a.go"},
		{".", "a.go"},
		{"/", "/"},
		{"  *.md  ", "README.md"},
		{"file.go", " file.go "},
		{"a**b", "dir/axb"},
		{"a/b/c/d/e/f/*.go", "a/b/c/d/e/f/x.go"},
	}
	for _, s := range seeds {
		f.Add(s[0], s[1])
	}

	f.Fuzz(func(t *testing.T, pattern, filePath string) {
		compiled, err := CompileGlob(pattern)
		oneShot := MatchGlob(pattern, filePath)
		if err != nil {
			if oneShot {
				t.Fatalf("CompileGlob(%q) errored (%v) but MatchGlob(%q, %q) returned true", pattern, err, pattern, filePath)
			}
			return
		}
		got := compiled.Match(filePath)
		if got != oneShot {
			t.Fatalf("compiled.Match(%q)=%v != MatchGlob(%q, %q)=%v", filePath, got, pattern, filePath, oneShot)
		}

		// Differential check against independent recursive oracle when UTF-8 is valid
		// (oracle decodes UTF-8 runes just like Go's path.Match).
		if utf8.ValidString(pattern) && utf8.ValidString(filePath) {
			want, valid := oracleMatchGlobRecursive(pattern, filePath)
			if !valid {
				t.Fatalf("CompileGlob(%q) succeeded but oracle considered pattern invalid", pattern)
			}
			if got != want {
				t.Fatalf("oracle mismatch pattern=%q path=%q: got=%v want=%v", pattern, filePath, got, want)
			}
		}

		// FilterPaths consistency with single pattern.
		inc, ign, ferr := FilterPaths([]string{filePath}, []string{pattern})
		if ferr != nil {
			t.Fatalf("FilterPaths on one path exceeded budget: %v", ferr)
		}
		if got && (len(ign) != 1 || len(inc) != 0) {
			t.Fatalf("FilterPaths disagreed with Match=true for pattern=%q path=%q", pattern, filePath)
		}
		if !got && (len(inc) != 1 || len(ign) != 0) {
			t.Fatalf("FilterPaths disagreed with Match=false for pattern=%q path=%q", pattern, filePath)
		}

		// Consecutive '**' segments are equivalent to a single '**'.
		if strings.Contains(pattern, "**") {
			collapsed := collapseDoublestarForTest(pattern)
			if collapsedGlob, cerr := CompileGlob(collapsed); cerr == nil && collapsedGlob.Match(filePath) != got {
				t.Fatalf("pattern %q matched %q=%v but collapsed %q disagrees", pattern, filePath, got, collapsed)
			}
		}
	})
}

// collapseDoublestarForTest drops a "**" segment that directly follows another
// "**" segment in the raw pattern text, independently of CompileGlob.
func collapseDoublestarForTest(pattern string) string {
	var out []string
	for _, seg := range strings.Split(pattern, "/") {
		if seg == "**" && len(out) > 0 && out[len(out)-1] == "**" {
			continue
		}
		out = append(out, seg)
	}
	return strings.Join(out, "/")
}

func TestPropRepeatedDoublestarEquivalentToSingle(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		repeats := rapid.IntRange(1, 200).Draw(t, "repeats")
		tail := rapid.SampledFrom([]string{"x", "*.go", "a/b", "?", "[a-z]*"}).Draw(t, "tail")
		head := rapid.SampledFrom([]string{"", "src/", "a/*/"}).Draw(t, "head")
		repeated := head + strings.Repeat("**/", repeats) + tail
		single := head + "**/" + tail
		repeatedGlob, err := CompileGlob(repeated)
		if err != nil {
			t.Fatalf("CompileGlob(%q): %v", repeated, err)
		}
		singleGlob, err := CompileGlob(single)
		if err != nil {
			t.Fatalf("CompileGlob(%q): %v", single, err)
		}
		files := rapid.SliceOfN(rapid.Custom(genGitFilePath), 1, 10).Draw(t, "files")
		for _, fp := range files {
			if repeatedGlob.Match(fp) != singleGlob.Match(fp) {
				t.Fatalf("%q.Match(%q)=%v but %q.Match=%v", repeated, fp, repeatedGlob.Match(fp), single, singleGlob.Match(fp))
			}
		}
	})
}

func TestCompileGlobRejectsTooManySegments(t *testing.T) {
	ok := strings.Repeat("a/", maxGlobSegments-1) + "b"
	if _, err := CompileGlob(ok); err != nil {
		t.Fatalf("pattern with %d segments rejected: %v", maxGlobSegments, err)
	}
	if _, err := CompileGlob(ok + "/c"); err == nil {
		t.Fatalf("pattern with %d segments accepted", maxGlobSegments+1)
	}
	// Collapsed '**' runs do not count against the cap.
	if _, err := CompileGlob(strings.Repeat("**/", 10*maxGlobSegments) + "x"); err != nil {
		t.Fatalf("repeated '**' pattern rejected: %v", err)
	}
}

// Worst-case inputs (many '**' segments, deep paths, many files and rules)
// must finish quickly: either matching completes or the work budget stops it.
func TestGlobMatchingWorstCaseIsBounded(t *testing.T) {
	deep := strings.Repeat("d/", 2000) + "f.go"
	files := make([]string, 2000)
	for i := range files {
		files[i] = fmt.Sprintf("%s%d", deep, i)
	}
	var patterns []string
	var rules []PathInstruction
	for i := range 200 {
		pat := strings.Repeat("**/d/", 30) + fmt.Sprintf("nomatch%d/**/x", i)
		patterns = append(patterns, strings.Repeat("**/", 500)+pat)
		rules = append(rules, PathInstruction{Path: pat, Instructions: "r"})
	}

	start := time.Now()
	inc, ign, err := FilterPaths(files, patterns)
	if !errors.Is(err, ErrMatchBudgetExceeded) {
		t.Fatalf("FilterPaths err = %v, want ErrMatchBudgetExceeded", err)
	}
	if len(inc)+len(ign) != len(files) {
		t.Fatalf("FilterPaths lost files: %d+%d != %d", len(inc), len(ign), len(files))
	}
	if _, err := MatchPathInstructions(rules, files); !errors.Is(err, ErrMatchBudgetExceeded) {
		t.Fatalf("MatchPathInstructions err = %v, want ErrMatchBudgetExceeded", err)
	}
	candidates, truncated := CandidateInstructionPaths(files)
	if !truncated || len(candidates) > 2+2*maxCandidateDirs {
		t.Fatalf("CandidateInstructionPaths returned %d candidates (truncated=%v)", len(candidates), truncated)
	}
	if elapsed := time.Since(start); elapsed > 20*time.Second {
		t.Fatalf("worst-case matching took %v", elapsed)
	}
}

func TestCandidateInstructionPathsBounds(t *testing.T) {
	var files []string
	for i := range maxCandidateDirs + 10 {
		files = append(files, fmt.Sprintf("dir%04d/f.go", i))
	}
	got, truncated := CandidateInstructionPaths(files)
	if !truncated || len(got) != 2+2*maxCandidateDirs {
		t.Fatalf("got %d candidates truncated=%v, want %d truncated", len(got), truncated, 2+2*maxCandidateDirs)
	}
	if got[2] != "dir0000/AGENTS.md" || got[len(got)-1] != fmt.Sprintf("dir%04d/CLAUDE.md", maxCandidateDirs-1) {
		t.Fatalf("unexpected kept candidates: first=%q last=%q", got[2], got[len(got)-1])
	}

	deep := strings.Repeat("a/", maxCandidateDepth+5) + "f.go"
	got, truncated = CandidateInstructionPaths([]string{deep})
	if !truncated || len(got) != 2+2*maxCandidateDepth {
		t.Fatalf("deep path: got %d candidates truncated=%v, want %d truncated", len(got), truncated, 2+2*maxCandidateDepth)
	}
}
