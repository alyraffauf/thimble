package workspace

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"pgregory.net/rapid"
)

type numstatRec struct {
	binary   bool
	added    int
	deleted  int
	isRename bool
	path     string // used when !isRename
	oldPath  string // used when isRename
	newPath  string // used when isRename
}

func encodeNumstatZ(recs []numstatRec) []byte {
	var b bytes.Buffer
	for _, r := range recs {
		if r.binary {
			b.WriteString("-\t-\t")
		} else {
			fmt.Fprintf(&b, "%d\t%d\t", r.added, r.deleted)
		}
		if r.isRename {
			b.WriteByte(0)
			b.WriteString(r.oldPath)
			b.WriteByte(0)
			b.WriteString(r.newPath)
			b.WriteByte(0)
		} else {
			b.WriteString(r.path)
			b.WriteByte(0)
		}
	}
	return b.Bytes()
}

// oracleClipUTF8 independently clips s to at most maxBytes on a UTF-8 rune boundary.
func oracleClipUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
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
	return s[:cut]
}

func oracleParseNumstat(recs []numstatRec, ignored map[string]struct{}) (added, deleted int, unknown bool) {
	for _, r := range recs {
		if r.isRename {
			_, skipOld := ignored[r.oldPath]
			_, skipNew := ignored[r.newPath]
			if skipOld && skipNew {
				continue
			}
		} else {
			if _, skip := ignored[r.path]; skip {
				continue
			}
		}
		if r.binary {
			unknown = true
			continue
		}
		added += r.added
		deleted += r.deleted
	}
	return added, deleted, unknown
}

func oracleFormatStat(recs []numstatRec, ignored map[string]struct{}, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	const notice = "\n... (stat truncated)"
	var b strings.Builder
	fileCount := 0
	totalAdded, totalDeleted := 0, 0
	truncated := false
	for _, r := range recs {
		var display string
		if r.isRename {
			_, skipOld := ignored[r.oldPath]
			_, skipNew := ignored[r.newPath]
			if skipOld && skipNew {
				continue
			}
			display = r.oldPath + " => " + r.newPath
		} else {
			if _, skip := ignored[r.path]; skip {
				continue
			}
			display = r.path
		}
		fileCount++
		if r.binary {
			fmt.Fprintf(&b, " %s | Bin\n", display)
		} else {
			totalAdded += r.added
			totalDeleted += r.deleted
			fmt.Fprintf(&b, " %s | +%d -%d\n", display, r.added, r.deleted)
		}
		if b.Len() > maxBytes {
			truncated = true
			break
		}
	}
	if !truncated && fileCount > 0 {
		fmt.Fprintf(&b, " %d files changed, %d insertions(+), %d deletions(-)", fileCount, totalAdded, totalDeleted)
	}
	out := strings.TrimSpace(b.String())
	if truncated || len(out) > maxBytes {
		if len(notice) >= maxBytes {
			return oracleClipUTF8(notice, maxBytes)
		}
		return oracleClipUTF8(out, maxBytes-len(notice)) + notice
	}
	return out
}

func genNumstatPath(t *rapid.T, allowTab bool) string {
	base := rapid.SampledFrom([]string{
		"main.go",
		"internal/pkg/service.go",
		"vendor/dep/lib.go",
		"assets/logo.png",
		"docs/日本語.md",
		"dir with spaces/file 1.txt",
		"emoji_🦀_file.go",
	}).Draw(t, "pathBase")
	suffix := rapid.SampledFrom([]string{"", "_a", "_b", "/sub"}).Draw(t, "pathSuf")
	if allowTab && rapid.IntRange(0, 4).Draw(t, "withTab") == 0 {
		return "tab\tdir\t" + base
	}
	return base + suffix
}

