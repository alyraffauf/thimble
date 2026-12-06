package daemon_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/daemon"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/alyraffauf/thimble/internal/workspace"
	"github.com/bluesky-social/jetstream"
)

const (
	testRepoDID   = "did:plc:ewvi7nxzyoun6zhxrhs64oiz"
	testOwnerDID  = "did:plc:owner1111111111111111111"
	testAuthorDID = "did:plc:author111111111111111111"
	testBotDID    = "did:plc:bot111111111111111111111"
	testBaseOID   = "0123456789abcdef0123456789abcdef01234567"
	testHead1OID  = "fedcba9876543210fedcba9876543210fedcba98"
	testHead2OID  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

type postedDirectComment struct {
	repo string
	rkey string
	body string
	opts tangledclient.CommentOptions
}

type fakeTangledAPI struct {
	mu               sync.Mutex
	accounts         map[string][2]string
	tickets          map[string]*tangled.TrackDefs_TicketViewDetailed
	issues           map[string]*tangledclient.TicketDetailView
	patches          map[string][]tangledclient.PatchInfo
	patchTotals      map[string]int
	comments         map[string][]tangledclient.CommentInfo
	liveComments     map[string]*tangledclient.CommentInfo
	editors          map[string]string
	editorCIDs       map[string]string
	collaborators    map[string]map[string]struct{}
	repos            map[string]tangledclient.RepoMeta
	pipelines        map[string]*tangledclient.PipelineListView
	pipelineLogs     map[string]*spindle.LogCollectionResult
	pipelineLogOpts  []spindle.LogCollectionOptions
	postedComments   []postedDirectComment
	listCommentsHits int
	commentPostErr   error
}

func (f *fakeTangledAPI) setComment(ticketURI, rkey, cid, editorDID, body string) string {
	uri := fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionComment, rkey)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.editors == nil {
		f.editors = map[string]string{}
	}
	if f.editorCIDs == nil {
		f.editorCIDs = map[string]string{}
	}
	if f.liveComments == nil {
		f.liveComments = map[string]*tangledclient.CommentInfo{}
	}
	f.editors[uri] = editorDID
	f.editorCIDs[uri] = cid
	f.liveComments[uri] = &tangledclient.CommentInfo{
		URI:       uri,
		CID:       cid,
		EditorDID: editorDID,
		Body:      body,
	}
	return uri
}

func (f *fakeTangledAPI) ResolveAccount(_ context.Context, raw string) (string, string, error) {
	key := strings.TrimPrefix(strings.TrimSpace(raw), "@")
	if v, ok := f.accounts[key]; ok {
		return v[0], v[1], nil
	}
	return "", "", fmt.Errorf("unknown account %q", raw)
}

func (f *fakeTangledAPI) GetRepoByName(_ context.Context, ownerDID, name string) (tangledclient.RepoMeta, error) {
	if r, ok := f.repos[ownerDID+"/"+strings.ToLower(name)]; ok {
		return r, nil
	}
	return tangledclient.RepoMeta{}, fmt.Errorf("repo not found")
}

func (f *fakeTangledAPI) GetRepoManifest(_ context.Context, repoDID string) (tangledclient.RepoMeta, error) {
	for _, r := range f.repos {
		if r.RepoDID == repoDID {
			return r, nil
		}
	}
	return tangledclient.RepoMeta{}, fmt.Errorf("manifest not found")
}

func (f *fakeTangledAPI) GetTicketView(_ context.Context, ticketURI string) (*tangled.TrackDefs_TicketViewDetailed, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.tickets[ticketURI]; ok {
		return v, nil
	}
	return nil, fmt.Errorf("%w: %s", tangledclient.ErrRecordNotFound, ticketURI)
}

func (f *fakeTangledAPI) ViewTicket(_ context.Context, repoRef, rkey string) (*tangledclient.TicketDetailView, error) {
	if v, ok := f.issues[repoRef+"#"+rkey]; ok {
		return v, nil
	}
	return nil, fmt.Errorf("issue %s#%s not found", repoRef, rkey)
}

