package repoconfig

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"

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

// ParseConfig parses a .thimble.toml document into a normalized Config.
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
		if p != "" {
			cleanedIgnores = append(cleanedIgnores, p)
		}
	}
	cfg.IgnorePaths = cleanedIgnores

	cleanedRules := make([]PathInstruction, 0, len(cfg.PathInstructions))
	for _, rule := range cfg.PathInstructions {
		rule.Path = strings.TrimSpace(rule.Path)
		rule.Instructions = strings.TrimSpace(rule.Instructions)
		if rule.Path == "" || rule.Instructions == "" {
			continue
		}
		if len(rule.Instructions) > maxPathInstructionBytes {
			rule.Instructions = trimUTF8(rule.Instructions, maxPathInstructionBytes) + "\n...[truncated]"
		}
		cleanedRules = append(cleanedRules, rule)
	}
	cfg.PathInstructions = cleanedRules
	return cfg, nil
}

// MatchGlob reports whether Git slash-separated filePath matches pattern.
// Patterns support '*', '?', and '**' (matching zero or more path segments).
// Patterns without '/' or '**' match either the full path or the basename.
// Backslashes in filePath are preserved as literal filename characters.
func MatchGlob(pattern, filePath string) bool {
	pattern = strings.TrimPrefix(path.Clean(strings.TrimSpace(pattern)), "./")
	filePath = strings.TrimPrefix(path.Clean(strings.TrimSpace(filePath)), "./")
	if pattern == "" || pattern == "." || filePath == "" || filePath == "." {
		return false
	}

	if !strings.Contains(pattern, "/") && !strings.Contains(pattern, "**") {
		if ok, _ := path.Match(pattern, filePath); ok {
			return true
		}
		ok, _ := path.Match(pattern, path.Base(filePath))
		return ok
	}

	pSegs := strings.Split(pattern, "/")
	fSegs := strings.Split(filePath, "/")
	return matchSegments(pSegs, fSegs)
}

func matchSegments(pSegs, fSegs []string) bool {
	m, n := len(pSegs), len(fSegs)
	dp := make([][]bool, m+1)
	for i := range dp {
		dp[i] = make([]bool, n+1)
	}
	dp[0][0] = true
	for i := 1; i <= m; i++ {
		if pSegs[i-1] == "**" {
			dp[i][0] = dp[i-1][0]
		}
	}
	for i := 1; i <= m; i++ {
		for j := 1; j <= n; j++ {
			if pSegs[i-1] == "**" {
				// '**' matches zero segments (dp[i-1][j]) or consumes one segment (dp[i][j-1]).
				dp[i][j] = dp[i-1][j] || dp[i][j-1]
				continue
			}
			if ok, _ := path.Match(pSegs[i-1], fSegs[j-1]); ok {
				dp[i][j] = dp[i-1][j-1]
			}
		}
	}
	return dp[m][n]
}

