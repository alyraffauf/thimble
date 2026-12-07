package repoconfig

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/alyraffauf/thimble/internal/gitcmd"
	"github.com/spf13/viper"
)

const (
	// ConfigFileName is the optional per-repository thimble configuration file
	// loaded from the target branch commit.
	ConfigFileName = ".thimble.toml"

	maxConfigFileBytes       = 64 * 1024
	maxInstructionFileBytes  = 16 * 1024
	maxTotalInstructionBytes = 24 * 1024
	maxPathInstructionBytes  = 4 * 1024
	maxSymlinkTargetBytes    = 4 * 1024
	lsTreeBatchSize          = 64

	// maxGlobSegments caps the number of '/'-separated segments in a compiled
	// pattern (after collapsing consecutive '**' segments).
	maxGlobSegments = 64
	// maxGlobMatchWork bounds the matcher work (one unit per pattern segment
	// per path segment) spent by a single FilterPaths or MatchPathInstructions
	// call, so a large PR combined with many patterns cannot pin a CPU.
	maxGlobMatchWork = 1 << 25
	// maxCandidateDirs and maxCandidateDepth bound the ancestor directories
	// probed for AGENTS.md/CLAUDE.md files.
	maxCandidateDirs  = 512
	maxCandidateDepth = 32
)

// lsTreeByteLimit caps one ls-tree batch's output. It is a variable only so
// tests can force truncation without building multi-megabyte trees.
var lsTreeByteLimit = 256 * 1024

// ErrMatchBudgetExceeded reports that glob matching stopped early because it
// exhausted the per-call work budget.
var ErrMatchBudgetExceeded = errors.New("glob matching work budget exceeded")

// Config holds per-repository review settings parsed from .thimble.toml on the
// target branch commit.
type Config struct {
	IgnorePaths      []string          `mapstructure:"ignore_paths"`
	PathInstructions []PathInstruction `mapstructure:"path_instructions"`
}

// PathInstruction attaches review guidance to files matching Path glob.
type PathInstruction struct {
	Path         string `mapstructure:"path"`
	Instructions string `mapstructure:"instructions"`
}

// InstructionDoc is one AGENTS.md or CLAUDE.md document read from the target branch commit.
type InstructionDoc struct {
	Path      string
	Content   string
	Truncated bool
}

// MatchedPathInstruction pairs a .thimble.toml rule with the changed PR files
// that triggered it.
type MatchedPathInstruction struct {
	Pattern      string
	Instructions string
	MatchedFiles []string
}

// Bundle contains the repository config and base-branch agent instructions
// loaded for a single PR review.
type Bundle struct {
	Config       Config
	Instructions []InstructionDoc
	ConfigError  string
	// Truncated reports that instruction discovery was incomplete (too many
	// candidate directories, ls-tree output cap, or matcher budget), so some
	// AGENTS.md/CLAUDE.md files or ignore rules may have been omitted.
	Truncated bool
	// Warnings explains each reason discovery or matching was incomplete.
	Warnings []string
}

// CompiledGlob is a pre-parsed, validated glob pattern.
type CompiledGlob struct {
	raw                 string
	simple              bool // no '/' and no '**': matches either full path or basename
	hasRecursiveSegment bool // contains a '**' segment
	segments            []string
}

// parsedPath is a cleaned Git path split into segments once so it can be
// matched against many patterns without re-parsing.
type parsedPath struct {
	cleaned  string
	segments []string
}

func parsePath(filePath string) (parsedPath, bool) {
	cleaned := cleanGitPath(filePath)
	if cleaned == "" || cleaned == "." {
		return parsedPath{}, false
	}
	return parsedPath{cleaned: cleaned, segments: strings.Split(cleaned, "/")}, true
}

