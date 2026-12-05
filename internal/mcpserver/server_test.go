package mcpserver_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/mcpserver"
	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type commentCall struct {
	repo string
	rkey string
	body string
	opts tangledclient.CommentOptions
}

type fakeService struct {
	mu          sync.Mutex
	comments    []commentCall
	lastPRList  tangledclient.ListItemsOptions
	lastLogOpts spindle.LogCollectionOptions
}

func (f *fakeService) ViewRepo(_ context.Context, repoRef string) (*tangledclient.RepoView, error) {
	return &tangledclient.RepoView{RepoDID: repoRef}, nil
}

func (f *fakeService) ListRepos(_ context.Context, account string) (*tangledclient.RepoListView, error) {
	return &tangledclient.RepoListView{Account: account, Items: []tangledclient.RepoView{}}, nil
}

func (f *fakeService) SearchRepos(_ context.Context, _ string, _ int) (*tangledclient.SearchReposView, error) {
	return &tangledclient.SearchReposView{Hits: []tangledclient.SearchHit{}}, nil
}

func (f *fakeService) ListPullRequests(_ context.Context, repoRef string, opts tangledclient.ListItemsOptions) (*tangledclient.TicketListView, error) {
	f.mu.Lock()
	f.lastPRList = opts
	f.mu.Unlock()
	return &tangledclient.TicketListView{Repo: repoRef, Items: []tangledclient.TicketSummary{}}, nil
}

func (f *fakeService) ViewPullRequest(_ context.Context, _, rkey string) (*tangledclient.TicketDetailView, error) {
	return &tangledclient.TicketDetailView{Rkey: rkey}, nil
}

func (f *fakeService) DiffPullRequest(_ context.Context, _, rkey string) (*tangledclient.PullDiffView, error) {
	return &tangledclient.PullDiffView{Rkey: rkey, Patch: "diff --git a/a b/a\n"}, nil
}

func (f *fakeService) ListIssues(_ context.Context, repoRef string, _ tangledclient.ListItemsOptions) (*tangledclient.TicketListView, error) {
	return &tangledclient.TicketListView{Repo: repoRef, Items: []tangledclient.TicketSummary{}}, nil
}

func (f *fakeService) ViewIssue(_ context.Context, _, rkey string) (*tangledclient.TicketDetailView, error) {
	return &tangledclient.TicketDetailView{Rkey: rkey}, nil
}

func (f *fakeService) ListPipelines(_ context.Context, repoRef string) (*tangledclient.PipelineListView, error) {
	return &tangledclient.PipelineListView{Repo: repoRef, Pipelines: []spindle.Pipeline{}}, nil
}

func (f *fakeService) ViewPipeline(_ context.Context, _, pipelineID string) (*spindle.Pipeline, error) {
	return &spindle.Pipeline{ID: pipelineID}, nil
}

func (f *fakeService) PipelineStatus(_ context.Context, repoRef string) (*tangledclient.PipelineStatusView, error) {
	return &tangledclient.PipelineStatusView{Repo: repoRef, Status: "success"}, nil
}

func (f *fakeService) CollectPipelineLogs(_ context.Context, _, _ string, opts spindle.LogCollectionOptions) (*spindle.LogCollectionResult, error) {
	f.mu.Lock()
	f.lastLogOpts = opts
	f.mu.Unlock()
	return &spindle.LogCollectionResult{StopReason: "eof", Events: []spindle.PipelineLogEvent{}}, nil
}

func (f *fakeService) AuthStatus(context.Context) (atpauth.Status, error) {
	return atpauth.Status{Configured: true, Authenticated: true, DID: "did:plc:bot"}, nil
}

func (f *fakeService) CommentOnPullRequest(_ context.Context, repoRef, rkey, body string, opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error) {
	f.mu.Lock()
	f.comments = append(f.comments, commentCall{repo: repoRef, rkey: rkey, body: body, opts: opts})
	f.mu.Unlock()
	return &tangledclient.CreatedRecordResult{
		URI: "at://did:plc:repo/org.tangled.feed.comment/99",
		CID: "bafycomment99",
	}, nil
}