func (f *fakeTangledAPI) GetPatch(_ context.Context, patchURI string) (*tangled.ReviewPatch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, list := range f.patches {
		for _, p := range list {
			if p.URI == patchURI {
				return p.Patch, nil
			}
		}
	}
	return nil, fmt.Errorf("%w: %s", tangledclient.ErrRecordNotFound, patchURI)
}

func (f *fakeTangledAPI) ListPatches(_ context.Context, ticketURI string, _ int64) (*tangledclient.PatchList, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	items := append([]tangledclient.PatchInfo(nil), f.patches[ticketURI]...)
	res := &tangledclient.PatchList{Items: items}
	if total, ok := f.patchTotals[ticketURI]; ok {
		res.Total = total
		res.HasTotal = true
	}
	return res, nil
}

func (f *fakeTangledAPI) ListComments(_ context.Context, ticketURI string, _ int64) ([]tangledclient.CommentInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCommentsHits++
	return append([]tangledclient.CommentInfo(nil), f.comments[ticketURI]...), nil
}

func (f *fakeTangledAPI) GetCommentByURI(_ context.Context, commentURI string) (*tangledclient.CommentInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.liveComments[commentURI]; ok {
		if c == nil {
			return nil, fmt.Errorf("%w: %s", tangledclient.ErrRecordNotFound, commentURI)
		}
		cp := *c
		return &cp, nil
	}
	for _, list := range f.comments {
		for _, c := range list {
			if c.URI == commentURI {
				cp := c
				return &cp, nil
			}
		}
	}
	return nil, fmt.Errorf("%w: %s", tangledclient.ErrRecordNotFound, commentURI)
}

func (f *fakeTangledAPI) GetRecordEditor(_ context.Context, recordURI string, _ bool) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ed, ok := f.editors[recordURI]; ok {
		return ed, f.editorCIDs[recordURI], nil
	}
	return "", "", fmt.Errorf("editor not found for %q", recordURI)
}

func (f *fakeTangledAPI) IsCollaborator(_ context.Context, repoDID, actorDID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.collaborators[repoDID][actorDID]
	return ok, nil
}

func (f *fakeTangledAPI) ListPipelinesForCommit(_ context.Context, repoRef, _ string) (*tangledclient.PipelineListView, error) {
	if v, ok := f.pipelines[repoRef]; ok {
		return v, nil
	}
	return nil, fmt.Errorf("no pipelines for %q", repoRef)
}

func (f *fakeTangledAPI) CollectPipelineLogs(_ context.Context, _ string, pipelineID string, opts spindle.LogCollectionOptions) (*spindle.LogCollectionResult, error) {
	f.mu.Lock()
	f.pipelineLogOpts = append(f.pipelineLogOpts, opts)
	f.mu.Unlock()
	if v, ok := f.pipelineLogs[pipelineID]; ok {
		return v, nil
	}
	return nil, fmt.Errorf("no logs for %q", pipelineID)
}

func (f *fakeTangledAPI) CommentOnPullRequest(_ context.Context, repoRef, rkey, body string, opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error) {
	f.mu.Lock()
	err := f.commentPostErr
	if err != nil {
		f.mu.Unlock()
		return nil, err
	}
	f.postedComments = append(f.postedComments, postedDirectComment{repo: repoRef, rkey: rkey, body: body, opts: opts})
	n := len(f.postedComments)
	f.mu.Unlock()
	rk := opts.CreateRkey
	if rk == "" {
		rk = fmt.Sprintf("3lf4ctrl%d", n)
	}
	return &tangledclient.CreatedRecordResult{
		URI:  fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionComment, rk),
		CID:  fmt.Sprintf("bafyctrl%d", n),
		Rkey: rk,
	}, nil
}

type fakeWorkspace struct {
	dir          string
	overrideHead string
}

