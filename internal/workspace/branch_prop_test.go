package workspace

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// gitAcceptsBranch reports whether real `git check-ref-format` accepts
// refs/heads/<name>. Git is the reference implementation of ref-name rules,
// so the tests compare against it instead of a hand-copied oracle.
func gitAcceptsBranch(tb testing.TB, name string) bool {
	tb.Helper()
	//nolint:gosec // test oracle invokes fixed git binary with generated branch name
	cmd := exec.CommandContext(tb.Context(), "git", "check-ref-format", "refs/heads/"+name)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false
	}
	tb.Fatalf("git check-ref-format %q: %v\nstderr: %s", name, err, stderr.String())
	return false
}

// thimbleStricterThanGit lists the branch names Thimble deliberately rejects
// even though Git accepts them under refs/heads/:
//   - a leading '-' would be parsed as an option when the bare branch name is
//     passed to git fetch/rev-parse;
//   - "@" alone is Git's shorthand for HEAD in revision expressions.
func thimbleStricterThanGit(name string) bool {
	return strings.HasPrefix(name, "-") || name == "@"
}

func genValidBranchSegment(t *rapid.T) string {
	// Safe segment alphabet: alnum, '-', '_', '.', '@' (carefully avoiding leading '.', '..', '@{', trailing '.lock').
	first := rapid.SampledFrom([]string{"a", "b", "m", "f", "v", "1", "9", "_", "é", "日"}).Draw(t, "segFirst")
	bodyLen := rapid.IntRange(0, 8).Draw(t, "segBodyLen")
	var b strings.Builder
	b.WriteString(first)
	chars := []string{"a", "b", "z", "0", "9", "-", "_", ".", "@", "é"}
	for range bodyLen {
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

// TestPropBranchNameGitDifferential compares isValidBranchName with
// `git check-ref-format refs/heads/<name>` on a bounded sample of valid,
// single-defect, and arbitrary names. Thimble must never accept a name Git
// rejects, and may reject a Git-valid name only for the documented stricter
// rules in thimbleStricterThanGit.
func TestPropBranchNameGitDifferential(t *testing.T) {
	// Each check spawns git once; keep the default run to ~150 names.
	restore := withBoundedRapid(t, 150, 30)
	defer restore()

	rapid.Check(t, func(rt *rapid.T) {
		var name string
		switch rapid.IntRange(0, 2).Draw(rt, "kind") {
		case 0:
			name = genValidBranchName(rt)
		case 1:
			name = genSingleDefectBranchName(rt)
		default:
			// exec arguments cannot carry NUL bytes.
			name = strings.ReplaceAll(rapid.String().Draw(rt, "arb"), "\x00", "")
		}
		got := isValidBranchName(name)
		if strings.ContainsRune(name, 0) {
			// exec arguments cannot carry NUL, so git is no oracle here; a
			// NUL can never be part of a ref, so Thimble must reject it.
			if got {
				rt.Fatalf("isValidBranchName(%q)=true for a name containing NUL", name)
			}
			return
		}
		gitOK := gitAcceptsBranch(t, name)
		switch {
		case got && !gitOK:
			rt.Fatalf("isValidBranchName(%q)=true but git check-ref-format rejects it", name)
		case !got && gitOK && !thimbleStricterThanGit(name):
			rt.Fatalf("isValidBranchName(%q)=false but git accepts it and no documented stricter rule applies", name)
		case got && thimbleStricterThanGit(name):
			rt.Fatalf("isValidBranchName(%q)=true despite stricter rule", name)
		}
	})
}

func TestBranchNameStricterRulesAreGitValid(t *testing.T) {
	// Pin the documented divergences: Git accepts these, Thimble rejects them.
	for _, name := range []string{"-flag", "--upload-pack=sh", "@"} {
		if !gitAcceptsBranch(t, name) {
			t.Fatalf("git now rejects %q; drop it from thimbleStricterThanGit", name)
		}
		if isValidBranchName(name) {
			t.Fatalf("isValidBranchName(%q)=true, want stricter rejection", name)
		}
	}
}

func TestPropBranchNamePrepareReject(t *testing.T) {
	mgr := NewManager(t.TempDir())
	ctx := context.Background()

	rapid.Check(t, func(rt *rapid.T) {
		valid := genValidBranchName(rt)
		if !isValidBranchName(valid) {
			rt.Fatalf("isValidBranchName rejected valid branch %q", valid)
		}

		bad := genSingleDefectBranchName(rt)
		if isValidBranchName(bad) {
			rt.Fatalf("isValidBranchName ACCEPTED mutated invalid branch %q", bad)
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
		if !isValidBranchName(name) {
			return
		}
		// Security invariants that MUST hold for every accepted branch name.
		if name == "" || name == "@" || strings.HasPrefix(name, "-") || strings.HasPrefix(name, "/") ||
			strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".") ||
			strings.Contains(name, "..") || strings.Contains(name, "//") || strings.Contains(name, "@{") ||
			strings.ContainsAny(name, ":^~?*[\\ \t\r\n") {
			t.Fatalf("accepted branch name %q violated security invariant", name)
		}
		for i := range len(name) {
			if name[i] <= 0x20 || name[i] == 0x7f {
				t.Fatalf("accepted branch name %q contains control/space byte 0x%02x", name, name[i])
			}
		}
		for seg := range strings.SplitSeq(name, "/") {
			if seg == "" || strings.HasPrefix(seg, ".") || strings.HasSuffix(seg, ".lock") {
				t.Fatalf("accepted branch name %q has illegal segment %q", name, seg)
			}
		}
	})
}
