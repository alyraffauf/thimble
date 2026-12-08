package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/metrics"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
)

// placeholderTestAPI wraps stubTangledAPI with programmable comment write
// responses and CanUpdateComments control.
type placeholderTestAPI struct {
	*stubTangledAPI

	mu               sync.Mutex
	canUpdate        bool
	commentHook      func(repoRef, rkey, body string, opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error)
	recordedComments []postedComment
}

func (a *placeholderTestAPI) CanUpdateComments(context.Context) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.canUpdate
}

func (a *placeholderTestAPI) CommentOnPullRequest(ctx context.Context, repoRef, rkey, body string, opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error) {
	a.mu.Lock()
	a.recordedComments = append(a.recordedComments, postedComment{repoRef: repoRef, rkey: rkey, body: body, opts: opts})
	hook := a.commentHook
	a.mu.Unlock()

	if hook != nil {
		return hook(repoRef, rkey, body, opts)
	}
	res, err := a.stubTangledAPI.CommentOnPullRequest(ctx, repoRef, rkey, body, opts)
	if err != nil {
		return nil, err
	}
	if opts.UpdateRkey != "" {
		res.Rkey = opts.UpdateRkey
		res.URI = fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionComment, opts.UpdateRkey)
		res.Updated = true
	} else {
		res.URI = fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionComment, res.Rkey)
	}
	return res, nil
}

func (a *placeholderTestAPI) calls() []postedComment {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]postedComment, len(a.recordedComments))
	copy(out, a.recordedComments)
	return out
}

func newPlaceholderTestDaemon(
	ctx context.Context,
	t *testing.T,
	enabled bool,
	canUpdate bool,
	runnerFn func(ctx context.Context, req agent.ReviewRequest) (agent.ReviewResult, error),
) (*Daemon, *store.Store, *placeholderTestAPI) {
	t.Helper()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	tb := "main"
	stOpen := "open"
	ticketRkey := "3lf4ticket001"
	ticketURI := fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionTicket, ticketRkey)

	base := &stubTangledAPI{
		ticketViews: map[string]*tangled.TrackDefs_TicketViewDetailed{
			ticketURI: {
				Uri:          ticketURI,
				Cid:          testValidCID1,
				TargetBranch: &tb,
				State:        &stOpen,
				Title:        &tangled.TrackDefs_TicketViewDetailed_Title{MarkupMarkdown_Inline: &tangled.MarkupMarkdown_Inline{Text: "Test PR"}},
				Body:         &tangled.TrackDefs_TicketViewDetailed_Body{MarkupMarkdown: &tangled.MarkupMarkdown{Text: "Details"}},
				Repo: &tangled.RepoDefs_RepoViewBasic{
					Did:   testRepoDID,
					Slug:  "demo",
					Owner: &tangled.ActorDefs_ProfileViewBasic{Did: testOwnerDID, Handle: "alice.test"},
				},
				Author: &tangled.ActorDefs_ProfileViewBasic{Did: testOwnerDID, Handle: "alice.test"},
			},
		},
		patches: map[string]*tangledclient.PatchList{
			ticketURI: {
				Items: []tangledclient.PatchInfo{{
					URI: fmt.Sprintf("at://%s/%s/3lf4patch0001", testRepoDID, lex.CollectionPatch),
					Patch: &tangled.ReviewPatch{
						Ticket: ticketRkey,
						Base:   &tangled.GitOid{Oid: testBaseOID},
						Head:   &tangled.GitOid{Oid: testHeadOID1},
					},
				}},
			},
		},
		comments:     make(map[string][]tangledclient.CommentInfo),
		commentByURI: make(map[string]*tangledclient.CommentInfo),
		editors:      make(map[string]editorInfo),
		collab:       map[string]bool{testRepoDID + ":" + testOwnerDID: true},
	}
	api := &placeholderTestAPI{
		stubTangledAPI: base,
		canUpdate:      canUpdate,
	}

	cfg := config.DefaultConfig()
	cfg.Daemon.DataDir = t.TempDir()
	cfg.Daemon.StateDB = ":memory:"
	cfg.Daemon.ReviewTimeout = 5 * time.Second
	cfg.Scope.Owners = []string{testOwnerDID}
	cfg.Triggers.OnNewPR = true
	cfg.Triggers.OnNewPatch = true
	cfg.Triggers.PlaceholderComment = enabled
	cfg.Mentions.Accounts = []string{testBotDID}
	cfg.Agent.Provider = config.ProviderAnthropic
	cfg.Agent.Model = "claude-test"

	d, err := New(ctx, Dependencies{
		Config:          cfg,
		Store:           st,
		Tangled:         api,
		Workspace:       &stubWorkspace{baseOID: testBaseOID, headOID: testHeadOID1},
		WorktreeCleaner: &fakeWorktreeCleaner{},
		Runner:          &funcRunner{fn: runnerFn},
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics:         metrics.New("test"),
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}
	return d, st, api
}

