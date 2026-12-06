package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/llm"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/alyraffauf/thimble/internal/workspace"
)

type healthTestTangledAPI struct{}

func (healthTestTangledAPI) ResolveAccount(context.Context, string) (string, string, error) {
	return "did:plc:owner1111111111111111111", "alice.example.com", nil
}
func (healthTestTangledAPI) GetRepoByName(context.Context, string, string) (tangledclient.RepoMeta, error) {
	return tangledclient.RepoMeta{RepoDID: "did:plc:repo11111111111111111111", OwnerDID: "did:plc:owner1111111111111111111", Slug: "app"}, nil
}
func (healthTestTangledAPI) GetRepoManifest(context.Context, string) (tangledclient.RepoMeta, error) {
	return tangledclient.RepoMeta{}, nil
}
func (healthTestTangledAPI) GetTicketView(context.Context, string) (*tangled.TrackDefs_TicketViewDetailed, error) {
	branch := "main"
	state := "open"
	return &tangled.TrackDefs_TicketViewDetailed{
		Uri:          "at://did:plc:repo11111111111111111111/sh.tangled.track.ticket/3lf4abcd12345",
		Cid:          "bafy-ticket",
		TargetBranch: &branch,
		State:        &state,
		Author:       &tangled.ActorDefs_ProfileViewBasic{Did: "did:plc:author111111111111111111", Handle: "bob.example.com"},
		Repo: &tangled.RepoDefs_RepoViewBasic{
			Did:   "did:plc:repo11111111111111111111",
			Slug:  "app",
			Owner: &tangled.ActorDefs_ProfileViewBasic{Did: "did:plc:owner1111111111111111111", Handle: "alice.example.com"},
		},
	}, nil
}
func (healthTestTangledAPI) ViewTicket(context.Context, string, string) (*tangledclient.TicketDetailView, error) {
	return nil, nil
}
func (healthTestTangledAPI) GetPatch(context.Context, string) (*tangled.ReviewPatch, error) {
	return nil, nil
}
func (healthTestTangledAPI) ListPatches(context.Context, string, int64) (*tangledclient.PatchList, error) {
	return &tangledclient.PatchList{
		Total:    1,
		HasTotal: true,
		Items: []tangledclient.PatchInfo{{
			URI: "at://did:plc:repo11111111111111111111/sh.tangled.review.patch/3lf4patch1",
			Patch: &tangled.ReviewPatch{
				Base: &tangled.GitOid{Oid: "0123456789abcdef0123456789abcdef01234567"},
				Head: &tangled.GitOid{Oid: "fedcba9876543210fedcba9876543210fedcba98"},
			},
		}},
	}, nil
}
func (healthTestTangledAPI) ListComments(context.Context, string, int64) ([]tangledclient.CommentInfo, error) {
	return nil, nil
}
func (healthTestTangledAPI) GetCommentByURI(context.Context, string) (*tangledclient.CommentInfo, error) {
	return nil, nil
}
func (healthTestTangledAPI) GetRecordEditor(context.Context, string, bool) (string, string, error) {
	return "", "", nil
}
func (healthTestTangledAPI) IsCollaborator(context.Context, string, string) (bool, error) {
	return true, nil
}
func (healthTestTangledAPI) ListPipelinesForCommit(context.Context, string, string) (*tangledclient.PipelineListView, error) {
	return nil, nil
}
func (healthTestTangledAPI) CollectPipelineLogs(context.Context, string, string, spindle.LogCollectionOptions) (*spindle.LogCollectionResult, error) {
	return nil, nil
}
func (healthTestTangledAPI) CommentOnPullRequest(context.Context, string, string, string, tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error) {
	return &tangledclient.CreatedRecordResult{}, nil
}

type healthTestWorkspace struct {
	dir string
}

func (w healthTestWorkspace) Prepare(context.Context, workspace.Request) (workspace.Prepared, error) {
	return workspace.Prepared{
		Dir:     w.dir,
		BaseOID: "0123456789abcdef0123456789abcdef01234567",
		HeadOID: "fedcba9876543210fedcba9876543210fedcba98",
	}, nil
}

type healthTestRunner struct {
	fn func(ctx context.Context) (agent.ReviewResult, error)
}

func (r healthTestRunner) RunReview(ctx context.Context, _ agent.ReviewRequest) (agent.ReviewResult, error) {
	return r.fn(ctx)
}

