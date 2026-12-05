package mcpserver

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Service defines the native Tangled operations exposed by thimble's built-in
// reviewer-safe MCP server. *tangledclient.Client implements this interface.
type Service interface {
	ViewRepo(ctx context.Context, repoRef string) (*tangledclient.RepoView, error)
	ListRepos(ctx context.Context, account string) (*tangledclient.RepoListView, error)
	SearchRepos(ctx context.Context, query string, limit int) (*tangledclient.SearchReposView, error)
	ListPullRequests(ctx context.Context, repoRef string, opts tangledclient.ListItemsOptions) (*tangledclient.TicketListView, error)
	ViewPullRequest(ctx context.Context, repoRef, rkey string) (*tangledclient.TicketDetailView, error)
	DiffPullRequest(ctx context.Context, repoRef, rkey string) (*tangledclient.PullDiffView, error)
	ListIssues(ctx context.Context, repoRef string, opts tangledclient.ListItemsOptions) (*tangledclient.TicketListView, error)
	ViewIssue(ctx context.Context, repoRef, rkey string) (*tangledclient.TicketDetailView, error)
	ListPipelines(ctx context.Context, repoRef string) (*tangledclient.PipelineListView, error)
	ViewPipeline(ctx context.Context, repoRef, pipelineID string) (*spindle.Pipeline, error)
	PipelineStatus(ctx context.Context, repoRef string) (*tangledclient.PipelineStatusView, error)
	CollectPipelineLogs(ctx context.Context, repoRef, pipelineID string, opts spindle.LogCollectionOptions) (*spindle.LogCollectionResult, error)
	AuthStatus(ctx context.Context) (atpauth.Status, error)
	CommentOnPullRequest(ctx context.Context, repoRef, rkey, body string, opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error)
}

// Options configures thimble's built-in reviewer MCP server.
type Options struct {
	Version      string
	Service      Service
	MetaFile     string
	ReceiptsFile string
}

// ServeStdio runs thimble's reviewer MCP server over stdio until ctx is
// cancelled or the client disconnects.
func ServeStdio(ctx context.Context, opts Options) error {
	if opts.Service == nil {
		return errors.New("mcpserver.Options.Service is required")
	}
	srv := NewServer(opts)
	return srv.Run(ctx, &mcp.StdioTransport{})
}

// NewServer constructs thimble's MCP server exposing reviewer-safe read-only
// Tangled inspection tools and a target-scoped styled comment_on_pull_request tool.
func NewServer(opts Options) *mcp.Server {
	version := strings.TrimSpace(opts.Version)
	if version == "" {
		version = "dev"
	}
	svc := opts.Service

	srv := mcp.NewServer(
		&mcp.Implementation{
			Name:    ServerName,
			Version: version,
		},
		&mcp.ServerOptions{
			Instructions: "Reviewer-safe Tangled tools powered natively by thimble. " +
				"Read-only tools inspect repositories, pull requests, issues, and CI pipelines. " +
				"comment_on_pull_request posts Markdown review comments and automatically wraps " +
				"them with thimble's bot disclosure header and active model/harness footer.",
		},
	)

	boolPtr := func(v bool) *bool { return &v }
	readOnly := &mcp.ToolAnnotations{
		ReadOnlyHint:    true,
		IdempotentHint:  true,
		DestructiveHint: boolPtr(false),
	}
	writeComment := &mcp.ToolAnnotations{
		ReadOnlyHint:    false,
		IdempotentHint:  false,
		DestructiveHint: boolPtr(false),
	}

	registerReadTools(srv, svc, readOnly)
	registerCommentTool(srv, svc, opts.MetaFile, opts.ReceiptsFile, writeComment)
	return srv
}

type repoInput struct {
	Repo string `json:"repo" jsonschema:"Target repository as owner/repo or repo DID"`
}

type accountInput struct {
	Account string `json:"account,omitempty" jsonschema:"Account DID or handle; defaults to thimble's configured bot DID"`
}

type searchReposInput struct {
	Query string `json:"query" jsonschema:"Search query string"`
	Limit int    `json:"limit,omitempty" jsonschema:"Maximum number of results (1-100, default 50)"`
}

type listItemsInput struct {
	Repo   string   `json:"repo" jsonschema:"Target repository as owner/repo or repo DID"`
	Author string   `json:"author,omitempty" jsonschema:"Filter by author DID or handle"`
	State  string   `json:"state,omitempty" jsonschema:"Filter by item state"`
	Labels []string `json:"labels,omitempty" jsonschema:"Exact label names that must all match"`
	Limit  int      `json:"limit,omitempty" jsonschema:"Maximum number of items (1-100, default 50)"`
	Order  string   `json:"order,omitempty" jsonschema:"Sort order (newest or oldest)"`
}