// CompileGlob parses and validates a glob pattern once.
func CompileGlob(pattern string) (CompiledGlob, error) {
	cleaned := cleanGitPath(strings.TrimSpace(pattern))
	if cleaned == "" || cleaned == "." {
		return CompiledGlob{}, fmt.Errorf("empty glob pattern %q", pattern)
	}
	if !strings.Contains(cleaned, "/") && !strings.Contains(cleaned, "**") {
		if _, err := path.Match(cleaned, "x"); err != nil {
			return CompiledGlob{}, fmt.Errorf("invalid glob pattern %q: %w", pattern, err)
		}
		return CompiledGlob{raw: cleaned, simple: true}, nil
	}
	rawSegments := strings.Split(cleaned, "/")
	// Consecutive '**' segments are equivalent to a single '**'; collapsing
	// them keeps the matcher's work proportional to meaningful segments.
	segments := make([]string, 0, len(rawSegments))
	hasRecursive := false
	for _, seg := range rawSegments {
		if seg == "**" {
			hasRecursive = true
			if len(segments) > 0 && segments[len(segments)-1] == "**" {
				continue
			}
			segments = append(segments, seg)
			continue
		}
		if _, err := path.Match(seg, "x"); err != nil {
			return CompiledGlob{}, fmt.Errorf("invalid glob pattern %q: %w", pattern, err)
		}
		segments = append(segments, seg)
	}
	if len(segments) > maxGlobSegments {
		return CompiledGlob{}, fmt.Errorf("glob pattern %q has more than %d segments", pattern, maxGlobSegments)
	}
	return CompiledGlob{
		raw:                 cleaned,
		hasRecursiveSegment: hasRecursive,
		segments:            segments,
	}, nil
}

// Match reports whether Git slash-separated filePath matches the compiled glob.
// Edge whitespace in filePath is preserved so filenames with leading/trailing
// spaces are not altered.
func (g CompiledGlob) Match(filePath string) bool {
	p, ok := parsePath(filePath)
	if !ok {
		return false
	}
	return g.matchParsed(p)
}

// matchCost is the work charged against a matchBudget for matching p.
func (g CompiledGlob) matchCost(p parsedPath) int64 {
	if g.simple {
		return 2
	}
	return int64(len(g.segments)) * int64(len(p.segments)+1)
}

func (g CompiledGlob) matchParsed(p parsedPath) bool {
	if g.simple {
		if ok, _ := path.Match(g.raw, p.cleaned); ok {
			return true
		}
		ok, _ := path.Match(g.raw, path.Base(p.cleaned))
		return ok
	}
	if !g.hasRecursiveSegment {
		if len(g.segments) != len(p.segments) {
			return false
		}
		for i := range g.segments {
			ok, _ := path.Match(g.segments[i], p.segments[i])
			if !ok {
				return false
			}
		}
		return true
	}
	return matchSegmentsRolling(g.segments, p.segments)
}

// matchBudget meters matcher work for one FilterPaths or
// MatchPathInstructions call.
type matchBudget struct {
	remaining int64
}

func newMatchBudget() *matchBudget {
	return &matchBudget{remaining: maxGlobMatchWork}
}

// match reports whether g matches p, or ok=false when the budget cannot pay
// for the attempt.
func (b *matchBudget) match(g CompiledGlob, p parsedPath) (matched, ok bool) {
	cost := g.matchCost(p)
	if cost > b.remaining {
		b.remaining = 0
		return false, false
	}
	b.remaining -= cost
	return g.matchParsed(p), true
}

func cleanGitPath(p string) string {
	if p == "" {
		return ""
	}
	return strings.TrimPrefix(path.Clean(p), "./")
}

// matchSegmentsRolling matches glob segments containing "**" using O(len(fSegs))
// rolling boolean slices instead of a 2D DP matrix.
func matchSegmentsRolling(pSegs, fSegs []string) bool {
	n := len(fSegs)
	prev := make([]bool, n+1)
	curr := make([]bool, n+1)
	prev[0] = true

	for _, pSeg := range pSegs {
		clear(curr)
		if pSeg == "**" {
			curr[0] = prev[0]
			for j := 1; j <= n; j++ {
				curr[j] = prev[j] || curr[j-1]
			}
		} else {
			for j := 1; j <= n; j++ {
				if prev[j-1] {
					if ok, _ := path.Match(pSeg, fSegs[j-1]); ok {
						curr[j] = true
					}
				}
			}
		}
		prev, curr = curr, prev
	}
	return prev[n]
}