func genNumstatCase(t *rapid.T) (recs []numstatRec, ignored map[string]struct{}, maxBytes int) {
	n := rapid.IntRange(0, 12).Draw(t, "nRecs")
	recs = make([]numstatRec, n)
	var allPaths []string
	for i := range recs {
		isRename := rapid.IntRange(0, 3).Draw(t, "isRename") == 0
		binary := rapid.IntRange(0, 3).Draw(t, "isBinary") == 0
		added := rapid.IntRange(0, 500).Draw(t, "added")
		deleted := rapid.IntRange(0, 500).Draw(t, "deleted")
		if isRename {
			oldP := genNumstatPath(t, true)
			newP := genNumstatPath(t, true)
			recs[i] = numstatRec{
				binary:   binary,
				added:    added,
				deleted:  deleted,
				isRename: true,
				oldPath:  oldP,
				newPath:  newP,
			}
			allPaths = append(allPaths, oldP, newP)
		} else {
			p := genNumstatPath(t, false)
			recs[i] = numstatRec{
				binary:  binary,
				added:   added,
				deleted: deleted,
				path:    p,
			}
			allPaths = append(allPaths, p)
		}
	}

	ignored = make(map[string]struct{})
	for _, p := range allPaths {
		if rapid.IntRange(0, 2).Draw(t, "ignorePath") == 0 {
			ignored[p] = struct{}{}
		}
	}

	maxBytes = rapid.OneOf(
		rapid.SampledFrom([]int{0, 1, 10, 20, 35, 50, 80, 128, 256}),
		rapid.IntRange(15, 200),
		rapid.Just(maxDiffStatBytes),
	).Draw(t, "maxBytes")
	return recs, ignored, maxBytes
}

func TestPropParseNumstatZDifferential(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		recs, ignored, _ := genNumstatCase(rt)
		raw := encodeNumstatZ(recs)

		gotA, gotD, gotUnk := parseNumstatZ(raw, true, ignored)
		wantA, wantD, wantUnk := oracleParseNumstat(recs, ignored)
		if gotA != wantA || gotD != wantD || gotUnk != wantUnk {
			rt.Fatalf("parseNumstatZ mismatch:\n raw=%q\n ignored=%v\n got=(+%d, -%d, unk=%v)\nwant=(+%d, -%d, unk=%v)",
				string(raw), ignored, gotA, gotD, gotUnk, wantA, wantD, wantUnk)
		}
	})
}

func TestPropFormatStatFromNumstatZDifferential(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		recs, ignored, maxBytes := genNumstatCase(rt)
		raw := encodeNumstatZ(recs)

		got := formatStatFromNumstatZ(raw, true, ignored, maxBytes)
		want := oracleFormatStat(recs, ignored, maxBytes)

		// Hard invariants: never exceed maxBytes and preserve valid UTF-8.
		if len(got) > maxBytes {
			rt.Fatalf("formatStatFromNumstatZ exceeded maxBytes=%d: got len=%d (%q)", maxBytes, len(got), got)
		}
		if !utf8.ValidString(got) {
			rt.Fatalf("formatStatFromNumstatZ produced invalid UTF-8: %q", got)
		}
		if got != want {
			rt.Fatalf("formatStatFromNumstatZ mismatch (maxBytes=%d):\n got=%q\nwant=%q", maxBytes, got, want)
		}
	})
}

func TestParseNumstatZNegativeAndTruncatedRename(t *testing.T) {
	// Negative counts must not reduce line totals; they must flag unknown.
	a, d, unk := parseNumstatZ([]byte("10\t2\ta.go\x00-5\t3\tb.go\x00"), true, nil)
	if a != 10 || d != 2 || !unk {
		t.Fatalf("negative numstat entry: got (+%d, -%d, unk=%v), want (+10, -2, unk=true)", a, d, unk)
	}

	// Truncated rename record missing newPath must flag unknown cleanly.
	a2, d2, unk2 := parseNumstatZ([]byte("4\t1\t\x00only_old.go\x00"), true, nil)
	if a2 != 0 || d2 != 0 || !unk2 {
		t.Fatalf("truncated rename entry: got (+%d, -%d, unk=%v), want (+0, -0, unk=true)", a2, d2, unk2)
	}
}

