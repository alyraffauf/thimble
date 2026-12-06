package workspace

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// oracleValidBranchName is an independent implementation of the git-check-ref-format
// + CLI flag-safety branch name rules.
func oracleValidBranchName(name string) bool {
	if len(name) == 0 || name == "@" {
		return false
	}
	if name[0] == '-' || name[0] == '/' || name[len(name)-1] == '/' || name[len(name)-1] == '.' {
		return false
	}
	for i := 0; i < len(name); i++ {
		b := name[i]
		if b <= 0x20 || b == 0x7f {
			return false
		}
		if strings.IndexByte(":^~?*[\\", b) >= 0 {
			return false
		}
		if i+1 < len(name) {
			pair := name[i : i+2]
			if pair == ".." || pair == "//" || pair == "@{" {
				return false
			}
		}
	}
	for _, seg := range strings.Split(name, "/") {
		if len(seg) == 0 || seg[0] == '.' || strings.HasSuffix(seg, ".lock") {
			return false
		}
	}
	return true
}

func genValidBranchSegment(t *rapid.T) string {
	// Safe segment alphabet: alnum, '-', '_', '.', '@' (carefully avoiding leading '.', '..', '@{', trailing '.lock').
	first := rapid.SampledFrom([]string{"a", "b", "m", "f", "v", "1", "9", "_", "é", "日"}).Draw(t, "segFirst")
	bodyLen := rapid.IntRange(0, 8).Draw(t, "segBodyLen")
	var b strings.Builder
	b.WriteString(first)
	chars := []string{"a", "b", "z", "0", "9", "-", "_", ".", "@", "é"}
	for i := 0; i < bodyLen; i++ {
		ch := rapid.SampledFrom(chars).Draw(t, "segCh")
		prev := b.String()
		if ch == "." && strings.HasSuffix(prev, ".") {
			ch = "x"
		}
		b.WriteString(ch)
	}
	s := b.String()
	// Avoid standalone "@", trailing ".", or trailing ".lock".
	if s == "@" {
		s = "at-branch"
	}
	if strings.HasSuffix(s, ".") {
		s += "1"
	}
	if strings.HasSuffix(s, ".lock") {
		s += "x"
	}
	return s
}

func genValidBranchName(t *rapid.T) string {
	nSegs := rapid.IntRange(1, 4).Draw(t, "nSegs")
	segs := make([]string, nSegs)
	for i := range segs {
		segs[i] = genValidBranchSegment(t)
	}
	name := strings.Join(segs, "/")
	if strings.HasPrefix(name, "-") {
		name = "b" + name
	}
	if name == "@" {
		name = "main"
	}
	return name
}