// ParseConfig parses a .thimble.toml document into a normalized Config,
// validating glob patterns up front.
func ParseConfig(raw []byte) (Config, error) {
	if len(raw) > maxConfigFileBytes {
		return Config{}, fmt.Errorf("%s exceeds %d byte limit", ConfigFileName, maxConfigFileBytes)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return Config{}, nil
	}
	v := viper.New()
	v.SetConfigType("toml")
	if err := v.ReadConfig(bytes.NewReader(raw)); err != nil {
		return Config{}, fmt.Errorf("parse %s: %w", ConfigFileName, err)
	}
	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return Config{}, fmt.Errorf("decode %s: %w", ConfigFileName, err)
	}

	cleanedIgnores := make([]string, 0, len(cfg.IgnorePaths))
	for _, p := range cfg.IgnorePaths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, err := CompileGlob(p); err != nil {
			return Config{}, fmt.Errorf("ignore_paths: %w", err)
		}
		cleanedIgnores = append(cleanedIgnores, p)
	}
	cfg.IgnorePaths = cleanedIgnores

	cleanedRules := make([]PathInstruction, 0, len(cfg.PathInstructions))
	for _, rule := range cfg.PathInstructions {
		rule.Path = strings.TrimSpace(rule.Path)
		rule.Instructions = strings.TrimSpace(rule.Instructions)
		if rule.Path == "" || rule.Instructions == "" {
			continue
		}
		if _, err := CompileGlob(rule.Path); err != nil {
			return Config{}, fmt.Errorf("path_instructions: %w", err)
		}
		if len(rule.Instructions) > maxPathInstructionBytes {
			clipped, _ := gitcmd.ClipUTF8(rule.Instructions, maxPathInstructionBytes)
			rule.Instructions = clipped + "\n...[truncated]"
		}
		cleanedRules = append(cleanedRules, rule)
	}
	cfg.PathInstructions = cleanedRules
	return cfg, nil
}

// MatchGlob reports whether Git slash-separated filePath matches pattern.
// Patterns support '*', '?', and '**' (matching zero or more path segments).
// Patterns without '/' or '**' match either the full path or the basename.
// Backslashes and edge whitespace in filePath are preserved literally.
func MatchGlob(pattern, filePath string) bool {
	compiled, err := CompileGlob(pattern)
	if err != nil {
		return false
	}
	return compiled.Match(filePath)
}

// FilterPaths splits filePaths into included and ignored lists according to
// ignorePatterns, compiling each pattern and parsing each path once.
//
// Matching is bounded by a work budget. When it runs out, FilterPaths stops
// matching, keeps every not-yet-classified path in included (so the review
// sees more files, never fewer), and returns ErrMatchBudgetExceeded.
func FilterPaths(filePaths, ignorePatterns []string) (included, ignored []string, err error) {
	compiled := compilePatterns(ignorePatterns)
	if len(compiled) == 0 {
		return append([]string(nil), filePaths...), nil, nil
	}
	budget := newMatchBudget()
	for i, fp := range filePaths {
		p, ok := parsePath(fp)
		if !ok {
			included = append(included, fp)
			continue
		}
		matched := false
		for _, cg := range compiled {
			hit, paid := budget.match(cg, p)
			if !paid {
				included = append(included, filePaths[i:]...)
				return included, ignored, fmt.Errorf("ignore_paths: %w after %d of %d files", ErrMatchBudgetExceeded, i, len(filePaths))
			}
			if hit {
				matched = true
				break
			}
		}
		if matched {
			ignored = append(ignored, fp)
		} else {
			included = append(included, fp)
		}
	}
	return included, ignored, nil
}

func compilePatterns(patterns []string) []CompiledGlob {
	compiled := make([]CompiledGlob, 0, len(patterns))
	for _, pat := range patterns {
		if cg, err := CompileGlob(pat); err == nil {
			compiled = append(compiled, cg)
		}
	}
	return compiled
}