// FilterPaths splits filePaths into included and ignored lists according to
// ignorePatterns.
func FilterPaths(filePaths, ignorePatterns []string) (included, ignored []string) {
	if len(ignorePatterns) == 0 {
		return append([]string(nil), filePaths...), nil
	}
	for _, fp := range filePaths {
		matched := false
		for _, pat := range ignorePatterns {
			if MatchGlob(pat, fp) {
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
// one file in changedFiles.
func MatchPathInstructions(rules []PathInstruction, changedFiles []string) []MatchedPathInstruction {
	if len(rules) == 0 || len(changedFiles) == 0 {
		return nil
	}
	var out []MatchedPathInstruction
	for _, rule := range rules {
		var matched []string
		for _, fp := range changedFiles {
			if MatchGlob(rule.Path, fp) {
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
		clean := strings.TrimPrefix(path.Clean(strings.TrimSpace(fp)), "./")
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

// LoadFromGit reads .thimble.toml and AGENTS.md/CLAUDE.md files exclusively
// from git ref (the verified target branch commit) so PR head edits cannot
// tamper with review rules or ignore lists.
func LoadFromGit(ctx context.Context, repoDir, ref string, changedFiles []string) Bundle {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.HasPrefix(ref, "-") || strings.TrimSpace(repoDir) == "" {
		return Bundle{}
	}

	var bundle Bundle
	if rawCfg, truncated, ok := readGitFileBounded(ctx, repoDir, ref, ConfigFileName, maxConfigFileBytes); ok {
		if truncated {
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

	seenHashes := make(map[[32]byte]struct{})
	totalBytes := 0
	for _, rel := range CandidateInstructionPaths(changedFiles) {
		if totalBytes >= maxTotalInstructionBytes {
			break
		}
		budget := maxInstructionFileBytes
		if remaining := maxTotalInstructionBytes - totalBytes; remaining < budget {
			budget = remaining
		}
		raw, truncated, ok := readGitFileBounded(ctx, repoDir, ref, rel, budget)
		if !ok {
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
			content = trimUTF8(content, budget)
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

// readGitFileBounded reads up to maxBytes of a regular file from ref:relPath,
// following in-repo symlinks up to 3 hops without escaping the repository tree
// and without buffering oversized blobs into memory.
func readGitFileBounded(ctx context.Context, repoDir, ref, relPath string, maxBytes int) ([]byte, bool, bool) {
	current := relPath
	for hop := 0; hop < 4; hop++ {
		mode, oid, size, ok := gitTreeEntry(ctx, repoDir, ref, current)
		if !ok {
			return nil, false, false
		}
		if mode == "120000" {
			if size > maxSymlinkTargetBytes {
				return nil, false, false
			}
			data, _, err := runGitBytesBounded(ctx, repoDir, maxSymlinkTargetBytes, "cat-file", "blob", oid)
			if err != nil {
				return nil, false, false
			}
			target := strings.TrimSpace(string(data))
			if target == "" || strings.HasPrefix(target, "/") {
				return nil, false, false
			}
			resolved := path.Clean(path.Join(path.Dir(current), target))
			if resolved == "." || resolved == ".." || strings.HasPrefix(resolved, "../") {
				return nil, false, false
			}
			current = resolved
			continue
		}
		data, hitCap, err := runGitBytesBounded(ctx, repoDir, maxBytes, "cat-file", "blob", oid)
		if err != nil {
			return nil, false, false
		}
		truncated := hitCap || (size >= 0 && size > int64(maxBytes))
		if truncated {
			data = []byte(trimUTF8(string(data), maxBytes))
		}
		return data, truncated, true
	}
	return nil, false, false
}

func gitTreeEntry(ctx context.Context, repoDir, ref, relPath string) (mode, oid string, size int64, ok bool) {
	out, _, err := runGitBytesBounded(ctx, repoDir, 8*1024, "--literal-pathspecs", "ls-tree", "-l", "-z", ref, "--", relPath)
	if err != nil || len(out) == 0 {
		return "", "", 0, false
	}
	for _, entry := range bytes.Split(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		// Format: "<mode> <type> <oid> <size>\t<path>"
		meta, entryPath, found := bytes.Cut(entry, []byte{'\t'})
		if !found || string(entryPath) != relPath {
			continue
		}
		fields := strings.Fields(string(meta))
		if len(fields) != 4 || fields[1] != "blob" {
			return "", "", 0, false
		}
		parsedSize := int64(-1)
		if fields[3] != "-" {
			if n, serr := strconv.ParseInt(fields[3], 10, 64); serr == nil {
				parsedSize = n
			}
		}
		return fields[0], fields[2], parsedSize, true
	}
	return "", "", 0, false
}

func runGitBytesBounded(ctx context.Context, dir string, maxBytes int, args ...string) ([]byte, bool, error) {
	cmdCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, false, err
	}

	limit := int64(maxBytes) + 1
	data, readErr := io.ReadAll(io.LimitReader(stdoutPipe, limit))
	truncated := len(data) > maxBytes
	if truncated {
		data = data[:maxBytes]
		cancel()
	}
	waitErr := cmd.Wait()
	if readErr != nil && !truncated {
		return nil, false, readErr
	}
	if waitErr != nil && !truncated {
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, false, ctx.Err()
		}
		return nil, false, fmt.Errorf("git %s: %w (%s)", strings.Join(args, " "), waitErr, strings.TrimSpace(stderr.String()))
	}
	return data, truncated, nil
}

func trimUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && (s[end]&0xC0) == 0x80 {
		end--
	}
	return s[:end]
}