type itemRefInput struct {
	Repo string `json:"repo" jsonschema:"Target repository as owner/repo or repo DID"`
	Rkey string `json:"rkey" jsonschema:"Record key of the pull request or issue"`
}

type commentPRInput struct {
	Repo string `json:"repo" jsonschema:"Target repository as owner/repo or repo DID"`
	Rkey string `json:"rkey" jsonschema:"Record key of the pull request"`
	Body string `json:"body" jsonschema:"Markdown review body without bot banner or model signature (thimble adds them automatically)"`
}

type viewPipelineInput struct {
	Repo       string `json:"repo" jsonschema:"Target repository as owner/repo or repo DID"`
	PipelineID string `json:"pipeline_id" jsonschema:"Pipeline identifier from list_pipelines"`
}

type pipelineLogsInput struct {
	Repo           string   `json:"repo" jsonschema:"Target repository as owner/repo or repo DID"`
	PipelineID     string   `json:"pipeline_id,omitempty" jsonschema:"Pipeline ID; omit for the latest pipeline"`
	Workflows      []string `json:"workflows,omitempty" jsonschema:"Optional workflow names to include"`
	MaxEvents      int      `json:"max_events,omitempty" jsonschema:"Maximum log events to return (default 500, max 10000)"`
	MaxBytes       int      `json:"max_bytes,omitempty" jsonschema:"Maximum response bytes (default 262144, max 1048576)"`
	TimeoutSeconds float64  `json:"timeout_seconds,omitempty" jsonschema:"Collection timeout in seconds (default 10, max 60)"`
}

type emptyInput struct{}

func registerReadTools(srv *mcp.Server, svc Service, readOnly *mcp.ToolAnnotations) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "view_repo",
		Description: "Get repository metadata, label definitions, and latest pipeline if available.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in repoInput) (*mcp.CallToolResult, any, error) {
		if err := requireNonEmpty("repo", in.Repo); err != nil {
			return nil, nil, err
		}
		res, err := svc.ViewRepo(ctx, in.Repo)
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_repos",
		Description: "List an account's repositories. Uses thimble's configured bot DID when omitted.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in accountInput) (*mcp.CallToolResult, any, error) {
		res, err := svc.ListRepos(ctx, in.Account)
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "search_repos",
		Description: "Search repositories indexed by Tangled.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in searchReposInput) (*mcp.CallToolResult, any, error) {
		if err := requireNonEmpty("query", in.Query); err != nil {
			return nil, nil, err
		}
		res, err := svc.SearchRepos(ctx, in.Query, clampLimit(in.Limit, 50, 100))
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_pull_requests",
		Description: "List pull requests and their record keys in a repository.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in listItemsInput) (*mcp.CallToolResult, any, error) {
		if err := requireNonEmpty("repo", in.Repo); err != nil {
			return nil, nil, err
		}
		res, err := svc.ListPullRequests(ctx, in.Repo, tangledclient.ListItemsOptions{
			Author: in.Author,
			State:  in.State,
			Labels: in.Labels,
			Limit:  clampLimit(in.Limit, 50, 100),
			Order:  in.Order,
		})
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "view_pull_request",
		Description: "Read a pull request's details, latest patch metadata, and comments by record key.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in itemRefInput) (*mcp.CallToolResult, any, error) {
		if err := requireNonEmpty("repo", in.Repo); err != nil {
			return nil, nil, err
		}
		if err := requireNonEmpty("rkey", in.Rkey); err != nil {
			return nil, nil, err
		}
		res, err := svc.ViewPullRequest(ctx, in.Repo, in.Rkey)
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "diff_pull_request",
		Description: "Read the latest pull request patch for code review.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in itemRefInput) (*mcp.CallToolResult, any, error) {
		if err := requireNonEmpty("repo", in.Repo); err != nil {
			return nil, nil, err
		}
		if err := requireNonEmpty("rkey", in.Rkey); err != nil {
			return nil, nil, err
		}
		res, err := svc.DiffPullRequest(ctx, in.Repo, in.Rkey)
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_issues",
		Description: "List issues and their record keys in a repository.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in listItemsInput) (*mcp.CallToolResult, any, error) {
		if err := requireNonEmpty("repo", in.Repo); err != nil {
			return nil, nil, err
		}
		res, err := svc.ListIssues(ctx, in.Repo, tangledclient.ListItemsOptions{
			Author: in.Author,
			State:  in.State,
			Labels: in.Labels,
			Limit:  clampLimit(in.Limit, 50, 100),
			Order:  in.Order,
		})
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "view_issue",
		Description: "Read an issue's details and comments by record key.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in itemRefInput) (*mcp.CallToolResult, any, error) {
		if err := requireNonEmpty("repo", in.Repo); err != nil {
			return nil, nil, err
		}
		if err := requireNonEmpty("rkey", in.Rkey); err != nil {
			return nil, nil, err
		}
		res, err := svc.ViewIssue(ctx, in.Repo, in.Rkey)
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "list_pipelines",
		Description: "List CI pipelines for a repository.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in repoInput) (*mcp.CallToolResult, any, error) {
		if err := requireNonEmpty("repo", in.Repo); err != nil {
			return nil, nil, err
		}
		res, err := svc.ListPipelines(ctx, in.Repo)
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "view_pipeline",
		Description: "Get a CI pipeline and its workflow results.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in viewPipelineInput) (*mcp.CallToolResult, any, error) {
		if err := requireNonEmpty("repo", in.Repo); err != nil {
			return nil, nil, err
		}
		if err := requireNonEmpty("pipeline_id", in.PipelineID); err != nil {
			return nil, nil, err
		}
		res, err := svc.ViewPipeline(ctx, in.Repo, in.PipelineID)
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "pipeline_status",
		Description: "Get the latest CI pipeline status for a repository.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in repoInput) (*mcp.CallToolResult, any, error) {
		if err := requireNonEmpty("repo", in.Repo); err != nil {
			return nil, nil, err
		}
		res, err := svc.PipelineStatus(ctx, in.Repo)
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "pipeline_logs",
		Description: "Read CI pipeline logs within time and output limits.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in pipelineLogsInput) (*mcp.CallToolResult, any, error) {
		if err := requireNonEmpty("repo", in.Repo); err != nil {
			return nil, nil, err
		}
		timeout := 10 * time.Second
		if in.TimeoutSeconds > 0 {
			if in.TimeoutSeconds > 60 {
				in.TimeoutSeconds = 60
			}
			timeout = time.Duration(in.TimeoutSeconds * float64(time.Second))
		}
		res, err := svc.CollectPipelineLogs(ctx, in.Repo, in.PipelineID, spindle.LogCollectionOptions{
			Workflows: in.Workflows,
			MaxEvents: clampLimit(in.MaxEvents, 500, 10000),
			MaxBytes:  clampLimit(in.MaxBytes, 262144, 1048576),
			Timeout:   timeout,
		})
		return nil, res, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "auth_status",
		Description: "Check whether thimble's configured bot account is authenticated against its PDS.",
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, _ emptyInput) (*mcp.CallToolResult, any, error) {
		res, err := svc.AuthStatus(ctx)
		return nil, res, err
	})
}