func TestNumstatZRealGitDifferential(t *testing.T) {
	dir := t.TempDir()
	runGitCmd := func(args ...string) []byte {
		t.Helper()
		//nolint:gosec // test helper runs fixed git binary
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, string(out))
		}
		return out
	}

	runGitCmd("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "old.go"), []byte("a\nb\nc\nd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "keep.go"), []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGitCmd("add", ".")
	runGitCmd("commit", "-q", "-m", "c1")

	if err := os.Rename(filepath.Join(dir, "old.go"), filepath.Join(dir, "new.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new.go"), []byte("a\nb\nc\nd\ne\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "keep.go"), []byte("one\ntwo\nthree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "img.bin"), []byte{0x00, 0x01, 0x02, 0xff}, 0o600); err != nil {
		t.Fatal(err)
	}
	runGitCmd("add", ".")
	runGitCmd("commit", "-q", "-m", "c2")

	// 1. With --no-renames: new.go (+5 -0), old.go (+0 -4), keep.go (+2 -0), img.bin (Bin).
	rawNoRename := runGitCmd("diff", "--no-renames", "--numstat", "-z", "HEAD~1..HEAD")
	a, d, unk := parseNumstatZ(rawNoRename, true, map[string]struct{}{"img.bin": {}})
	if a != 7 || d != 4 || unk {
		t.Fatalf("--no-renames with img.bin ignored: got (+%d, -%d, unk=%v), want (+7, -4, unk=false)", a, d, unk)
	}

	// 2. With -M (renames enabled): old.go => new.go (+1 -0), keep.go (+2 -0), img.bin (Bin).
	rawRename := runGitCmd("diff", "-M", "--numstat", "-z", "HEAD~1..HEAD")
	aR, dR, unkR := parseNumstatZ(rawRename, true, map[string]struct{}{"old.go": {}, "new.go": {}, "img.bin": {}})
	if aR != 2 || dR != 0 || unkR {
		t.Fatalf("-M with rename & bin ignored: got (+%d, -%d, unk=%v), want (+2, -0, unk=false)", aR, dR, unkR)
	}
	statR := formatStatFromNumstatZ(rawRename, true, map[string]struct{}{"img.bin": {}}, maxDiffStatBytes)
	if !strings.Contains(statR, "old.go => new.go | +1 -0") || strings.Contains(statR, "img.bin") {
		t.Fatalf("unexpected rename stat output:\n%s", statR)
	}
}

var statTotalsLine = regexp.MustCompile(`\d+ files changed`)

// A byte-capped prefix of numstat output must never be summarized with an
// ordinary totals line (it would undercount) and must always carry the
// truncation notice.
func TestPropTruncatedNumstatNeverReportsTotals(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		recs, ignored, _ := genNumstatCase(rt)
		raw := encodeNumstatZ(recs)
		cut := rapid.IntRange(0, len(raw)).Draw(rt, "cut")
		prefix := raw[:cut]
		maxBytes := rapid.SampledFrom([]int{len(statTruncationNotice), 64, 256, maxDiffStatBytes}).Draw(rt, "maxBytes")

		stat := formatStatFromNumstatZ(prefix, false, ignored, maxBytes)
		if statTotalsLine.MatchString(stat) {
			rt.Fatalf("truncated numstat produced totals line:\n prefix=%q\n stat=%q", prefix, stat)
		}
		if !strings.HasSuffix(stat, statTruncationNotice) {
			rt.Fatalf("truncated numstat missing notice:\n prefix=%q\n stat=%q", prefix, stat)
		}
		if len(stat) > maxBytes {
			rt.Fatalf("stat exceeded maxBytes=%d: %d", maxBytes, len(stat))
		}
		if _, _, unknown := parseNumstatZ(prefix, false, ignored); !unknown {
			rt.Fatalf("truncated numstat reported complete stats: prefix=%q", prefix)
		}

		// Every decoded record is one of the original records, in order.
		entries, intact := decodeNumstatZ(prefix, false)
		if intact {
			rt.Fatalf("decodeNumstatZ(complete=false) reported intact")
		}
		if len(entries) > len(recs) {
			rt.Fatalf("decoded %d entries from prefix of %d records", len(entries), len(recs))
		}
		for i, e := range entries {
			r := recs[i]
			want := numstatEntry{isRename: r.isRename, path: r.path, oldPath: r.oldPath, newPath: r.newPath}
			if !r.binary {
				want.added, want.deleted, want.countsKnown = r.added, r.deleted, true
			}
			if e != want {
				rt.Fatalf("entry %d = %+v, want %+v (prefix=%q)", i, e, want, prefix)
			}
		}
	})
}