func connectTestServer(t *testing.T, opts mcpserver.Options) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	srv := mcpserver.NewServer(opts)
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.0.1"}, nil)
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func TestServerExposesOnlyReviewerSafeTools(t *testing.T) {
	cs := connectTestServer(t, mcpserver.Options{Version: "0.1.0", Service: &fakeService{}})

	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)

	want := []string{
		"auth_status",
		"comment_on_pull_request",
		"diff_pull_request",
		"list_issues",
		"list_pipelines",
		"list_pull_requests",
		"list_repos",
		"pipeline_logs",
		"pipeline_status",
		"search_repos",
		"view_issue",
		"view_pipeline",
		"view_pull_request",
		"view_repo",
	}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("tools = %v, want %v", names, want)
	}
}

func TestCommentOnPullRequestFormatsWithLiveMetaAndFailsClosed(t *testing.T) {
	dir := t.TempDir()
	metaPath := filepath.Join(dir, "meta.json")
	receiptsPath := filepath.Join(dir, "receipts.jsonl")

	svc := &fakeService{}
	cs := connectTestServer(t, mcpserver.Options{
		Service:      svc,
		MetaFile:     metaPath,
		ReceiptsFile: receiptsPath,
	})
	ctx := context.Background()

	// Missing MetaFile must fail closed with zero service writes.
	resMissing, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "comment_on_pull_request",
		Arguments: map[string]any{"repo": "alice.example.com/widget", "rkey": "42", "body": "blocked"},
	})
	if err != nil || !resMissing.IsError {
		t.Fatalf("expected missing MetaFile to fail closed, got (%+v, %v)", resMissing, err)
	}

	// Malformed MetaFile must fail closed.
	if err := os.WriteFile(metaPath, []byte("{bad json"), 0o600); err != nil {
		t.Fatal(err)
	}
	resMalformed, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "comment_on_pull_request",
		Arguments: map[string]any{"repo": "alice.example.com/widget", "rkey": "42", "body": "blocked"},
	})
	if err != nil || !resMalformed.IsError {
		t.Fatalf("expected malformed MetaFile to fail closed, got (%+v, %v)", resMalformed, err)
	}

	// Empty scope in a configured MetaFile must fail closed.
	if err := mcpserver.WriteSessionContext(metaPath, mcpserver.SessionContext{}); err != nil {
		t.Fatal(err)
	}
	resUnscoped, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      "comment_on_pull_request",
		Arguments: map[string]any{"repo": "alice.example.com/widget", "rkey": "42", "body": "blocked"},
	})
	if err != nil || !resUnscoped.IsError {
		t.Fatalf("expected unscoped MetaFile to fail closed, got (%+v, %v)", resUnscoped, err)
	}

	// Populate valid scoped context.
	if err := mcpserver.WriteSessionContext(metaPath, mcpserver.SessionContext{
		Meta: reviewformat.Meta{
			Trigger:      scope.TriggerNewPatch,
			ModelID:      "anthropic/claude-sonnet-4",
			ThoughtLevel: "high",
			AgentName:    "OpenCode",
			AgentVersion: "2.4.4",
			HeadOID:      "8709255abcdef1234567890",
		},
		AllowedRepoDID: "did:plc:repo",
		AllowedRepos:   []string{"alice.example.com/widget", "did:plc:repo"},
		AllowedRkey:    "42",
		PatchURI:       "at://did:plc:repo/org.tangled.review.patch/p1",
		PatchCID:       "bafypatch1",
	}); err != nil {
		t.Fatalf("WriteSessionContext: %v", err)
	}

	// Out-of-scope repo or rkey must fail before invoking the service.
	for _, bad := range []map[string]any{
		{"repo": "other.example.com/other", "rkey": "42", "body": "blocked"},
		{"repo": "alice.example.com/widget", "rkey": "99", "body": "blocked"},
	} {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "comment_on_pull_request", Arguments: bad})
		if err != nil || !res.IsError {
			t.Fatalf("expected IsError for %v, got (%+v, %v)", bad, res, err)
		}
	}
	if len(svc.comments) != 0 {
		t.Fatalf("expected 0 service calls for rejected targets, got %d", len(svc.comments))
	}

	// Matching target formats the comment, forwards pinned options, and records a receipt.
	resOK, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "comment_on_pull_request",
		Arguments: map[string]any{
			"repo": "alice.example.com/widget",
			"rkey": "42",
			"body": "### Blocker\n\nFix `cache.go:23`.",
		},
	})
	if err != nil || resOK.IsError {
		t.Fatalf("valid comment call failed: (%+v, %v)", resOK, err)
	}
	if len(svc.comments) != 1 {
		t.Fatalf("expected 1 comment call, got %d", len(svc.comments))
	}
	gotCall := svc.comments[0]
	if gotCall.opts.ExpectedRepoDID != "did:plc:repo" ||
		gotCall.opts.PatchURI != "at://did:plc:repo/org.tangled.review.patch/p1" ||
		gotCall.opts.PatchCID != "bafypatch1" {
		t.Fatalf("forwarded CommentOptions = %+v", gotCall.opts)
	}
	for _, want := range []string{
		"Automated re-review by [thimble]",
		"### Blocker\n\nFix `cache.go:23`.",
		"Model: `anthropic/claude-sonnet-4` (`high` effort)",
		"Harness: `OpenCode 2.4.4`",
		"Commit: `8709255`",
	} {
		if !strings.Contains(gotCall.body, want) {
			t.Fatalf("formatted comment missing %q:\n%s", want, gotCall.body)
		}
	}

	receipts, err := mcpserver.ReadReceipts(receiptsPath)
	if err != nil || len(receipts) != 1 || receipts[0].ModelID != "anthropic/claude-sonnet-4" {
		t.Fatalf("unexpected receipts = (%+v, %v)", receipts, err)
	}
}