func (w *fakeWorkspace) Prepare(_ context.Context, req workspace.Request) (workspace.Prepared, error) {
	head := req.HeadOID
	if w.overrideHead != "" {
		head = w.overrideHead
	}
	return workspace.Prepared{
		Dir:          w.dir,
		BaseOID:      req.BaseOID,
		HeadOID:      head,
		DiffStat:     "main.go | 2 +-",
		ChangedFiles: []string{"main.go", "other.go"},
		AddedLines:   25,
	}, nil
}

type recordedReview struct {
	resumeID             string
	prompt               string
	reviewMeta           reviewformat.Meta
	allowedRkey          string
	replyToURI           string
	replyToCID           string
	createRkey           string
	updateSummaryRkey    string
	skipConversationSave bool
}

type fakeRunner struct {
	mu         sync.Mutex
	reviews    []recordedReview
	noReceipts bool
}

func (r *fakeRunner) RunReview(_ context.Context, req agent.ReviewRequest) (agent.ReviewResult, error) {
	resumed := req.ResumeSessionID != ""
	sid := req.ResumeSessionID
	if sid == "" {
		sid = "session-1"
	}
	p := req.BuildPrompt(resumed)

	r.mu.Lock()
	r.reviews = append(r.reviews, recordedReview{
		resumeID:             req.ResumeSessionID,
		prompt:               p,
		reviewMeta:           req.ReviewMeta,
		allowedRkey:          req.AllowedRkey,
		replyToURI:           req.ReplyToURI,
		replyToCID:           req.ReplyToCID,
		createRkey:           req.CreateRkey,
		updateSummaryRkey:    req.UpdateSummaryRkey,
		skipConversationSave: req.SkipConversationSave,
	})
	n := len(r.reviews)
	noReceipts := r.noReceipts
	r.mu.Unlock()

	if noReceipts {
		return agent.ReviewResult{SessionID: sid, Resumed: resumed}, nil
	}

	commentRkey := fmt.Sprintf("3lf4comm%d", n)
	return agent.ReviewResult{
		SessionID: sid,
		Resumed:   resumed,
		PostedComments: []agent.CommentReceipt{{
			URI:         fmt.Sprintf("at://%s/org.tangled.feed.comment/%s", testRepoDID, commentRkey),
			CID:         fmt.Sprintf("bafycomment%d", n),
			CommentRkey: commentRkey,
		}},
	}, nil
}

func newFixtureAPI(ticketRkey, authorDID, authorHandle string) (*fakeTangledAPI, string) {
	ticketURI := fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionTicket, ticketRkey)
	targetBranch, openState := "main", "open"
	return &fakeTangledAPI{
		accounts: map[string][2]string{
			"alice.example.com":   {testOwnerDID, "alice.example.com"},
			testOwnerDID:          {testOwnerDID, "alice.example.com"},
			"bob.example.com":     {testAuthorDID, "bob.example.com"},
			testAuthorDID:         {testAuthorDID, "bob.example.com"},
			"thimble.example.com": {testBotDID, "thimble.example.com"},
			testBotDID:            {testBotDID, "thimble.example.com"},
		},
		tickets: map[string]*tangled.TrackDefs_TicketViewDetailed{
			ticketURI: {
				Uri: ticketURI,
				Cid: "bafyticket1",
				Repo: &tangled.RepoDefs_RepoViewBasic{
					Did:   testRepoDID,
					Slug:  "widget",
					Owner: &tangled.ActorDefs_ProfileViewBasic{Did: testOwnerDID, Handle: "alice.example.com"},
				},
				Author:       &tangled.ActorDefs_ProfileViewBasic{Did: authorDID, Handle: authorHandle},
				Title:        &tangled.TrackDefs_TicketViewDetailed_Title{MarkupMarkdown_Inline: &tangled.MarkupMarkdown_Inline{Text: "Fix race"}},
				State:        &openState,
				TargetBranch: &targetBranch,
				CreatedAt:    "2026-12-04T20:00:00Z",
			},
		},
		patches: map[string][]tangledclient.PatchInfo{
			ticketURI: {{
				URI: "at://" + testRepoDID + "/" + lex.CollectionPatch + "/bafypatch1",
				Patch: &tangled.ReviewPatch{
					Ticket: ticketRkey,
					Base:   &tangled.GitOid{Oid: testBaseOID},
					Head:   &tangled.GitOid{Oid: testHead1OID},
				},
			}},
		},
		editors:       map[string]string{},
		editorCIDs:    map[string]string{},
		liveComments:  map[string]*tangledclient.CommentInfo{},
		collaborators: map[string]map[string]struct{}{},
	}, ticketURI
}