func TestPlaceholderLifecycleMentionAndPromptFiltering(t *testing.T) {
	ctx := context.Background()
	ticketRkey := "3lf4ticket001"
	ticketURI := fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionTicket, ticketRkey)
	mentionURI := fmt.Sprintf("at://%s/%s/3lf4mention01", testRepoDID, lex.CollectionComment)
	placeholderRkey := "3lf4knotmint01"
	placeholderURI := fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionComment, placeholderRkey)

	var (
		capturedReq    agent.ReviewRequest
		capturedPrompt string
	)
	d, st, api := newPlaceholderTestDaemon(ctx, t, true, true, func(_ context.Context, req agent.ReviewRequest) (agent.ReviewResult, error) {
		capturedReq = req
		capturedPrompt = req.BuildPrompt(false)
		return agent.ReviewResult{
			SessionID: "sess-1",
			PostedComments: []agent.CommentReceipt{{
				URI:         placeholderURI,
				CID:         testValidCID2,
				CommentRkey: placeholderRkey,
				Updated:     true,
			}},
		}, nil
	})

	api.commentByURI[mentionURI] = &tangledclient.CommentInfo{
		URI:       mentionURI,
		CID:       testValidCID2,
		EditorDID: testOwnerDID,
		Body:      "@bot.test review",
	}
	api.commentHook = func(repoRef, rkey, body string, opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error) {
		// Simulate a knot that mints its own rkey and immediately makes the
		// placeholder visible in ListComments.
		api.stubTangledAPI.mu.Lock()
		api.comments[ticketURI] = []tangledclient.CommentInfo{
			{URI: mentionURI, CID: testValidCID2, EditorDID: testOwnerDID, Body: "@bot.test review", CreatedAt: "2026-01-01T00:00:01Z"},
			{URI: placeholderURI, CID: testValidCID1, EditorDID: testBotDID, Body: body, CreatedAt: "2026-01-01T00:00:02Z"},
		}
		api.stubTangledAPI.mu.Unlock()
		return &tangledclient.CreatedRecordResult{
			URI:  placeholderURI,
			CID:  testValidCID1,
			Rkey: placeholderRkey,
		}, nil
	}

	job := reviewJob{
		EventKey:          "comment:" + mentionURI + ":" + testValidCID2,
		Trigger:           scope.TriggerMention,
		TicketURI:         ticketURI,
		TicketRkey:        ticketRkey,
		TriggerCommentURI: mentionURI,
		TriggerCommentCID: testValidCID2,
		TriggerActor:      testOwnerDID,
		MentionCommand:    scope.CommandReview,
		CreateRkey:        "3lf4stable0001",
	}
	if _, err := st.ClaimEvent(ctx, job.EventKey, string(job.Trigger), ticketURI); err != nil {
		t.Fatalf("ClaimEvent: %v", err)
	}
	if _, err := d.executeAndPersistLocked(ctx, job, true); err != nil {
		t.Fatalf("executeAndPersistLocked: %v", err)
	}

	calls := api.calls()
	if len(calls) != 1 {
		t.Fatalf("expected 1 placeholder comment call, got %d", len(calls))
	}
	if calls[0].opts.ReplyToURI != mentionURI || calls[0].opts.ReplyToCID != testValidCID2 {
		t.Fatalf("placeholder replyTo = (%q, %q), want (%q, %q)", calls[0].opts.ReplyToURI, calls[0].opts.ReplyToCID, mentionURI, testValidCID2)
	}
	if !strings.Contains(calls[0].body, "Reviewing commit `2222222`") {
		t.Fatalf("unexpected placeholder body:\n%s", calls[0].body)
	}
	if capturedReq.UpdateSummaryRkey != placeholderRkey {
		t.Fatalf("ReviewRequest.UpdateSummaryRkey = %q, want knot-minted %q", capturedReq.UpdateSummaryRkey, placeholderRkey)
	}
	if capturedReq.ReplyToURI != mentionURI || capturedReq.ReplyToCID != testValidCID2 {
		t.Fatalf("ReviewRequest kept replyTo = (%q, %q), want (%q, %q) for fallback", capturedReq.ReplyToURI, capturedReq.ReplyToCID, mentionURI, testValidCID2)
	}
	if strings.Contains(capturedPrompt, "This comment will update in place when finished.") {
		t.Fatalf("placeholder comment leaked into agent prompt:\n%s", capturedPrompt)
	}
	if !strings.Contains(capturedPrompt, "@bot.test review") {
		t.Fatalf("prior mention comment missing from agent prompt:\n%s", capturedPrompt)
	}
}