// MatchPathInstructions returns all path_instructions rules that match at least
// one file in changedFiles, compiling each rule pattern and parsing each path
// once.
//
// Matching is bounded by a work budget. When it runs out, the rules matched so
// far are returned together with ErrMatchBudgetExceeded.
func MatchPathInstructions(rules []PathInstruction, changedFiles []string) ([]MatchedPathInstruction, error) {
	if len(rules) == 0 || len(changedFiles) == 0 {
		return nil, nil
	}
	parsed := make([]parsedPath, len(changedFiles))
	valid := make([]bool, len(changedFiles))
	for i, fp := range changedFiles {
		parsed[i], valid[i] = parsePath(fp)
	}
	budget := newMatchBudget()
	var out []MatchedPathInstruction
	for ruleIdx, rule := range rules {
		cg, err := CompileGlob(rule.Path)
		if err != nil {
			continue
		}
		var matched []string
		for i, fp := range changedFiles {
			if !valid[i] {
				continue
			}
			hit, paid := budget.match(cg, parsed[i])
			if !paid {
				return out, fmt.Errorf("path_instructions: %w after %d of %d rules", ErrMatchBudgetExceeded, ruleIdx, len(rules))
			}
			if hit {
				matched = append(matched, fp)
			}
		}
		if len(matched) > 0 {
			out = append(out, MatchedPathInstruction{
				Pattern:      rule.Path,
				Instructions: rule.Instructions,
				MatchedFiles: matched,
			})
		}
	}
	return out, nil
}

// CandidateInstructionPaths returns the ordered list of AGENTS.md and CLAUDE.md
// paths to inspect in the target commit: root files first, followed by ancestor
// directories of changedFiles from shallowest to deepest.
//
// Only ancestors up to maxCandidateDepth segments deep are considered, and at
// most maxCandidateDirs directories (the shallowest, then lexically first) are
// returned. truncated reports whether either bound dropped a directory.
func CandidateInstructionPaths(changedFiles []string) (candidates []string, truncated bool) {
	candidates = []string{"AGENTS.md", "CLAUDE.md"}
	dirSet := make(map[string]struct{})
	var dirs []string
	for _, fp := range changedFiles {
		clean := cleanGitPath(fp)
		depth := 0
		for i := 0; i < len(clean); i++ {
			if clean[i] != '/' {
				continue
			}
			dir := clean[:i]
			if dir == "" || dir == "." {
				// A leading '/' produces no ancestor directory.
				continue
			}
			depth++
			if depth > maxCandidateDepth {
				truncated = true
				break
			}
			if _, ok := dirSet[dir]; !ok {
				dirSet[dir] = struct{}{}
				dirs = append(dirs, dir)
			}
		}
	}
	slices.SortFunc(dirs, func(a, b string) int {
		da := strings.Count(a, "/")
		db := strings.Count(b, "/")
		if da != db {
			return da - db
		}
		return strings.Compare(a, b)
	})
	if len(dirs) > maxCandidateDirs {
		dirs = dirs[:maxCandidateDirs]
		truncated = true
	}
	for _, dir := range dirs {
		candidates = append(candidates, dir+"/AGENTS.md", dir+"/CLAUDE.md")
	}
	return candidates, truncated
}

type treeEntry struct {
	mode string
	oid  string
	size int64
}

