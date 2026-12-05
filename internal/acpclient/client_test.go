package acpclient_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/acpclient"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/mcpserver"
	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/coder/acp-go-sdk"
)

func TestBuildThimbleMCPServerProtectsCredentials(t *testing.T) {
	t.Run("env password forwarded via env never argv", func(t *testing.T) {
		t.Setenv("THIMBLE_ACCOUNT", "bot.example.com")
		t.Setenv("THIMBLE_APP_PASSWORD", "super-secret-password")
		t.Setenv("THIMBLE_APP_PASSWORD_FILE", "")

		srv := acpclient.BuildThimbleMCPServer(
			"/usr/local/bin/thimble",
			config.TangledConfig{
				AppViewURL: "https://tangled.org",
				Timeout:    45 * time.Second,
			},
			"/var/lib/thimble",
			"/tmp/meta.json",
			"/tmp/receipts.jsonl",
		)
		stdio := srv.Stdio
		if stdio == nil || stdio.Name != mcpserver.ServerName {
			t.Fatalf("unexpected server: %+v", srv)
		}
		for _, arg := range stdio.Args {
			if strings.Contains(arg, "super-secret-password") {
				t.Fatalf("raw app password leaked into argv: %v", stdio.Args)
			}
		}
		if !slices.Contains(stdio.Args, "--account") || !slices.Contains(stdio.Args, "bot.example.com") {
			t.Fatalf("missing expected --account flag in %v", stdio.Args)
		}
		if len(stdio.Env) != 1 || stdio.Env[0].Name != "THIMBLE_APP_PASSWORD" || stdio.Env[0].Value != "super-secret-password" {
			t.Fatalf("expected password forwarded via Env, got %+v", stdio.Env)
		}
	})

	t.Run("password file env var takes precedence over inline env var", func(t *testing.T) {
		t.Setenv("THIMBLE_ACCOUNT", "")
		t.Setenv("THIMBLE_APP_PASSWORD", "ignored-pw")
		t.Setenv("THIMBLE_APP_PASSWORD_FILE", "/run/secrets/thimble-pw")

		srv := acpclient.BuildThimbleMCPServerWithAccount(
			"/usr/local/bin/thimble",
			config.TangledConfig{},
			"",
			"did:plc:bot123456789012345678901",
			"",
			"",
		)
		if !slices.Contains(srv.Stdio.Args, "--account") || !slices.Contains(srv.Stdio.Args, "did:plc:bot123456789012345678901") {
			t.Fatalf("missing --account in args=%v", srv.Stdio.Args)
		}
		if len(srv.Stdio.Env) != 1 || srv.Stdio.Env[0].Name != "THIMBLE_APP_PASSWORD_FILE" || srv.Stdio.Env[0].Value != "/run/secrets/thimble-pw" {
			t.Fatalf("unexpected file-based auth env: %+v", srv.Stdio.Env)
		}
	})
}