func TestPlaceholderSkippedWhenDisabledOrMissingPutRecordScope(t *testing.T) {
	ctx := context.Background()
	ticketRkey := "3lf4ticket001"
	ticketURI := fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionTicket, ticketRkey)

	for _, tc := range []struct {
		name      string
		enabled   bool
		canUpdate bool
	}{
		{name: "config disabled", enabled: false, canUpdate: true},
		{name: "missing putRecord scope", enabled: true, canUpdate: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotUpdateRkey string
			d, st, api := newPlaceholderTestDaemon(ctx, t, tc.enabled, tc.canUpdate, func(_ context.Context, req agent.ReviewRequest) (agent.ReviewResult, error) {
				gotUpdateRkey = req.UpdateSummaryRkey
				return agent.ReviewResult{
					PostedComments: []agent.CommentReceipt{{
						URI:         fmt.Sprintf("at://%s/%s/3lf4final001", testRepoDID, lex.CollectionComment),
						CommentRkey: "3lf4final001",
					}},
				}, nil
			})
			job := reviewJob{
				EventKey:   "ticket:" + ticketURI,
				Trigger:    scope.TriggerNewPR,
				TicketURI:  ticketURI,
				TicketRkey: ticketRkey,
				CreateRkey: "3lf4stable0001",
			}
			if _, err := st.ClaimEvent(ctx, job.EventKey, string(job.Trigger), ticketURI); err != nil {
				t.Fatalf("ClaimEvent: %v", err)
			}
			if _, err := d.executeAndPersistLocked(ctx, job, true); err != nil {
				t.Fatalf("executeAndPersistLocked: %v", err)
			}
			if len(api.calls()) != 0 {
				t.Fatalf("expected 0 placeholder calls, got %d", len(api.calls()))
			}
			if gotUpdateRkey != "" {
				t.Fatalf("UpdateSummaryRkey = %q, want empty", gotUpdateRkey)
			}
		})
	}
}