func newHealthTestDaemon(t *testing.T, cfg config.Config, runner ReviewRunner) *Daemon {
	t.Helper()
	dir := t.TempDir()
	cfg.Daemon.DataDir = dir
	cfg.Daemon.StateDB = filepath.Join(dir, "thimble.db")
	cfg.Daemon.WorkspacesDir = filepath.Join(dir, "workspaces")

	st, err := store.Open(context.Background(), cfg.Daemon.StateDB)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	d, err := New(context.Background(), Dependencies{
		Config:           cfg,
		Store:            st,
		Tangled:          healthTestTangledAPI{},
		Workspace:        healthTestWorkspace{dir: dir},
		Runner:           runner,
		Version:          "0.2.0-test",
		SkipScopeResolve: true,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	return d
}

func TestHealthzReadyzAndPrometheusMetrics(t *testing.T) {
	cfg := config.DefaultConfig()
	d := newHealthTestDaemon(t, cfg, healthTestRunner{
		fn: func(context.Context) (agent.ReviewResult, error) {
			return agent.ReviewResult{
				SessionID: "sess-1",
				Provider:  "anthropic",
				Turns:     3,
				Resumed:   true,
				Usage: llm.Usage{
					InputTokens:       2400,
					OutputTokens:      620,
					CacheReadTokens:   1500,
					CacheCreateTokens: 300,
				},
				Metadata: agent.SessionMetadata{
					AgentName: "thimble/anthropic",
					ModelID:   "claude-sonnet-4-5",
				},
				PostedComments: []agent.CommentReceipt{
					{URI: "at://did:plc:repo11111111111111111111/sh.tangled.feed.comment/c1", Updated: false},
				},
			}, nil
		},
	})

	h := d.HealthHandler()

	// /healthz is always 200 OK.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz = %d, want 200", rec.Code)
	}

	// /readyz starts 503 until setReady(true).
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz (initial) = %d, want 503", rec.Code)
	}

	d.setReady(true)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /readyz (ready) = %d, want 200", rec.Code)
	}

	// Run a review so token, turn, comment, workspace, and review metrics populate.
	if err := d.ReviewOnce(context.Background(), "alice.example.com/app", "3lf4abcd12345"); err != nil {
		t.Fatalf("ReviewOnce: %v", err)
	}

	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200", rec.Code)
	}
	body := rec.Body.String()

	want := []string{
		`thimble_build_info{`,
		`version="0.2.0-test"`,
		`thimble_jetstream_connected 1`,
		`thimble_reviews_total{outcome="completed",trigger="manual"} 1`,
		`thimble_comments_posted_total{action="created"} 1`,
		`thimble_review_sessions_resumed_total{model="claude-sonnet-4-5",provider="anthropic"} 1`,
		`thimble_review_turns_count{model="claude-sonnet-4-5",provider="anthropic"} 1`,
		`thimble_llm_tokens_total{model="claude-sonnet-4-5",provider="anthropic",type="input"} 2400`,
		`thimble_llm_tokens_total{model="claude-sonnet-4-5",provider="anthropic",type="output"} 620`,
		`thimble_llm_tokens_total{model="claude-sonnet-4-5",provider="anthropic",type="cache_read"} 1500`,
		`thimble_llm_tokens_total{model="claude-sonnet-4-5",provider="anthropic",type="cache_create"} 300`,
		`thimble_workspace_prepare_duration_seconds_count{status="ok"} 1`,
	}
	for _, snippet := range want {
		if !strings.Contains(body, snippet) {
			t.Errorf("GET /metrics missing %q", snippet)
		}
	}
}

func TestDrainInFlightGracefulAndForcedCancel(t *testing.T) {
	t.Run("finishes within shutdown timeout without cancelling jobCtx", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.Daemon.ShutdownTimeout = 2 * time.Second
		d := newHealthTestDaemon(t, cfg, healthTestRunner{fn: func(context.Context) (agent.ReviewResult, error) {
			return agent.ReviewResult{}, nil
		}})

		jobCtx, cancelJobs := context.WithCancel(context.Background())
		defer cancelJobs()

		d.sched.wg.Add(1)
		finishedCleanly := make(chan bool, 1)
		go func() {
			defer d.sched.wg.Done()
			time.Sleep(40 * time.Millisecond)
			finishedCleanly <- (jobCtx.Err() == nil)
		}()

		d.drainInFlight(cancelJobs)
		if !<-finishedCleanly {
			t.Fatal("jobCtx was cancelled even though work finished within ShutdownTimeout")
		}
	})

	t.Run("cancels jobCtx after shutdown timeout expires", func(t *testing.T) {
		cfg := config.DefaultConfig()
		cfg.Daemon.ShutdownTimeout = 40 * time.Millisecond
		d := newHealthTestDaemon(t, cfg, healthTestRunner{fn: func(context.Context) (agent.ReviewResult, error) {
			return agent.ReviewResult{}, nil
		}})

		jobCtx, cancelJobs := context.WithCancel(context.Background())
		defer cancelJobs()

		d.sched.wg.Add(1)
		sawCancel := make(chan bool, 1)
		go func() {
			defer d.sched.wg.Done()
			<-jobCtx.Done()
			sawCancel <- true
		}()

		d.drainInFlight(cancelJobs)
		if !<-sawCancel {
			t.Fatal("expected jobCtx cancellation after ShutdownTimeout elapsed")
		}
	})
}