func commitEvent(collection, rkey, cid string, record map[string]any) *jetstream.Event {
	return &jetstream.Event{
		DID:  testRepoDID,
		Kind: jetstream.KindCommit,
		Commit: &jetstream.Commit{
			Operation:  jetstream.OpCreate,
			Collection: collection,
			Rkey:       rkey,
			CID:        cid,
			Record:     record,
		},
	}
}

func testConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.DefaultConfig()
	cfg.Daemon.DataDir = t.TempDir()
	return cfg
}

func TestDaemonHandlesNewPRDedupAndFollowUpMentionResume(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ticketRkey := "3lf4abcd12345"
	commentRkey := "3lf4comm12345"
	api, ticketURI := newFixtureAPI(ticketRkey, testAuthorDID, "bob.example.com")
	api.setComment(ticketURI, commentRkey, "bafycomm1", testOwnerDID, "@thimble.example.com walkthrough")

	cfg := testConfig(t)
	cfg.Scope.Authors = []string{testAuthorDID}
	cfg.Mentions.Enabled = true
	cfg.Mentions.Accounts = []string{testBotDID}
	cfg.Mentions.Scope = config.MentionScopeConfigured
	cfg.Mentions.AllowedCallers = config.CallersCollaborators

	runner := &fakeRunner{}
	d, err := daemon.New(ctx, daemon.Dependencies{
		Config: cfg, Store: st, Tangled: api, Workspace: &fakeWorkspace{dir: t.TempDir()}, Runner: runner,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}

	ticketEv := commitEvent(lex.CollectionTicket, ticketRkey, "bafyticket1", map[string]any{
		"$type":        lex.CollectionTicket,
		"title":        map[string]any{"$type": "org.tangled.markup.markdown#inline", "text": "Fix race"},
		"state":        "open",
		"targetBranch": "main",
		"createdAt":    "2026-12-04T20:00:00Z",
	})
	d.HandleEvent(ctx, ticketEv)
	d.Wait()
	// Duplicate ticket event must be deduplicated.
	d.HandleEvent(ctx, ticketEv)
	d.Wait()

	// Freeform @mention without an explicit command must be ignored outside the LLM layer.
	api.setComment(ticketURI, "3lf4freeform1", "bafycomm0", testOwnerDID, "@thimble.example.com please double-check the lock ordering")
	d.HandleEvent(ctx, commitEvent(lex.CollectionComment, "3lf4freeform1", "bafycomm0", map[string]any{
		"$type": lex.CollectionComment,
		"subject": map[string]any{
			"$type": "com.atproto.repo.strongRef",
			"uri":   ticketURI,
			"cid":   "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku",
		},
		"body": map[string]any{
			"$type": "org.tangled.markup.markdown",
			"text":  "@thimble.example.com please double-check the lock ordering",
		},
		"createdAt": "2026-12-04T20:04:00Z",
	}))
	d.Wait()
	if len(runner.reviews) != 1 {
		t.Fatalf("freeform @mention triggered review: ran %d reviews, want 1", len(runner.reviews))
	}

	// Explicit `@thimble.example.com walkthrough` command resumes the saved review session
	// without re-fetching prior comments.
	hitsBeforeResume := api.listCommentsHits
	d.HandleEvent(ctx, commitEvent(lex.CollectionComment, commentRkey, "bafycomm1", map[string]any{
		"$type": lex.CollectionComment,
		"subject": map[string]any{
			"$type": "com.atproto.repo.strongRef",
			"uri":   ticketURI,
			"cid":   "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku",
		},
		"body": map[string]any{
			"$type": "org.tangled.markup.markdown",
			"text":  "@thimble.example.com walkthrough",
		},
		"createdAt": "2026-12-04T20:05:00Z",
	}))
	d.Wait()

	if len(runner.reviews) != 2 {
		t.Fatalf("ran %d reviews, want 2", len(runner.reviews))
	}
	if api.listCommentsHits != hitsBeforeResume {
		t.Fatalf("resumed review unexpectedly called ListComments (%d -> %d)", hitsBeforeResume, api.listCommentsHits)
	}
	if !runner.reviews[1].skipConversationSave {
		t.Fatalf("walkthrough should set SkipConversationSave=true")
	}
	if runner.reviews[0].resumeID != "" || !strings.Contains(runner.reviews[0].prompt, "Trigger: New pull request opened.") {
		t.Fatalf("unexpected first review: %+v", runner.reviews[0])
	}
	if runner.reviews[1].resumeID != "session-1" ||
		!strings.Contains(runner.reviews[1].prompt, "alice.example.com") ||
		!strings.Contains(runner.reviews[1].prompt, "Command: `@thimble walkthrough`") {
		t.Fatalf("unexpected second review: %+v", runner.reviews[1])
	}
}

func TestDaemonSkipsDuplicateRound1PatchTrigger(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ticketRkey := "3lf4dedup1234"
	api, ticketURI := newFixtureAPI(ticketRkey, testOwnerDID, "alice.example.com")

	cfg := testConfig(t)
	cfg.Scope.Owners = []string{testOwnerDID}
	cfg.Triggers.OnNewPR = true
	cfg.Triggers.OnNewPatch = true

	runner := &fakeRunner{}
	d, err := daemon.New(ctx, daemon.Dependencies{
		Config: cfg, Store: st, Tangled: api, Workspace: &fakeWorkspace{dir: t.TempDir()}, Runner: runner,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}

	d.HandleEvent(ctx, commitEvent(lex.CollectionTicket, ticketRkey, "bafyticket1", map[string]any{
		"$type":        lex.CollectionTicket,
		"title":        map[string]any{"$type": "org.tangled.markup.markdown#inline", "text": "Add feature"},
		"state":        "open",
		"targetBranch": "main",
		"createdAt":    "2026-12-04T20:00:00Z",
	}))
	d.Wait()

	// Companion round-1 patch with identical head1 must be skipped.
	d.HandleEvent(ctx, commitEvent(lex.CollectionPatch, "bafypatch1", "bafypatch1", map[string]any{
		"$type": lex.CollectionPatch, "ticket": ticketRkey,
		"base": map[string]any{"oid": testBaseOID}, "head": map[string]any{"oid": testHead1OID},
		"createdAt": "2026-12-04T20:00:01Z",
	}))
	d.Wait()
	if len(runner.reviews) != 1 {
		t.Fatalf("after round-1 duplicate patch: ran %d reviews, want 1", len(runner.reviews))
	}

	// Round-2 patch confirmed in Bobbin patch list triggers a resumed review.
	api.patches[ticketURI] = append([]tangledclient.PatchInfo{{
		URI: "at://" + testRepoDID + "/" + lex.CollectionPatch + "/bafypatch2",
		Patch: &tangled.ReviewPatch{
			Ticket: ticketRkey,
			Base:   &tangled.GitOid{Oid: testBaseOID},
			Head:   &tangled.GitOid{Oid: testHead2OID},
		},
	}}, api.patches[ticketURI]...)
	d.HandleEvent(ctx, commitEvent(lex.CollectionPatch, "bafypatch2", "bafypatch2", map[string]any{
		"$type": lex.CollectionPatch, "ticket": ticketRkey,
		"base": map[string]any{"oid": testBaseOID}, "head": map[string]any{"oid": testHead2OID},
		"createdAt": "2026-12-04T20:05:00Z",
	}))
	d.Wait()
	if len(runner.reviews) != 2 || runner.reviews[1].resumeID != "session-1" {
		t.Fatalf("after round-2 patch: reviews = %+v", runner.reviews)
	}
}

func TestSubscribeJetstreamCursorModes(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	api, _ := newFixtureAPI("rkey1", testOwnerDID, "alice.example.com")

	cfgFailover := testConfig(t)
	cfgFailover.Scope.Owners = []string{testOwnerDID}
	d1, err := daemon.New(ctx, daemon.Dependencies{Config: cfgFailover, Store: st, Tangled: api, Workspace: &fakeWorkspace{dir: t.TempDir()}, Runner: &fakeRunner{}})
	if err != nil {
		t.Fatal(err)
	}
	c1, key1, err := d1.SubscribeJetstream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = c1.Close()
	if key1 != "jetstream-v2-time" {
		t.Fatalf("failover streamKey = %q, want jetstream-v2-time", key1)
	}

	cfgSingle := testConfig(t)
	cfgSingle.Jetstream.FailoverHosts = nil
	cfgSingle.Scope.Owners = []string{testOwnerDID}
	d2, err := daemon.New(ctx, daemon.Dependencies{Config: cfgSingle, Store: st, Tangled: api, Workspace: &fakeWorkspace{dir: t.TempDir()}, Runner: &fakeRunner{}})
	if err != nil {
		t.Fatal(err)
	}
	c2, key2, err := d2.SubscribeJetstream(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = c2.Close()
	if want := "jetstream-v2-seq:" + cfgSingle.Jetstream.Host; key2 != want {
		t.Fatalf("single-host streamKey = %q, want %q", key2, want)
	}
}

type retryingFakeTangledAPI struct {
	*fakeTangledAPI
	called int
	onCall func()
}

func (r *retryingFakeTangledAPI) RetryPendingAttestations(context.Context) (int, int, []string, error) {
	r.called++
	if r.onCall != nil {
		r.onCall()
	}
	return 1, 0, nil, nil
}

func TestDaemonRunRetriesPendingAttestationsOnStartup(t *testing.T) {
	// Compile-time checks that tangledclient.Client satisfies Daemon interfaces.
	var (
		_ daemon.TangledAPI         = (*tangledclient.Client)(nil)
		_ daemon.SpindleOpener      = (*tangledclient.Client)(nil)
		_ daemon.AttestationRetrier = (*tangledclient.Client)(nil)
		_ daemon.WorktreeCleaner    = (*workspace.Manager)(nil)
		_ daemon.WorkspacePruner    = (*workspace.Manager)(nil)
	)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	baseAPI, _ := newFixtureAPI("rkey1", testOwnerDID, "alice.example.com")
	api := &retryingFakeTangledAPI{
		fakeTangledAPI: baseAPI,
		onCall:         cancel,
	}

	cfg := testConfig(t)
	cfg.Scope.Owners = []string{testOwnerDID}
	cfg.Jetstream.Host = "127.0.0.1:1"
	cfg.Jetstream.FailoverHosts = nil

	d, err := daemon.New(ctx, daemon.Dependencies{
		Config:       cfg,
		Store:        st,
		Tangled:      api,
		Attestations: api,
		Workspace:    &fakeWorkspace{dir: t.TempDir()},
		Runner:       &fakeRunner{},
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := d.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("d.Run() error = %v", err)
	}
	if api.called != 1 {
		t.Fatalf("RetryPendingAttestations called %d times, want 1", api.called)
	}
}

func TestDaemonSkipsDuplicateNewPRAfterPatchFirstDelivery(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ticketRkey := "3lf4patchfirst"
	api, _ := newFixtureAPI(ticketRkey, testOwnerDID, "alice.example.com")

	cfg := testConfig(t)
	cfg.Scope.Owners = []string{testOwnerDID}
	cfg.Triggers.OnNewPR = true
	cfg.Triggers.OnNewPatch = true

	runner := &fakeRunner{}
	d, err := daemon.New(ctx, daemon.Dependencies{
		Config: cfg, Store: st, Tangled: api, Workspace: &fakeWorkspace{dir: t.TempDir()}, Runner: runner,
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}

	// Patch event arrives first for head1.
	d.HandleEvent(ctx, commitEvent(lex.CollectionPatch, "bafypatch1", "bafypatch1", map[string]any{
		"$type": lex.CollectionPatch, "ticket": ticketRkey,
		"base": map[string]any{"oid": testBaseOID}, "head": map[string]any{"oid": testHead1OID},
		"createdAt": "2026-12-04T20:00:00Z",
	}))
	d.Wait()
	if len(runner.reviews) != 1 {
		t.Fatalf("after patch-first event: ran %d reviews, want 1", len(runner.reviews))
	}

	// Subsequent NewPR ticket event with the same head1 must be skipped.
	d.HandleEvent(ctx, commitEvent(lex.CollectionTicket, ticketRkey, "bafyticket1", map[string]any{
		"$type":        lex.CollectionTicket,
		"title":        map[string]any{"$type": "org.tangled.markup.markdown#inline", "text": "Fix race"},
		"state":        "open",
		"targetBranch": "main",
		"createdAt":    "2026-12-04T20:00:00Z",
	}))
	d.Wait()
	if len(runner.reviews) != 1 {
		t.Fatalf("after duplicate NewPR event for same head: ran %d reviews, want 1", len(runner.reviews))
	}
	if !strings.Contains(runner.reviews[0].prompt, "https://tangled.org/alice.example.com/widget/pulls/"+ticketRkey+"/0") {
		t.Fatalf("expected Tangled diff base URL in prompt:\n%s", runner.reviews[0].prompt)
	}
}

func TestDaemonSecurityAndDurabilityGuards(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ticketRkey := "88"
	api, ticketURI := newFixtureAPI(ticketRkey, testAuthorDID, "bob.example.com")

	cfg := testConfig(t)
	cfg.Scope.Authors = []string{testAuthorDID}
	cfg.Triggers.OnNewPR = true
	cfg.Mentions.Enabled = true
	cfg.Mentions.Accounts = []string{testBotDID}
	cfg.Mentions.Scope = config.MentionScopeConfigured
	cfg.Mentions.AllowedCallers = config.CallersCollaborators

	// 1. Runner returning zero posted comments must fail ReviewOnce (never silent success).
	noReceiptRunner := &fakeRunner{noReceipts: true}
	dFail, err := daemon.New(ctx, daemon.Dependencies{
		Config:           cfg,
		Store:            st,
		Tangled:          api,
		Workspace:        &fakeWorkspace{dir: t.TempDir()},
		Runner:           noReceiptRunner,
		SkipScopeResolve: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := dFail.ReviewOnce(ctx, testRepoDID, ticketRkey); !errors.Is(err, agent.ErrNoSubmission) {
		t.Fatalf("ReviewOnce with no posted comments = %v, want ErrNoSubmission", err)
	}

	// 2. Prepared workspace head mismatch must fail ReviewOnce.
	dMismatch, err := daemon.New(ctx, daemon.Dependencies{
		Config:           cfg,
		Store:            st,
		Tangled:          api,
		Workspace:        &fakeWorkspace{dir: t.TempDir(), overrideHead: "1111111111111111111111111111111111111111"},
		Runner:           &fakeRunner{},
		SkipScopeResolve: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := dMismatch.ReviewOnce(ctx, testRepoDID, ticketRkey); err == nil || !strings.Contains(err.Error(), "does not match requested patch head") {
		t.Fatalf("expected head mismatch error, got %v", err)
	}

	// 3. Unverified RepoDeclaration must NOT poison repo_cache.
	runner := &fakeRunner{}
	d, err := daemon.New(ctx, daemon.Dependencies{
		Config: cfg, Store: st, Tangled: api, Workspace: &fakeWorkspace{dir: t.TempDir()}, Runner: runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	spoofDecl := &jetstream.Event{
		DID:  "did:plc:attacker111111111111111",
		Kind: jetstream.KindCommit,
		Commit: &jetstream.Commit{
			Operation:  jetstream.OpCreate,
			Collection: lex.CollectionRepoDeclaration,
			Rkey:       "hijacked-fork",
			CID:        "bafyspoofdecl",
			Record: map[string]any{
				"$type":     lex.CollectionRepoDeclaration,
				"repo":      "did:plc:victimfork1111111111111",
				"createdAt": "2026-12-05T12:00:00Z",
			},
		},
	}
	d.HandleEvent(ctx, spoofDecl)
	if _, err := st.GetRepo(ctx, "did:plc:victimfork1111111111111"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unverified repo declaration polluted repo_cache: err=%v", err)
	}

	// 4. CID mismatch on comment editor must skip superseded version.
	mismatchURI := "at://" + testRepoDID + "/" + lex.CollectionComment + "/3lf4cidmis"
	api.editors[mismatchURI] = testOwnerDID
	api.editorCIDs[mismatchURI] = "bafynewer-cid"
	d.HandleEvent(ctx, commitEvent(lex.CollectionComment, "3lf4cidmis", "bafyolder-cid", map[string]any{
		"$type": lex.CollectionComment,
		"subject": map[string]any{
			"$type": "com.atproto.repo.strongRef",
			"uri":   ticketURI,
			"cid":   "bafyticket1",
		},
		"body": map[string]any{
			"$type": "org.tangled.markup.markdown",
			"text":  "@thimble.example.com pause",
		},
		"createdAt": "2026-12-05T12:00:00Z",
	}))
	d.Wait()
	if _, err := st.GetPRSession(ctx, ticketURI); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("CID-mismatched comment unexpectedly paused PR: err=%v", err)
	}

	// 5. Adjacent-version PR-body command transition:
	//    v1 "@thimble pause" -> pauses
	//    v2 title edit keeping "@thimble pause" -> deduplicated
	//    v3 remove "@thimble pause" -> clears stored command
	//    v4 restore "@thimble pause" -> runs again (new transition)
	ticketUpdate := func(rev, cid, title, body string) *jetstream.Event {
		ev := commitEvent(lex.CollectionTicket, ticketRkey, cid, map[string]any{
			"$type":        lex.CollectionTicket,
			"title":        map[string]any{"$type": "org.tangled.markup.markdown#inline", "text": title},
			"body":         map[string]any{"$type": "org.tangled.markup.markdown", "text": body},
			"state":        "open",
			"targetBranch": "main",
			"createdAt":    "2026-12-05T12:00:00Z",
		})
		ev.Commit.Operation = jetstream.OpUpdate
		ev.Commit.Rev = rev
		api.tickets[ticketURI].Cid = cid
		api.tickets[ticketURI].Body = &tangled.TrackDefs_TicketViewDetailed_Body{
			MarkupMarkdown: &tangled.MarkupMarkdown{Text: body},
		}
		api.editors[ticketURI] = testOwnerDID
		api.editorCIDs[ticketURI] = cid
		return ev
	}

	d.HandleEvent(ctx, ticketUpdate("3lf4abc000001", "bafyt-v1", "Fix race", "@thimble.example.com pause"))
	d.Wait()
	if len(api.postedComments) != 1 {
		t.Fatalf("v1 pause expected 1 confirmation, got %d", len(api.postedComments))
	}

	// Title-only edit keeping the same body command must NOT re-trigger.
	d.HandleEvent(ctx, ticketUpdate("3lf4abc000002", "bafyt-v2", "Fix race (updated title)", "@thimble.example.com pause"))
	d.Wait()
	if len(api.postedComments) != 1 {
		t.Fatalf("v2 title-only edit unexpectedly re-triggered pause: confirmations=%d", len(api.postedComments))
	}

	// Removing command clears tracked state, then restoring identical bytes
	// (same CID bafyt-v1 at a new commit rev) triggers again.
	d.HandleEvent(ctx, ticketUpdate("3lf4abc000003", "bafyt-v3", "Fix race", "No command anymore"))
	d.Wait()
	d.HandleEvent(ctx, ticketUpdate("3lf4abc000004", "bafyt-v1", "Fix race", "@thimble.example.com pause"))
	d.Wait()
	if len(api.postedComments) != 2 {
		t.Fatalf("v4 restored pause expected 2 confirmations, got %d", len(api.postedComments))
	}
}