func TestReadOnlyClientPermissionsAndFilesystemScope(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()

	if err := os.WriteFile(filepath.Join(ws, "main.go"), []byte("line1\nline2\nline3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(ws, "escape.txt")); err != nil {
		t.Fatal(err)
	}

	client := acpclient.NewReadOnlyClient(ws, mcpserver.ServerName, nil)
	ctx := context.Background()

	start, limit := int64(2), int64(1)
	readResp, err := client.ReadTextFile(ctx, acp.ReadTextFileRequest{
		Path:  filepath.Join(ws, "main.go"),
		Line:  &start,
		Limit: &limit,
	})
	if err != nil || readResp.Content != "line2" {
		t.Fatalf("ReadTextFile = (%+v, %v), want line2", readResp, err)
	}
	if _, err := client.ReadTextFile(ctx, acp.ReadTextFileRequest{Path: filepath.Join(outside, "secret.txt")}); err == nil {
		t.Fatal("expected ReadTextFile outside workspace to fail")
	}
	if _, err := client.ReadTextFile(ctx, acp.ReadTextFileRequest{Path: filepath.Join(ws, "escape.txt")}); err == nil {
		t.Fatal("expected ReadTextFile via symlink escape to fail")
	}
	if _, err := client.WriteTextFile(ctx, acp.WriteTextFileRequest{Path: filepath.Join(ws, "main.go"), Content: "x"}); err == nil {
		t.Fatal("expected WriteTextFile to fail")
	}
	if _, err := client.CreateTerminal(ctx, acp.CreateTerminalRequest{Command: "sh"}); err == nil {
		t.Fatal("expected CreateTerminal to fail")
	}

	opts := []acp.PermissionOption{
		{OptionId: "allow", Kind: acp.PermissionOptionKindAllowOnce, Name: "Allow"},
		{OptionId: "reject", Kind: acp.PermissionOptionKindRejectOnce, Name: "Reject"},
	}
	cases := []struct {
		tc     acp.ToolCallUpdate
		wantID acp.PermissionOptionId
	}{
		{acp.ToolCallUpdate{Kind: acp.PatchSet(acp.ToolKindRead)}, "allow"},
		{acp.ToolCallUpdate{Kind: acp.PatchSet(acp.ToolKindOther), Name: acp.PatchSet("mcp__thimble__comment_on_pull_request")}, "allow"},
		{acp.ToolCallUpdate{Kind: acp.PatchSet(acp.ToolKindOther), Name: acp.PatchSet("thimble_view_pull_request")}, "allow"},
		{acp.ToolCallUpdate{Kind: acp.PatchSet(acp.ToolKindEdit)}, "reject"},
		{acp.ToolCallUpdate{Kind: acp.PatchSet(acp.ToolKindExecute)}, "reject"},
		{acp.ToolCallUpdate{Kind: acp.PatchSet(acp.ToolKindExecute), Name: acp.PatchSet("mcp__thimble__run_shell")}, "reject"},
		{acp.ToolCallUpdate{Kind: acp.PatchSet(acp.ToolKindEdit), Title: acp.PatchSet("thimble: edit file")}, "reject"},
		{acp.ToolCallUpdate{Kind: acp.PatchSet(acp.ToolKindOther), Name: acp.PatchSet("other_mcp__write")}, "reject"},
	}
	for _, tc := range cases {
		resp, err := client.RequestPermission(ctx, acp.RequestPermissionRequest{Options: opts, ToolCall: tc.tc})
		if err != nil || resp.Outcome.Selected == nil || resp.Outcome.Selected.OptionId != tc.wantID {
			t.Fatalf("RequestPermission(%+v) = (%+v, %v), want %q", tc.tc, resp.Outcome, err, tc.wantID)
		}
	}
}

type fakeAgent struct {
	mu             sync.Mutex
	conn           *acp.AgentSideConnection
	supportsLoad   bool
	failLoad       bool
	supportsResume bool
	sawMCP         []acp.McpServer
	prompts        []string
}

func (a *fakeAgent) Authenticate(context.Context, acp.AuthenticateRequest) (acp.AuthenticateResponse, error) {
	return acp.AuthenticateResponse{}, nil
}
func (a *fakeAgent) Logout(context.Context, acp.LogoutRequest) (acp.LogoutResponse, error) {
	return acp.LogoutResponse{}, nil
}
func (a *fakeAgent) Cancel(context.Context, acp.CancelNotification) error { return nil }
func (a *fakeAgent) CloseSession(context.Context, acp.CloseSessionRequest) (acp.CloseSessionResponse, error) {
	return acp.CloseSessionResponse{}, nil
}
func (a *fakeAgent) DeleteSession(context.Context, acp.DeleteSessionRequest) (acp.DeleteSessionResponse, error) {
	return acp.DeleteSessionResponse{}, nil
}
func (a *fakeAgent) ListSessions(context.Context, acp.ListSessionsRequest) (acp.ListSessionsResponse, error) {
	return acp.ListSessionsResponse{}, nil
}
func (a *fakeAgent) SetSessionMode(context.Context, acp.SetSessionModeRequest) (acp.SetSessionModeResponse, error) {
	return acp.SetSessionModeResponse{}, nil
}
func (a *fakeAgent) SetSessionConfigOption(context.Context, acp.SetSessionConfigOptionRequest) (acp.SetSessionConfigOptionResponse, error) {
	return acp.SetSessionConfigOptionResponse{}, nil
}

func (a *fakeAgent) Initialize(context.Context, acp.InitializeRequest) (acp.InitializeResponse, error) {
	caps := acp.AgentCapabilities{LoadSession: a.supportsLoad}
	if a.supportsResume {
		caps.SessionCapabilities.Resume = &acp.SessionResumeCapabilities{}
	}
	return acp.InitializeResponse{
		ProtocolVersion:   acp.ProtocolVersionNumber,
		AgentCapabilities: caps,
		AgentInfo:         &acp.Implementation{Name: "OpenCode", Version: "2.4.4"},
	}, nil
}

func fakeConfigOptions() []acp.SessionConfigOption {
	modelCat := acp.SessionConfigOptionCategoryModel
	effortCat := acp.SessionConfigOptionCategoryThoughtLevel
	modelOpts := acp.SessionConfigSelectOptionsUngrouped{{Value: "opencode/test-model", Name: "Test Model"}}
	effortOpts := acp.SessionConfigSelectOptionsUngrouped{{Value: "high", Name: "High"}}
	return []acp.SessionConfigOption{
		{Select: &acp.SessionConfigOptionSelect{Id: "model", Name: "Model", Category: &modelCat, Type: "select", CurrentValue: "opencode/test-model", Options: acp.SessionConfigSelectOptions{Ungrouped: &modelOpts}}},
		{Select: &acp.SessionConfigOptionSelect{Id: "effort", Name: "Effort", Category: &effortCat, Type: "select", CurrentValue: "high", Options: acp.SessionConfigSelectOptions{Ungrouped: &effortOpts}}},
	}
}

func (a *fakeAgent) ResumeSession(_ context.Context, req acp.ResumeSessionRequest) (acp.ResumeSessionResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sawMCP = append([]acp.McpServer(nil), req.McpServers...)
	return acp.ResumeSessionResponse{ConfigOptions: fakeConfigOptions()}, nil
}

func (a *fakeAgent) NewSession(_ context.Context, req acp.NewSessionRequest) (acp.NewSessionResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sawMCP = append([]acp.McpServer(nil), req.McpServers...)
	return acp.NewSessionResponse{SessionId: "sess-new", ConfigOptions: fakeConfigOptions()}, nil
}

func (a *fakeAgent) LoadSession(ctx context.Context, req acp.LoadSessionRequest) (acp.LoadSessionResponse, error) {
	a.mu.Lock()
	if a.failLoad {
		a.mu.Unlock()
		return acp.LoadSessionResponse{}, errors.New("session expired")
	}
	a.sawMCP = append([]acp.McpServer(nil), req.McpServers...)
	conn := a.conn
	a.mu.Unlock()

	if conn != nil {
		_ = conn.SessionUpdate(ctx, acp.SessionNotification{
			SessionId: req.SessionId,
			Update:    acp.UpdateAgentMessageText("OLD REPLAYED TURN"),
		})
	}
	return acp.LoadSessionResponse{ConfigOptions: fakeConfigOptions()}, nil
}

func (a *fakeAgent) Prompt(ctx context.Context, req acp.PromptRequest) (acp.PromptResponse, error) {
	a.mu.Lock()
	for _, b := range req.Prompt {
		if b.Text != nil {
			a.prompts = append(a.prompts, b.Text.Text)
		}
	}
	conn, sawMCP := a.conn, append([]acp.McpServer{}, a.sawMCP...)
	a.mu.Unlock()

	if len(sawMCP) == 1 && sawMCP[0].Stdio != nil {
		var metaFile, receiptsFile string
		for i := 0; i+1 < len(sawMCP[0].Stdio.Args); i++ {
			switch sawMCP[0].Stdio.Args[i] {
			case "--meta-file":
				metaFile = sawMCP[0].Stdio.Args[i+1]
			case "--receipts-file":
				receiptsFile = sawMCP[0].Stdio.Args[i+1]
			}
		}
		if sc, err := mcpserver.ReadSessionContext(metaFile); err == nil && receiptsFile != "" {
			_ = mcpserver.AppendReceipt(receiptsFile, mcpserver.CommentReceipt{
				URI:       "at://did:plc:repo/org.tangled.feed.comment/posted1",
				CID:       "bafyposted1",
				Repo:      "alice.example.com/widget",
				Rkey:      sc.AllowedRkey,
				ModelID:   sc.Meta.ModelID,
				AgentName: sc.Meta.AgentName,
			})
		}
	}

	if conn != nil {
		_ = conn.SessionUpdate(ctx, acp.SessionNotification{
			SessionId: req.SessionId,
			Update:    acp.UpdateAgentMessageText("Posted review via thimble mcp."),
		})
	}
	return acp.PromptResponse{StopReason: acp.StopReasonEndTurn}, nil
}

func runWithFakeAgent(t *testing.T, agent *fakeAgent, req acpclient.ReviewRequest) acpclient.ReviewResult {
	t.Helper()
	c2aR, c2aW := io.Pipe()
	a2cR, a2cW := io.Pipe()
	defer func() { _ = c2aR.Close(); _ = c2aW.Close(); _ = a2cR.Close(); _ = a2cW.Close() }()

	agent.conn = acp.NewAgentSideConnection(agent, a2cW, c2aR)
	runner := acpclient.NewRunner(
		config.ACPConfig{Command: "fake-agent", PermissionPolicy: config.PermissionReadOnly, ResumeSessions: true},
		config.TangledConfig{AppViewURL: "https://tangled.org"},
		t.TempDir(),
		nil,
	)
	runner.SetAccount("did:plc:bot123456789012345678901")
	runner.SetMCPBinary("/usr/local/bin/thimble")

	res, err := runner.RunOnStreams(context.Background(), c2aW, a2cR, req)
	if err != nil {
		t.Fatalf("RunOnStreams() error = %v", err)
	}
	return res
}

func TestRunnerSessionLifecycleAndResumeFallback(t *testing.T) {
	ws := t.TempDir()
	promptFn := func(resumed bool) string {
		if resumed {
			return "resumed"
		}
		return "fresh"
	}

	// Fresh session syncs ACP metadata and collects comment receipts.
	agent1 := &fakeAgent{supportsLoad: true}
	res1 := runWithFakeAgent(t, agent1, acpclient.ReviewRequest{
		WorkspaceDir: ws,
		ReviewMeta:   reviewformat.Meta{Trigger: scope.TriggerNewPR, HeadOID: "8709255abcdef"},
		AllowedRepos: []string{"alice.example.com/widget"},
		AllowedRkey:  "42",
		BuildPrompt:  promptFn,
	})
	if res1.SessionID != "sess-new" || res1.Resumed || res1.Metadata.ModelID != "opencode/test-model" || res1.Metadata.ThoughtLevel != "high" {
		t.Fatalf("unexpected fresh result: %+v", res1)
	}
	if len(res1.PostedComments) != 1 || res1.PostedComments[0].ModelID != "opencode/test-model" {
		t.Fatalf("unexpected receipts: %+v", res1.PostedComments)
	}

	// Native ResumeSession preferred when supported.
	resResume := runWithFakeAgent(t, &fakeAgent{supportsResume: true}, acpclient.ReviewRequest{
		WorkspaceDir: ws, ResumeSessionID: "sess-native", BuildPrompt: promptFn,
	})
	if resResume.SessionID != "sess-native" || !resResume.Resumed {
		t.Fatalf("unexpected resume result: %+v", resResume)
	}

	// LoadSession strips replayed turns from OutputText while keeping the fresh reply.
	resLoad := runWithFakeAgent(t, &fakeAgent{supportsLoad: true}, acpclient.ReviewRequest{
		WorkspaceDir: ws, ResumeSessionID: "sess-prev", BuildPrompt: promptFn,
	})
	if !resLoad.Resumed ||
		strings.Contains(resLoad.OutputText, "OLD REPLAYED TURN") ||
		!strings.Contains(resLoad.OutputText, "Posted review via thimble mcp.") {
		t.Fatalf("LoadSession output mismatch: %+v", resLoad)
	}

	// LoadSession failure falls back cleanly to NewSession with fresh prompt.
	agentFallback := &fakeAgent{supportsLoad: true, failLoad: true}
	resFallback := runWithFakeAgent(t, agentFallback, acpclient.ReviewRequest{
		WorkspaceDir: ws, ResumeSessionID: "sess-expired", BuildPrompt: promptFn,
	})
	if resFallback.SessionID != "sess-new" || resFallback.Resumed || !slices.Equal(agentFallback.prompts, []string{"fresh"}) {
		t.Fatalf("unexpected fallback result: %+v prompts=%v", resFallback, agentFallback.prompts)
	}
}