func TestPlaceholderUpdatedOnFailureAndPreservedOnAmbiguousSubmission(t *testing.T) {
	ctx := context.Background()
	ticketRkey := "3lf4ticket001"
	ticketURI := fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionTicket, ticketRkey)

	t.Run("timeout updates placeholder in place", func(t *testing.T) {
		d, st, api := newPlaceholderTestDaemon(ctx, t, true, true, func(context.Context, agent.ReviewRequest) (agent.ReviewResult, error) {
			return agent.ReviewResult{}, context.DeadlineExceeded
		})
		job := reviewJob{
			EventKey:   "ticket:" + ticketURI,
			Trigger:    scope.TriggerNewPR,
			TicketURI:  ticketURI,
			TicketRkey: ticketRkey,
			CreateRkey: "3lf4phfail001",
		}
		if _, err := st.ClaimEvent(ctx, job.EventKey, string(job.Trigger), ticketURI); err != nil {
			t.Fatalf("ClaimEvent: %v", err)
		}
		if _, err := d.executeAndPersistLocked(ctx, job, true); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
		calls := api.calls()
		if len(calls) != 2 {
			t.Fatalf("expected 2 comment calls (placeholder + failure edit), got %d", len(calls))
		}
		if calls[1].opts.UpdateRkey != "3lf4phfail001" {
			t.Fatalf("failure update rkey = %q, want 3lf4phfail001", calls[1].opts.UpdateRkey)
		}
		if !strings.Contains(calls[1].body, "Review did not complete (timed out).") {
			t.Fatalf("unexpected failure body:\n%s", calls[1].body)
		}
	})

	t.Run("ambiguous submission does not overwrite placeholder", func(t *testing.T) {
		d, st, api := newPlaceholderTestDaemon(ctx, t, true, true, func(context.Context, agent.ReviewRequest) (agent.ReviewResult, error) {
			return agent.ReviewResult{}, fmt.Errorf("wrap: %w", agent.ErrSubmissionAmbiguous)
		})
		job := reviewJob{
			EventKey:   "ticket:" + ticketURI,
			Trigger:    scope.TriggerNewPR,
			TicketURI:  ticketURI,
			TicketRkey: ticketRkey,
			CreateRkey: "3lf4phambig01",
		}
		if _, err := st.ClaimEvent(ctx, job.EventKey, string(job.Trigger), ticketURI); err != nil {
			t.Fatalf("ClaimEvent: %v", err)
		}
		if _, err := d.executeAndPersistLocked(ctx, job, true); !errors.Is(err, agent.ErrSubmissionAmbiguous) {
			t.Fatalf("err = %v, want ErrSubmissionAmbiguous", err)
		}
		if calls := api.calls(); len(calls) != 1 {
			t.Fatalf("expected only initial placeholder call (no failure overwrite), got %d", len(calls))
		}
	})
}

func TestPlaceholderReplayReusesPersistedRkey(t *testing.T) {
	ctx := context.Background()
	ticketRkey := "3lf4ticket001"
	ticketURI := fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionTicket, ticketRkey)

	attempt := 0
	var seenUpdateRkeys []string
	d, st, api := newPlaceholderTestDaemon(ctx, t, true, true, func(_ context.Context, req agent.ReviewRequest) (agent.ReviewResult, error) {
		attempt++
		seenUpdateRkeys = append(seenUpdateRkeys, req.UpdateSummaryRkey)
		if attempt == 1 {
			return agent.ReviewResult{}, errors.New("simulated crash")
		}
		return agent.ReviewResult{
			SessionID: "sess-1",
			PostedComments: []agent.CommentReceipt{{
				URI:         fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionComment, req.UpdateSummaryRkey),
				CommentRkey: req.UpdateSummaryRkey,
				Updated:     true,
			}},
		}, nil
	})

	const knotMintedRkey = "3lf4knotmint99"
	api.commentHook = func(repoRef, rkey, body string, opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error) {
		rk := opts.UpdateRkey
		updated := true
		if rk == "" {
			rk = knotMintedRkey
			updated = false
		}
		return &tangledclient.CreatedRecordResult{
			URI:     fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionComment, rk),
			CID:     testValidCID1,
			Rkey:    rk,
			Updated: updated,
		}, nil
	}

	job := reviewJob{
		EventKey:   "ticket:" + ticketURI,
		Trigger:    scope.TriggerNewPR,
		TicketURI:  ticketURI,
		TicketRkey: ticketRkey,
		CreateRkey: "3lf4stable0001",
	}

	// Attempt 1 fails after creating the knot-minted placeholder.
	if _, err := st.ClaimEvent(ctx, job.EventKey, string(job.Trigger), ticketURI); err != nil {
		t.Fatalf("ClaimEvent #1: %v", err)
	}
	if _, err := d.executeAndPersistLocked(ctx, job, true); err == nil {
		t.Fatalf("expected attempt 1 to fail")
	}

	// Replay re-claims the failed event and must update the persisted rkey instead
	// of calling createRecord again.
	claimed, err := st.ClaimEvent(ctx, job.EventKey, string(job.Trigger), ticketURI)
	if err != nil || !claimed {
		t.Fatalf("ClaimEvent #2 = (%v, %v), want (true, nil)", claimed, err)
	}
	if _, err := d.executeAndPersistLocked(ctx, job, true); err != nil {
		t.Fatalf("executeAndPersistLocked #2: %v", err)
	}

	calls := api.calls()
	// Call 0: attempt 1 create placeholder -> knotMintedRkey
	// Call 1: attempt 1 failure update -> UpdateRkey=knotMintedRkey
	// Call 2: attempt 2 replay refresh -> UpdateRkey=knotMintedRkey
	if len(calls) != 3 {
		t.Fatalf("expected 3 daemon comment calls, got %d: %+v", len(calls), calls)
	}
	if calls[0].opts.UpdateRkey != "" {
		t.Fatalf("call 0 should create placeholder, got UpdateRkey=%q", calls[0].opts.UpdateRkey)
	}
	if calls[1].opts.UpdateRkey != knotMintedRkey {
		t.Fatalf("call 1 failure update rkey = %q, want %q", calls[1].opts.UpdateRkey, knotMintedRkey)
	}
	if calls[2].opts.UpdateRkey != knotMintedRkey {
		t.Fatalf("call 2 replay should reuse persisted rkey %q, got UpdateRkey=%q CreateRkey=%q", knotMintedRkey, calls[2].opts.UpdateRkey, calls[2].opts.CreateRkey)
	}
	if len(seenUpdateRkeys) != 2 || seenUpdateRkeys[0] != knotMintedRkey || seenUpdateRkeys[1] != knotMintedRkey {
		t.Fatalf("runner UpdateSummaryRkey across attempts = %v, want [%q %q]", seenUpdateRkeys, knotMintedRkey, knotMintedRkey)
	}
}