func encodeNumstatEntries(entries []numstatEntry) []byte {
	recs := make([]numstatRec, len(entries))
	for i, e := range entries {
		recs[i] = numstatRec{
			binary:   !e.countsKnown,
			added:    e.added,
			deleted:  e.deleted,
			isRename: e.isRename,
			path:     e.path,
			oldPath:  e.oldPath,
			newPath:  e.newPath,
		}
	}
	return encodeNumstatZ(recs)
}

func FuzzDecodeNumstatZ(f *testing.F) {
	f.Add([]byte("10\t5\tmain.go\x00-\t-\tlogo.png\x00"), true)
	f.Add([]byte("1\t0\t\x00old.go\x00new.go\x00"), false)
	f.Add([]byte("1\t0\t\x00old.go\x00new"), false)
	f.Add([]byte("3\t4\tpart"), false)
	f.Add([]byte("-5\t2\tbad.go\x00"), true)
	f.Fuzz(func(t *testing.T, raw []byte, complete bool) {
		entries, intact := decodeNumstatZ(raw, complete)
		if intact && !complete {
			t.Fatalf("incomplete input decoded as intact")
		}
		if n := bytes.Count(raw, []byte{0}); len(entries) > n {
			t.Fatalf("decoded %d entries from %d NUL-terminated tokens", len(entries), n)
		}
		if !complete {
			// Only bytes up to the last NUL can contribute records.
			cut := bytes.LastIndexByte(raw, 0) + 1
			again, _ := decodeNumstatZ(raw[:cut], true)
			if !slices.Equal(entries, again) {
				t.Fatalf("partial tail changed decoding: %+v vs %+v", entries, again)
			}
		}
		for _, e := range entries {
			if e.added < 0 || e.deleted < 0 || (!e.countsKnown && (e.added != 0 || e.deleted != 0)) {
				t.Fatalf("invalid counts in %+v", e)
			}
			if e.isRename && (e.oldPath == "" || e.newPath == "") || !e.isRename && e.path == "" {
				t.Fatalf("record without path: %+v", e)
			}
		}
		// Decoded records re-encode to input that decodes identically.
		round, roundIntact := decodeNumstatZ(encodeNumstatEntries(entries), true)
		if !roundIntact || !slices.Equal(round, entries) {
			t.Fatalf("round trip mismatch: %+v -> %+v (intact=%v)", entries, round, roundIntact)
		}
		// Truncated or malformed input never yields a totals line.
		if !intact {
			if stat := formatStatFromNumstatZ(raw, complete, nil, maxDiffStatBytes); statTotalsLine.MatchString(stat) && !bytes.Contains(raw, []byte("files changed")) {
				t.Fatalf("incomplete numstat produced totals line: %q", stat)
			}
		}
	})
}

func FuzzParseNumstatZ(f *testing.F) {
	f.Add([]byte("10\t5\tmain.go\x00-\t-\tlogo.png\x00"), "logo.png", 64)
	f.Add([]byte("1\t0\t\x00old.go\x00new.go\x00"), "old.go", 32)
	f.Add([]byte("-5\t2\tbad.go\x00abc\t1\tx.go\x00"), "", 24)
	f.Add([]byte("1\t0\t\x00truncated_rename\x00"), "", 10)
	f.Add([]byte("3\t4\t日本語/🦀.go\x00"), "", 25)
	f.Add([]byte(""), "", 0)

	f.Fuzz(func(t *testing.T, raw []byte, ignoredPath string, maxBytes int) {
		if maxBytes < 0 {
			maxBytes = 0
		}
		if maxBytes > maxDiffStatBytes {
			maxBytes = maxDiffStatBytes
		}
		var ignored map[string]struct{}
		if ignoredPath != "" {
			ignored = map[string]struct{}{ignoredPath: {}}
		}

		a, d, _ := parseNumstatZ(raw, true, ignored)
		if a < 0 || d < 0 {
			t.Fatalf("parseNumstatZ returned negative totals: added=%d deleted=%d", a, d)
		}

		stat := formatStatFromNumstatZ(raw, true, ignored, maxBytes)
		if len(stat) > maxBytes {
			t.Fatalf("formatStatFromNumstatZ exceeded maxBytes=%d: len=%d", maxBytes, len(stat))
		}
		if utf8.Valid(raw) && !utf8.ValidString(stat) {
			t.Fatalf("formatStatFromNumstatZ broke UTF-8 on valid UTF-8 input")
		}
	})
}
