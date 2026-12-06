package repoconfig

import (
	"bytes"
	"context"
	"crypto/sha256"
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
	maxLSTreeBytes           = 256 * 1024
)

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
}

// CompiledGlob is a pre-parsed, validated glob pattern.
type CompiledGlob struct {
	raw        string
	simple     bool // no '/' and no '**': matches either full path or basename
	hasGlobStr bool // contains '**' segment
	segs       []string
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
	segs := strings.Split(cleaned, "/")
	hasDoublestar := false
	for _, seg := range segs {
		if seg == "**" {
			hasDoublestar = true
			continue
		}
		if _, err := path.Match(seg, "x"); err != nil {
			return CompiledGlob{}, fmt.Errorf("invalid glob pattern %q: %w", pattern, err)
		}
	}
	return CompiledGlob{
		raw:        cleaned,
		hasGlobStr: hasDoublestar,
		segs:       segs,
	}, nil
}

// Match reports whether Git slash-separated filePath matches the compiled glob.
// Edge whitespace in filePath is preserved so filenames with leading/trailing
// spaces are not altered.
func (g CompiledGlob) Match(filePath string) bool {
	cleaned := cleanGitPath(filePath)
	if cleaned == "" || cleaned == "." {
		return false
	}
	if g.simple {
		if ok, _ := path.Match(g.raw, cleaned); ok {
			return true
		}
		ok, _ := path.Match(g.raw, path.Base(cleaned))
		return ok
	}
	fSegs := strings.Split(cleaned, "/")
	if !g.hasGlobStr {
		if len(g.segs) != len(fSegs) {
			return false
		}
		for i := range g.segs {
			ok, _ := path.Match(g.segs[i], fSegs[i])
			if !ok {
				return false
			}
		}
		return true
	}
	return matchSegmentsRolling(g.segs, fSegs)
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
// ignorePatterns, compiling each pattern once.
func FilterPaths(filePaths, ignorePatterns []string) (included, ignored []string) {
	if len(ignorePatterns) == 0 {
		return append([]string(nil), filePaths...), nil
	}
	compiled := make([]CompiledGlob, 0, len(ignorePatterns))
	for _, pat := range ignorePatterns {
		if cg, err := CompileGlob(pat); err == nil {
			compiled = append(compiled, cg)
		}
	}
	if len(compiled) == 0 {
		return append([]string(nil), filePaths...), nil
	}
	for _, fp := range filePaths {
		matched := false
		for _, cg := range compiled {
			if cg.Match(fp) {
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
	return included, ignored
}

// MatchPathInstructions returns all path_instructions rules that match at least
// one file in changedFiles, compiling each rule pattern once.
func MatchPathInstructions(rules []PathInstruction, changedFiles []string) []MatchedPathInstruction {
	if len(rules) == 0 || len(changedFiles) == 0 {
		return nil
	}
	var out []MatchedPathInstruction
	for _, rule := range rules {
		cg, err := CompileGlob(rule.Path)
		if err != nil {
			continue
		}
		var matched []string
		for _, fp := range changedFiles {
			if cg.Match(fp) {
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
	return out
}

// CandidateInstructionPaths returns the ordered list of AGENTS.md and CLAUDE.md
// paths to inspect in the target commit: root files first, followed by ancestor
// directories of changedFiles from shallowest to deepest.
func CandidateInstructionPaths(changedFiles []string) []string {
	candidates := []string{"AGENTS.md", "CLAUDE.md"}
	dirSet := make(map[string]struct{})
	var dirs []string
	for _, fp := range changedFiles {
		clean := cleanGitPath(fp)
		for dir := path.Dir(clean); dir != "." && dir != "/" && dir != ""; dir = path.Dir(dir) {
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
	for _, dir := range dirs {
		candidates = append(candidates, dir+"/AGENTS.md", dir+"/CLAUDE.md")
	}
	return candidates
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
	cfgEntries, err := gitTreeEntriesBatch(ctx, repoDir, ref, []string{ConfigFileName})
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

	relevantFiles, _ := FilterPaths(changedFiles, bundle.Config.IgnorePaths)
	candidates := CandidateInstructionPaths(relevantFiles)

	// 2. Discover which candidate docs actually exist in batched ls-tree calls
	// instead of spawning one git subprocess per candidate.
	existing := make(map[string]treeEntry)
	for i := 0; i < len(candidates); i += lsTreeBatchSize {
		end := min(i+lsTreeBatchSize, len(candidates))
		batch, berr := gitTreeEntriesBatch(ctx, repoDir, ref, candidates[i:end])
		if berr != nil {
			if bundle.ConfigError == "" {
				bundle.ConfigError = fmt.Sprintf("list repository instruction docs: %v", berr)
			}
			break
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
			target := strings.TrimSpace(string(data))
			if target == "" || strings.HasPrefix(target, "/") {
				return nil, false, fmt.Errorf("invalid symlink target %q", target)
			}
			resolved := path.Clean(path.Join(path.Dir(current), target))
			if resolved == "." || resolved == ".." || strings.HasPrefix(resolved, "../") {
				return nil, false, fmt.Errorf("symlink %q escapes repository", current)
			}
			nextEntries, err := gitTreeEntriesBatch(ctx, repoDir, ref, []string{resolved})
			if err != nil {
				return nil, false, err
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

func gitTreeEntriesBatch(ctx context.Context, repoDir, ref string, relPaths []string) (map[string]treeEntry, error) {
	if len(relPaths) == 0 {
		return nil, nil
	}
	args := make([]string, 0, 5+len(relPaths))
	args = append(args, "--literal-pathspecs", "ls-tree", "-l", "-z", ref, "--")
	args = append(args, relPaths...)

	out, _, err := gitcmd.RunCapped(ctx, repoDir, gitcmd.Env(), maxLSTreeBytes, args...)
	if err != nil {
		return nil, err
	}
	entries := make(map[string]treeEntry, len(relPaths))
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
	return entries, nil
}