func TestPlaceholderWriteErrorsDegradeGracefully(t *testing.T) {
	ctx := context.Background()
	ticketRkey := "3lf4ticket001"
	ticketURI := fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionTicket, ticketRkey)

	t.Run("definite write error continues without placeholder", func(t *testing.T) {
		var gotUpdateRkey string
		d, st, api := newPlaceholderTestDaemon(ctx, t, true, true, func(_ context.Context, req agent.ReviewRequest) (agent.ReviewResult, error) {
			gotUpdateRkey = req.UpdateSummaryRkey
			return agent.ReviewResult{
				PostedComments: []agent.CommentReceipt{{URI: "at://r/org.tangled.feed.comment/c1", CommentRkey: "c1"}},
			}, nil
		})
		api.commentHook = func(string, string, string, tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error) {
			return nil, errors.New("knot 400 rejected")
		}
		job := reviewJob{EventKey: "ticket:" + ticketURI, Trigger: scope.TriggerNewPR, TicketURI: ticketURI, TicketRkey: ticketRkey, CreateRkey: "3lf4stable0001"}
		if _, err := st.ClaimEvent(ctx, job.EventKey, string(job.Trigger), ticketURI); err != nil {
			t.Fatal(err)
		}
		if _, err := d.executeAndPersistLocked(ctx, job, true); err != nil {
			t.Fatalf("review should succeed despite placeholder write error: %v", err)
		}
		if gotUpdateRkey != "" {
			t.Fatalf("UpdateSummaryRkey = %q, want empty", gotUpdateRkey)
		}
	})

	t.Run("ambiguous placeholder write passes CreateRkey as update target", func(t *testing.T) {
		var gotUpdateRkey string
		d, st, api := newPlaceholderTestDaemon(ctx, t, true, true, func(_ context.Context, req agent.ReviewRequest) (agent.ReviewResult, error) {
			gotUpdateRkey = req.UpdateSummaryRkey
			return agent.ReviewResult{
				PostedComments: []agent.CommentReceipt{{URI: "at://r/org.tangled.feed.comment/3lf4stable0001", CommentRkey: "3lf4stable0001", Updated: true}},
			}, nil
		})
		api.commentHook = func(string, string, string, tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error) {
			return nil, fmt.Errorf("timeout: %w", tangledclient.ErrWriteOutcomeAmbiguous)
		}
		job := reviewJob{EventKey: "ticket:" + ticketURI, Trigger: scope.TriggerNewPR, TicketURI: ticketURI, TicketRkey: ticketRkey, CreateRkey: "3lf4stable0001"}
		if _, err := st.ClaimEvent(ctx, job.EventKey, string(job.Trigger), ticketURI); err != nil {
			t.Fatal(err)
		}
		if _, err := d.executeAndPersistLocked(ctx, job, true); err != nil {
			t.Fatalf("review should succeed after ambiguous placeholder write: %v", err)
		}
		if gotUpdateRkey != "3lf4stable0001" {
			t.Fatalf("UpdateSummaryRkey = %q, want 3lf4stable0001", gotUpdateRkey)
		}
	})
}