func registerCommentTool(srv *mcp.Server, svc Service, metaFile, receiptsFile string, writeComment *mcp.ToolAnnotations) {
	mcp.AddTool(srv, &mcp.Tool{
		Name: "comment_on_pull_request",
		Description: "Post a Markdown review comment on a pull request. " +
			"Thimble automatically wraps the body with a bot disclosure callout and " +
			"the active model/harness/commit footer, so pass only the review content.",
		Annotations: writeComment,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in commentPRInput) (*mcp.CallToolResult, any, error) {
		if err := requireNonEmpty("repo", in.Repo); err != nil {
			return nil, nil, err
		}
		if err := requireNonEmpty("rkey", in.Rkey); err != nil {
			return nil, nil, err
		}
		if err := requireNonEmpty("body", in.Body); err != nil {
			return nil, nil, err
		}

		sc, err := ReadSessionContext(metaFile)
		if err != nil {
			return nil, nil, err
		}
		if strings.TrimSpace(metaFile) != "" {
			hasRepoScope := strings.TrimSpace(sc.AllowedRepoDID) != "" || len(sc.AllowedRepos) > 0
			if !hasRepoScope || strings.TrimSpace(sc.AllowedRkey) == "" {
				return nil, nil, errors.New("session context missing required repo/PR scope; refusing to post comment")
			}
		}
		if err := sc.AllowsTarget(in.Repo, in.Rkey); err != nil {
			return nil, nil, err
		}

		formatted := reviewformat.Format(in.Body, sc.Meta)
		created, err := svc.CommentOnPullRequest(ctx, in.Repo, in.Rkey, formatted, tangledclient.CommentOptions{
			ExpectedRepoDID: sc.AllowedRepoDID,
			PatchURI:        sc.PatchURI,
			PatchCID:        sc.PatchCID,
		})
		if err != nil {
			return nil, nil, err
		}

		if receiptsFile != "" {
			_ = AppendReceipt(receiptsFile, CommentReceipt{
				URI:       created.URI,
				CID:       created.CID,
				Repo:      in.Repo,
				Rkey:      in.Rkey,
				ModelID:   sc.Meta.ModelID,
				AgentName: sc.Meta.AgentName,
			})
		}

		return nil, created, nil
	})
}

func clampLimit(value, defaultLimit, maxLimit int) int {
	if value <= 0 {
		return defaultLimit
	}
	if value > maxLimit {
		return maxLimit
	}
	return value
}

func requireNonEmpty(field, value string) error {
	if strings.TrimSpace(value) == "" {
		return errors.New(field + " is required")
	}
	return nil
}
