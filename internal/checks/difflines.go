package checks

import (
	"bufio"
	"bytes"
	"context"
	"strconv"
	"strings"

	"github.com/alyraffauf/thimble/internal/gitcmd"
)

const maxLineDiffBytes = 16 << 20

// lineRange is an inclusive range of head-side line numbers.
type lineRange struct{ start, end int }

// changedLineSet maps repo-relative paths to the head-side lines the PR added
// or modified. A path missing from a complete set has no changed lines; when
// complete is false (diff unavailable or truncated) any path not in files is
// unknown and its findings are kept.
type changedLineSet struct {
	files    map[string][]lineRange
	complete bool
}

func (s changedLineSet) touches(path string, start, end int) (touched, known bool) {
	ranges, ok := s.files[path]
	if !ok {
		return false, s.complete
	}
	if end < start {
		end = start
	}
	for _, r := range ranges {
		if start <= r.end && r.start <= end {
			return true, true
		}
	}
	return false, true
}

// changedLines runs a zero-context diff of base..head in dir. On any error it
// returns an incomplete, empty set so no finding is filtered out.
func changedLines(ctx context.Context, dir, base, head string) changedLineSet {
	if strings.TrimSpace(base) == "" || strings.TrimSpace(head) == "" {
		return changedLineSet{}
	}
	out, truncated, err := gitcmd.RunCapped(ctx, dir, gitcmd.Env(), maxLineDiffBytes,
		"diff", "--no-ext-diff", "--no-color", "--no-renames", "--unified=0",
		"--src-prefix=a/", "--dst-prefix=b/", base, head)
	if err != nil {
		return changedLineSet{}
	}
	set := parseUnifiedZeroDiff(out)
	if truncated {
		set.complete = false
		// The last file's hunks may be cut off; forget it so it reads as
		// unknown.
		if set.last != "" {
			delete(set.files, set.last)
		}
	}
	return set.changedLineSet
}

type parsedDiff struct {
	changedLineSet
	last string
}

// parseUnifiedZeroDiff extracts head-side added line ranges per file from
// `git diff --unified=0` output.
func parseUnifiedZeroDiff(out []byte) parsedDiff {
	res := parsedDiff{changedLineSet: changedLineSet{files: map[string][]lineRange{}, complete: true}}
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	current := ""
	// File headers only appear between "diff --git" and the first hunk;
	// tracking that keeps an added line such as "++ b/x" (printed as
	// "+++ b/x") from being read as a header.
	inHeader := false
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "diff --git "):
			current, inHeader = "", true
		case inHeader && strings.HasPrefix(line, "+++ "):
			current = parseDiffPath(strings.TrimPrefix(line, "+++ "))
			if current != "" {
				res.last = current
				if _, ok := res.files[current]; !ok {
					res.files[current] = nil
				}
			}
		case strings.HasPrefix(line, "@@ "):
			inHeader = false
			if current == "" {
				continue
			}
			if r, ok := parseHunkNewRange(line); ok {
				res.files[current] = append(res.files[current], r)
			}
		}
	}
	if sc.Err() != nil {
		res.complete = false
	}
	return res
}

// parseDiffPath decodes a "+++" header path, which git C-quotes when it holds
// unusual bytes, and strips the b/ prefix. /dev/null yields "".
func parseDiffPath(p string) string {
	if strings.HasPrefix(p, `"`) {
		unq, err := strconv.Unquote(p)
		if err != nil {
			return ""
		}
		p = unq
	}
	rest, ok := strings.CutPrefix(p, "b/")
	if !ok {
		return ""
	}
	return rest
}

// parseHunkNewRange reads the "+start[,count]" part of a hunk header. A zero
// count (pure deletion) yields no range.
func parseHunkNewRange(header string) (lineRange, bool) {
	fields := strings.Fields(header)
	if len(fields) < 3 || !strings.HasPrefix(fields[2], "+") {
		return lineRange{}, false
	}
	spec := strings.TrimPrefix(fields[2], "+")
	startStr, countStr, hasCount := strings.Cut(spec, ",")
	start, err := strconv.Atoi(startStr)
	if err != nil || start < 0 {
		return lineRange{}, false
	}
	count := 1
	if hasCount {
		count, err = strconv.Atoi(countStr)
		if err != nil || count < 0 {
			return lineRange{}, false
		}
	}
	if count == 0 {
		return lineRange{}, false
	}
	return lineRange{start: start, end: start + count - 1}, true
}

// filterToChangedLines splits findings into those on changed lines (kept)
// and a count of the rest. Whole-file findings (Line 0) and every finding of
// a wholeFile analyzer are kept when the file changed at all.
func filterToChangedLines(findings []Finding, set changedLineSet, wholeFile bool) ([]Finding, int) {
	kept := findings[:0:0]
	dropped := 0
	for _, f := range findings {
		if wholeFile || f.Line <= 0 {
			kept = append(kept, f)
			continue
		}
		touched, known := set.touches(f.Path, f.Line, f.EndLine)
		if touched || !known {
			kept = append(kept, f)
			continue
		}
		dropped++
	}
	return kept, dropped
}