// genSingleDefectBranchName starts from a valid branch name and injects exactly
// one security or git-check-ref-format violation.
func genSingleDefectBranchName(t *rapid.T) string {
	valid := genValidBranchName(t)
	defect := rapid.IntRange(0, 17).Draw(t, "branchDefect")
	switch defect {
	case 0:
		// Refspec injection ':'
		return valid + ":refs/replace/deadbeef"
	case 1:
		// Range operator '..'
		return valid + "..other"
	case 2:
		// Reflog '@{'
		return valid + "@{0}"
	case 3:
		// ASCII control char 0x00..0x1f or 0x7f
		ctrl := rapid.OneOf(rapid.ByteRange(0x00, 0x1f), rapid.Just(byte(0x7f))).Draw(t, "ctrl")
		return valid + string([]byte{ctrl}) + "x"
	case 4:
		// Whitespace (' ', '\t', '\n', '\r') inside branch name
		ws := rapid.SampledFrom([]string{" ", "\t", "\n", "\r"}).Draw(t, "ws")
		return valid + ws + "tail"
	case 5:
		// Leading '-' (git option/flag injection)
		return "-" + valid
	case 6:
		return valid + "~1"
	case 7:
		return valid + "^2"
	case 8:
		return valid + "?"
	case 9:
		return valid + "*"
	case 10:
		return valid + "[a]"
	case 11:
		return valid + `\` + "x"
	case 12:
		return valid + "."
	case 13:
		return valid + ".lock"
	case 14:
		return valid + ".lock/sub"
	case 15:
		return "/" + valid
	case 16:
		return valid + "/"
	default:
		return rapid.SampledFrom([]string{"", "@", valid + "//sub", valid + "/.hidden", ".hidden"}).Draw(t, "miscDefect")
	}
}

func TestPropBranchNameDifferentialAndPrepareReject(t *testing.T) {
	mgr := NewManager(t.TempDir())
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		valid := genValidBranchName(rt)
		if !oracleValidBranchName(valid) {
			rt.Fatalf("generator produced invalid branch %q", valid)
		}
		if !isValidBranchName(valid) {
			rt.Fatalf("isValidBranchName rejected valid branch %q", valid)
		}

		bad := genSingleDefectBranchName(rt)
		if oracleValidBranchName(bad) {
			rt.Fatalf("defect generator accidentally produced valid branch %q", bad)
		}
		if isValidBranchName(bad) {
			rt.Fatalf("isValidBranchName ACCEPTED mutated invalid branch %q", bad)
		}

		// Arbitrary strings must agree with independent oracle.
		arb := rapid.String().Draw(rt, "arb")
		if got, want := isValidBranchName(arb), oracleValidBranchName(arb); got != want {
			rt.Fatalf("isValidBranchName(%q)=%v != oracle=%v", arb, got, want)
		}

		// Prepare must reject non-empty invalid TargetBranch and SourceBranch BEFORE invoking git.
		trimmedBad := strings.TrimSpace(bad)
		if trimmedBad != "" && !isValidBranchName(trimmedBad) {
			_, errTarget := mgr.Prepare(ctx, Request{
				RepoDID:        "did:plc:test",
				TicketRkey:     "rkey1",
				TargetCloneURL: "/nonexistent/repo.git",
				TargetBranch:   trimmedBad,
			})
			if errTarget == nil || !strings.Contains(errTarget.Error(), "invalid TargetBranch") {
				rt.Fatalf("Prepare(TargetBranch=%q) expected invalid TargetBranch error, got %v", trimmedBad, errTarget)
			}

			_, errSource := mgr.Prepare(ctx, Request{
				RepoDID:        "did:plc:test",
				TicketRkey:     "rkey1",
				TargetCloneURL: "/nonexistent/repo.git",
				SourceBranch:   trimmedBad,
			})
			if errSource == nil || !strings.Contains(errSource.Error(), "invalid SourceBranch") {
				rt.Fatalf("Prepare(SourceBranch=%q) expected invalid SourceBranch error, got %v", trimmedBad, errSource)
			}
		}
	})
}

func TestPropBranchNameGitCheckRefFormatSoundness(t *testing.T) {
	// Collect a sample of generated valid branch names and verify every single one
	// accepted by isValidBranchName is also accepted by real `git check-ref-format`.
	seen := make(map[string]struct{})
	var refs []string
	rapid.Check(t, func(rt *rapid.T) {
		b := genValidBranchName(rt)
		if isValidBranchName(b) && len(refs) < 20 {
			if _, ok := seen[b]; !ok {
				seen[b] = struct{}{}
				refs = append(refs, "refs/heads/"+b)
			}
		}
	})
	if len(refs) == 0 {
		t.Fatal("no valid branch names generated")
	}

	for _, ref := range refs {
		cmd := exec.Command("git", "check-ref-format", ref)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("git check-ref-format %q rejected branch accepted by isValidBranchName: %v\nstderr: %s", ref, err, stderr.String())
		}
	}
}

func FuzzIsValidBranchName(f *testing.F) {
	seeds := []string{
		"", "@", "main", "feature/foo-bar_1.2", "-flag", "--upload-pack=sh",
		"main:refs/replace/abc", "a..b", "main@{0}", "main~1", "main^2",
		"feat?1", "feat*", "feat[0]", `feat\bar`, "a/b.", "a/.b", "a/b.lock",
		"a.lock/b", "/lead", "trail/", "a//b", "has space", "has\ttab",
		"has\x00nul", "has\x7fdel", "feat@home", "release/v1.0.0",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, name string) {
		got := isValidBranchName(name)
		want := oracleValidBranchName(name)
		if got != want {
			t.Fatalf("isValidBranchName(%q)=%v != oracle=%v", name, got, want)
		}
		if !got {
			return
		}
		// Security invariants that MUST hold for every accepted branch name.
		if name == "" || name == "@" || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") ||
			strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") ||
			strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") ||
			strings.ContainsAny(name, ":^~?*[\\ \t\r\n") {
			t.Fatalf("accepted branch name %q violated security invariant", name)
		}
		for i := 0; i < len(name); i++ {
			if name[i] <= 0x20 || name[i] == 0x7f {
				t.Fatalf("accepted branch name %q contains control/space byte 0x%02x", name, name[i])
			}
		}
		for _, seg := range strings.Split(name, "/") {
			if seg == "" || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".lock") {
				t.Fatalf("accepted branch name %q has illegal segment %q", name, seg)
			}
		}
	})
}
