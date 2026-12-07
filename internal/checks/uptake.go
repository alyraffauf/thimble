package checks

// Location is a head-side file range that a posted review reported.
type Location struct {
	Path    string
	Line    int
	EndLine int
}

// Uptake measures how much a posted review overlaps the analyzer findings it
// was shown.
type Uptake struct {
	// Cited counts, per tool, the shown findings that at least one review
	// location overlaps.
	Cited map[string]int
	// Locations is how many line-anchored review locations were compared.
	Locations int
	// Overlapping is how many of those overlap at least one shown finding.
	Overlapping int
}

// uptakeSlack is how many lines apart a review location and an analyzer
// finding may be and still count as the same problem. Reviewers often anchor
// a finding on the statement above or below the analyzer's exact line.
const uptakeSlack = 2

// Uptake compares the review's locations with the findings the prompt showed.
// Locations without a line never match, so a whole-file remark does not claim
// every finding in that file.
func (r Report) Uptake(locs []Location) Uptake {
	u := Uptake{Cited: map[string]int{}}
	anchored := make([]Location, 0, len(locs))
	for _, l := range locs {
		if l.Path != "" && l.Line > 0 {
			anchored = append(anchored, l)
		}
	}
	u.Locations = len(anchored)
	matched := make([]bool, len(anchored))
	for _, res := range r.Results {
		for _, f := range res.Findings {
			if f.Line <= 0 {
				continue
			}
			cited := false
			for i, l := range anchored {
				if l.Path == f.Path && rangesNear(l.Line, l.EndLine, f.Line, f.EndLine) {
					cited = true
					matched[i] = true
				}
			}
			if cited {
				u.Cited[res.Tool]++
			}
		}
	}
	for _, m := range matched {
		if m {
			u.Overlapping++
		}
	}
	return u
}

// rangesNear reports whether [aStart, aEnd] and [bStart, bEnd] overlap once
// each is widened by uptakeSlack. An end before its start means a single line.
func rangesNear(aStart, aEnd, bStart, bEnd int) bool {
	aEnd = max(aEnd, aStart)
	bEnd = max(bEnd, bStart)
	return aStart-uptakeSlack <= bEnd && bStart-uptakeSlack <= aEnd
}
