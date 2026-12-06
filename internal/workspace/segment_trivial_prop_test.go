package workspace

import (
	"path/filepath"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

func TestPropCollisionResistantSegment(t *testing.T) {
	mgr := NewManager(t.TempDir())

	rapid.Check(t, func(rt *rapid.T) {
		// Mix arbitrary strings, adversarial path-traversal strings, and near-collision pairs.
		a := rapid.OneOf(
			rapid.String(),
			rapid.SampledFrom([]string{
				"", ".", "..", "../..", "../../etc/passwd", "/", "\\", "a/b", "a:b", "a?b",
				"___", "   ", "\x00", "did:plc:abc/../../escape",
				strings.Repeat("a", 50) + "1",
				strings.Repeat("a", 50) + "2",
			}),
			rapid.StringN(0, 120, 200),
		).Draw(rt, "a")

		segA := collisionResistantSegment(a)
		// Determinism.
		if segA2 := collisionResistantSegment(a); segA != segA2 {
			rt.Fatalf("non-deterministic segment for %q: %q vs %q", a, segA, segA2)
		}

		// Path-traversal safety & bounded length invariants.
		// Minimum: 1 char prefix (or "id"=2) + "-" + 24 hex chars = 26; Max: 40 + 1 + 24 = 65.
		if len(segA) < 26 || len(segA) > 65 {
			rt.Fatalf("segment %q for %q out of expected length bounds [26,65]: len=%d", segA, a, len(segA))
		}
		if segA == "" || segA == "." || segA == ".." {
			rt.Fatalf("unsafe segment %q for %q", segA, a)
		}
		if strings.ContainsAny(segA, "/\\.\x00 \t\r\n") {
			rt.Fatalf("segment %q for %q contains unsafe path character", segA, a)
		}
		for i := 0; i < len(segA); i++ {
			c := segA[i]
			ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
			if !ok {
				rt.Fatalf("segment %q for %q contains non-safe byte 0x%02x", segA, a, c)
			}
		}
		if filepath.Base(segA) != segA || filepath.Clean(segA) != segA {
			rt.Fatalf("segment %q is not a clean single path element", segA)
		}

		// Injectivity on distinct inputs (including adversarial pairs with identical sanitized prefixes).
		b := rapid.OneOf(
			rapid.String(),
			rapid.Just(a+"x"),
			rapid.Just(a+"/"),
			rapid.Just(a+":"),
			rapid.Just(strings.ReplaceAll(a, "/", ":")),
			rapid.Just(strings.Repeat("x", 45)+a),
		).Draw(rt, "b")
		if a != b {
			segB := collisionResistantSegment(b)
			if segA == segB {
				rt.Fatalf("collision between distinct inputs %q and %q -> %q", a, b, segA)
			}
		}

		// CheckoutDir must always stay strictly inside <root>/checkouts.
		checkout := mgr.CheckoutDir(a, b)
		checkoutsRoot := filepath.Join(mgr.root, "checkouts")
		rel, err := filepath.Rel(checkoutsRoot, checkout)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			rt.Fatalf("CheckoutDir(%q, %q) = %q escaped %q (rel=%q, err=%v)", a, b, checkout, checkoutsRoot, rel, err)
		}
	})
}

func oracleIsTrivialDiff(hasPinned, statsUnknown, truncated bool, changedCount, added, deleted int) bool {
	if !hasPinned || statsUnknown || truncated {
		return false
	}
	return changedCount <= 1 && (added+deleted) <= 20
}

func TestPropIsTrivialDiffOracle(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		hasPinned := rapid.Bool().Draw(rt, "hasPinned")
		statsUnknown := rapid.Bool().Draw(rt, "statsUnknown")
		truncated := rapid.Bool().Draw(rt, "truncated")
		// Bias file count & line totals tightly around boundaries {0,1,2} and {19,20,21}.
		changedCount := rapid.OneOf(
			rapid.IntRange(0, 3),
			rapid.IntRange(0, 20),
		).Draw(rt, "changedCount")
		ignoredCount := rapid.IntRange(0, 10).Draw(rt, "ignoredCount")
		added := rapid.OneOf(rapid.IntRange(0, 22), rapid.IntRange(0, 500)).Draw(rt, "added")
		deleted := rapid.OneOf(rapid.IntRange(0, 22), rapid.IntRange(0, 500)).Draw(rt, "deleted")

		changed := make([]string, changedCount)
		for i := range changed {
			changed[i] = "file.go"
		}
		ignored := make([]string, ignoredCount)
		for i := range ignored {
			ignored[i] = "vendor/ignored.go"
		}

		p := Prepared{
			HasPinnedDiff: hasPinned,
			StatsUnknown:  statsUnknown,
			DiffTruncated: truncated,
			ChangedFiles:  changed,
			IgnoredFiles:  ignored,
			AddedLines:    added,
			DeletedLines:  deleted,
		}
		got := p.IsTrivialDiff()
		want := oracleIsTrivialDiff(hasPinned, statsUnknown, truncated, changedCount, added, deleted)
		if got != want {
			rt.Fatalf("IsTrivialDiff()=%v want=%v for %+v", got, want, p)
		}
	})
}

func TestPropIsValidHexOID(t *testing.T) {
	hexDigits := []rune("0123456789abcdefABCDEF")

	rapid.Check(t, func(rt *rapid.T) {
		// Constructive valid SHA-1 (40) or SHA-256 (64) hex OID.
		oidLen := rapid.SampledFrom([]int{40, 64}).Draw(rt, "oidLen")
		valid := rapid.StringOfN(rapid.SampledFrom(hexDigits), oidLen, oidLen, oidLen).Draw(rt, "validOID")
		if !isValidHexOID(valid) {
			rt.Fatalf("isValidHexOID rejected valid %d-char hex OID %q", oidLen, valid)
		}

		// Single-defect mutation must be rejected.
		defect := rapid.IntRange(0, 4).Draw(rt, "oidDefect")
		var bad string
		switch defect {
		case 0:
			bad = valid[:len(valid)-1] // too short by 1
		case 1:
			bad = valid + "a" // too long by 1
		case 2:
			pos := rapid.IntRange(0, len(valid)-1).Draw(rt, "pos")
			nonHex := rapid.SampledFrom([]byte{'g', 'G', 'z', '-', ' ', '/', '\n', '.'}).Draw(rt, "nonHex")
			b := []byte(valid)
			b[pos] = nonHex
			bad = string(b)
		case 3:
			bad = "-" + valid[1:]
		default:
			bad = ""
		}
		if isValidHexOID(bad) {
			rt.Fatalf("isValidHexOID accepted invalid OID %q", bad)
		}
	})
}