func TestCommentOnPullRequestStandaloneModeWithoutMetaFile(t *testing.T) {
	svc := &fakeService{}
	cs := connectTestServer(t, mcpserver.Options{Service: svc})

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "comment_on_pull_request",
		Arguments: map[string]any{
			"repo": "alice.example.com/widget",
			"rkey": "7",
			"body": "Looks good.",
		},
	})
	if err != nil || res.IsError {
		t.Fatalf("standalone comment failed: (%+v, %v)", res, err)
	}
	if len(svc.comments) != 1 || svc.comments[0].opts != (tangledclient.CommentOptions{}) {
		t.Fatalf("unexpected standalone call: %+v", svc.comments)
	}
}

func TestReadToolsClampLimitsAndForwardOptions(t *testing.T) {
	svc := &fakeService{}
	cs := connectTestServer(t, mcpserver.Options{Service: svc})

	if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "list_pull_requests",
		Arguments: map[string]any{
			"repo":   "alice/repo",
			"state":  "open",
			"labels": []string{"bug"},
			"limit":  999,
		},
	}); err != nil {
		t.Fatalf("list_pull_requests: %v", err)
	}
	if svc.lastPRList.Limit != 100 || svc.lastPRList.State != "open" {
		t.Fatalf("unexpected ListItemsOptions: %+v", svc.lastPRList)
	}

	if _, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "pipeline_logs",
		Arguments: map[string]any{
			"repo":            "alice/repo",
			"workflows":       []string{"test"},
			"max_events":      999999,
			"max_bytes":       99999999,
			"timeout_seconds": 999,
		},
	}); err != nil {
		t.Fatalf("pipeline_logs: %v", err)
	}
	if svc.lastLogOpts.MaxEvents != 10000 || svc.lastLogOpts.MaxBytes != 1048576 || svc.lastLogOpts.Timeout != 60*time.Second {
		t.Fatalf("unexpected clamped LogCollectionOptions: %+v", svc.lastLogOpts)
	}
}