// LoadFromGit reads .thimble.toml and AGENTS.md/CLAUDE.md files exclusively
// from git ref (the verified target branch commit) so PR head edits cannot
// tamper with review rules or ignore lists.
func LoadFromGit(ctx context.Context, repoDir, ref string, changedFiles []string) Bundle {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.HasPrefix(ref, "-") || strings.TrimSpace(repoDir) == "" {
		return Bundle{}
	}

	var bundle Bundle
	// 1. Load .thimble.toml first so ignore_paths can filter changedFiles before
	// scanning nested instruction directories.
	cfgEntries, cfgListTruncated, err := gitTreeEntriesBatch(ctx, repoDir, ref, []string{ConfigFileName})
	if err == nil && cfgListTruncated {
		err = fmt.Errorf("ls-tree output exceeds %d byte limit", lsTreeByteLimit)
	}
	if err != nil {
		bundle.ConfigError = fmt.Sprintf("read %s metadata: %v", ConfigFileName, err)
	} else if entry, found := cfgEntries[ConfigFileName]; found {
		rawCfg, truncated, err := readGitEntryBounded(ctx, repoDir, ref, ConfigFileName, entry, maxConfigFileBytes)
		if err != nil {
			bundle.ConfigError = fmt.Sprintf("read %s: %v", ConfigFileName, err)
		} else if truncated {
			bundle.ConfigError = fmt.Sprintf("%s exceeds %d byte limit", ConfigFileName, maxConfigFileBytes)
		} else {
			cfg, err := ParseConfig(rawCfg)
			if err != nil {
				bundle.ConfigError = err.Error()
			} else {
				bundle.Config = cfg
			}
		}
	}

	relevantFiles, _, filterErr := FilterPaths(changedFiles, bundle.Config.IgnorePaths)
	if filterErr != nil {
		bundle.markTruncated(fmt.Sprintf("instruction discovery: %v", filterErr))
	}
	candidates, candidatesTruncated := CandidateInstructionPaths(relevantFiles)
	if candidatesTruncated {
		bundle.markTruncated(fmt.Sprintf("instruction discovery limited to %d directories up to %d levels deep", maxCandidateDirs, maxCandidateDepth))
	}

	// 2. Discover which candidate docs actually exist in batched ls-tree calls
	// instead of spawning one git subprocess per candidate.
	existing := make(map[string]treeEntry)
	for i := 0; i < len(candidates); i += lsTreeBatchSize {
		end := min(i+lsTreeBatchSize, len(candidates))
		batch, batchTruncated, berr := gitTreeEntriesBatch(ctx, repoDir, ref, candidates[i:end])
		if berr != nil {
			if bundle.ConfigError == "" {
				bundle.ConfigError = fmt.Sprintf("list repository instruction docs: %v", berr)
			}
			break
		}
		if batchTruncated {
			bundle.markTruncated(fmt.Sprintf("instruction discovery: ls-tree output exceeded %d byte limit", lsTreeByteLimit))
		}
		for k, v := range batch {
			existing[k] = v
		}
	}

	seenHashes := make(map[[32]byte]struct{})
	totalBytes := 0
	for _, rel := range candidates {
		if totalBytes >= maxTotalInstructionBytes {
			break
		}
		entry, ok := existing[rel]
		if !ok {
			continue
		}
		budget := maxInstructionFileBytes
		if remaining := maxTotalInstructionBytes - totalBytes; remaining < budget {
			budget = remaining
		}
		raw, truncated, err := readGitEntryBounded(ctx, repoDir, ref, rel, entry, budget)
		if err != nil {
			continue
		}
		content := strings.TrimSpace(string(raw))
		if content == "" {
			continue
		}
		sum := sha256.Sum256([]byte(content))
		if _, dup := seenHashes[sum]; dup {
			continue
		}
		seenHashes[sum] = struct{}{}

		if len(content) > budget {
			content, _ = gitcmd.ClipUTF8(content, budget)
			truncated = true
		}
		totalBytes += len(content)
		bundle.Instructions = append(bundle.Instructions, InstructionDoc{
			Path:      rel,
			Content:   content,
			Truncated: truncated,
		})
	}

	return bundle
}

func (b *Bundle) markTruncated(reason string) {
	b.Truncated = true
	if !slices.Contains(b.Warnings, reason) {
		b.Warnings = append(b.Warnings, reason)
	}
}

