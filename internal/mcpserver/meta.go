package mcpserver

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/alyraffauf/thimble/internal/atomicfile"
	"github.com/alyraffauf/thimble/internal/reviewformat"
)

// ServerName is the MCP server identifier exposed to ACP harnesses.
const ServerName = "thimble"

// SessionContext carries live ACP model/harness provenance and optional target
// PR restrictions from thimble's ACP runner to the built-in `thimble mcp`
// subprocess.
type SessionContext struct {
	Meta           reviewformat.Meta `json:"meta"`
	AllowedRepoDID string            `json:"allowed_repo_did,omitempty"`
	AllowedRepos   []string          `json:"allowed_repos,omitempty"`
	AllowedRkey    string            `json:"allowed_rkey,omitempty"`
	PatchURI       string            `json:"patch_uri,omitempty"`
	PatchCID       string            `json:"patch_cid,omitempty"`
}

// AllowsTarget verifies that a comment_on_pull_request call targets the PR
// assigned to this review session when target scoping is configured.
func (sc SessionContext) AllowsTarget(repo, rkey string) error {
	repo = strings.TrimSpace(repo)
	rkey = strings.TrimSpace(rkey)
	if len(sc.AllowedRepos) > 0 || strings.TrimSpace(sc.AllowedRepoDID) != "" {
		matched := false
		if strings.TrimSpace(sc.AllowedRepoDID) != "" && strings.EqualFold(repo, strings.TrimSpace(sc.AllowedRepoDID)) {
			matched = true
		}
		for _, allowed := range sc.AllowedRepos {
			if strings.EqualFold(repo, strings.TrimSpace(allowed)) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("comment_on_pull_request is scoped to %v; refusing repo %q", sc.AllowedRepos, repo)
		}
	}
	if strings.TrimSpace(sc.AllowedRkey) != "" && rkey != strings.TrimSpace(sc.AllowedRkey) {
		return fmt.Errorf("comment_on_pull_request is scoped to PR %q; refusing rkey %q", sc.AllowedRkey, rkey)
	}
	return nil
}

// WriteSessionContext atomically writes sc as JSON to path so a running
// `thimble mcp` process always reads a consistent snapshot.
func WriteSessionContext(path string, sc SessionContext) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("session context path is empty")
	}
	data, err := json.Marshal(sc)
	if err != nil {
		return fmt.Errorf("marshal session context: %w", err)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create session context dir: %w", err)
	}
	if err := atomicfile.Write(path, data, 0o600); err != nil {
		return fmt.Errorf("write session context: %w", err)
	}
	return nil
}

// ReadSessionContext loads a SessionContext JSON file. An empty path denotes
// standalone mode and returns an empty SessionContext. A configured path that
// is missing or unreadable fails closed with an error.
func ReadSessionContext(path string) (SessionContext, error) {
	if strings.TrimSpace(path) == "" {
		return SessionContext{}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return SessionContext{}, fmt.Errorf("read session context %q: %w", path, err)
	}
	var sc SessionContext
	if err := json.Unmarshal(data, &sc); err != nil {
		return SessionContext{}, fmt.Errorf("decode session context %q: %w", path, err)
	}
	return sc, nil
}

// CommentReceipt records a PR comment posted by `thimble mcp`.
type CommentReceipt struct {
	URI       string `json:"uri"`
	CID       string `json:"cid"`
	Repo      string `json:"repo"`
	Rkey      string `json:"rkey"`
	ModelID   string `json:"model_id,omitempty"`
	AgentName string `json:"agent_name,omitempty"`
}

// AppendReceipt appends r as one JSON line to path.
func AppendReceipt(path string, r CommentReceipt) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	line, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("marshal comment receipt: %w", err)
	}
	line = append(line, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create receipts dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("open receipts file %q: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(line); err != nil {
		return fmt.Errorf("append comment receipt: %w", err)
	}
	return nil
}

// ReadReceipts reads all JSONL comment receipts recorded at path.
func ReadReceipts(path string) ([]CommentReceipt, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open receipts file %q: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	var out []CommentReceipt
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 16*1024), 1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var r CommentReceipt
		if err := json.Unmarshal(line, &r); err != nil {
			return nil, fmt.Errorf("decode receipt line: %w", err)
		}
		out = append(out, r)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan receipts file %q: %w", path, err)
	}
	return out, nil
}