// readGitEntryBounded reads up to maxBytes of a tree entry, following in-repo
// symlinks up to 3 hops without escaping the repository tree.
func readGitEntryBounded(ctx context.Context, repoDir, ref, relPath string, entry treeEntry, maxBytes int) ([]byte, bool, error) {
	current := relPath
	curEntry := entry
	env := gitcmd.Env()
	for hop := 0; hop < 4; hop++ {
		if curEntry.mode == "120000" {
			if curEntry.size > maxSymlinkTargetBytes {
				return nil, false, fmt.Errorf("symlink target %q exceeds %d bytes", current, maxSymlinkTargetBytes)
			}
			data, _, err := gitcmd.RunCapped(ctx, repoDir, env, maxSymlinkTargetBytes, "cat-file", "blob", curEntry.oid)
			if err != nil {
				return nil, false, err
			}
			// Git stores the exact link target bytes; whitespace is part of
			// the target name and must not be trimmed.
			target := string(data)
			if target == "" || strings.HasPrefix(target, "/") || strings.ContainsRune(target, 0) {
				return nil, false, fmt.Errorf("invalid symlink target %q", target)
			}
			resolved := path.Clean(path.Join(path.Dir(current), target))
			if resolved == "." || resolved == ".." || strings.HasPrefix(resolved, "../") {
				return nil, false, fmt.Errorf("symlink %q escapes repository", current)
			}
			nextEntries, listTruncated, err := gitTreeEntriesBatch(ctx, repoDir, ref, []string{resolved})
			if err != nil {
				return nil, false, err
			}
			if listTruncated {
				return nil, false, fmt.Errorf("ls-tree output for %q exceeds %d byte limit", resolved, lsTreeByteLimit)
			}
			next, ok := nextEntries[resolved]
			if !ok {
				return nil, false, os.ErrNotExist
			}
			current = resolved
			curEntry = next
			continue
		}
		data, hitCap, err := gitcmd.RunCapped(ctx, repoDir, env, maxBytes, "cat-file", "blob", curEntry.oid)
		if err != nil {
			return nil, false, err
		}
		truncated := hitCap || (curEntry.size >= 0 && curEntry.size > int64(maxBytes))
		if truncated {
			clipped, _ := gitcmd.ClipUTF8(string(data), maxBytes)
			data = []byte(clipped)
		}
		return data, truncated, nil
	}
	return nil, false, fmt.Errorf("symlink loop resolving %q", relPath)
}

// gitTreeEntriesBatch lists blob entries for relPaths at ref. truncated
// reports that ls-tree output hit lsTreeByteLimit; the partial trailing record
// is discarded and some requested paths may be missing from entries.
func gitTreeEntriesBatch(ctx context.Context, repoDir, ref string, relPaths []string) (entries map[string]treeEntry, truncated bool, err error) {
	if len(relPaths) == 0 {
		return nil, false, nil
	}
	args := make([]string, 0, 5+len(relPaths))
	args = append(args, "--literal-pathspecs", "ls-tree", "-l", "-z", ref, "--")
	args = append(args, relPaths...)

	out, truncated, err := gitcmd.RunCapped(ctx, repoDir, gitcmd.Env(), lsTreeByteLimit, args...)
	if err != nil {
		return nil, false, err
	}
	if truncated {
		// Keep only complete NUL-terminated records.
		if idx := bytes.LastIndexByte(out, 0); idx >= 0 {
			out = out[:idx+1]
		} else {
			out = nil
		}
	}
	entries = make(map[string]treeEntry, len(relPaths))
	for _, entry := range bytes.Split(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		// Format: "<mode> <type> <oid> <size>\t<path>"
		meta, entryPath, found := bytes.Cut(entry, []byte{'\t'})
		if !found {
			continue
		}
		fields := strings.Fields(string(meta))
		if len(fields) != 4 || fields[1] != "blob" {
			continue
		}
		parsedSize := int64(-1)
		if fields[3] != "-" {
			if n, serr := strconv.ParseInt(fields[3], 10, 64); serr == nil {
				parsedSize = n
			}
		}
		entries[string(entryPath)] = treeEntry{
			mode: fields[0],
			oid:  fields[2],
			size: parsedSize,
		}
	}
	return entries, truncated, nil
}
