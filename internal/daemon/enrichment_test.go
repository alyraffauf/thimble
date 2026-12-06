package daemon_test

import (
	"context"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/daemon"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
)

func TestPauseResumeThreadingInPlaceUpdateAndEnrichment(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ticketRkey := "42"
	api, ticketURI := newFixtureAPI(ticketRkey, testAuthorDID, "bob.example.com")
	api.tickets[ticketURI].Body = &tangled.TrackDefs_TicketViewDetailed_Body{
		MarkupMarkdown: &tangled.MarkupMarkdown{
			Text: "Fixes #10 and follows up on #11.",
		},
	}
	api.issues = map[string]*tangledclient.TicketDetailView{
		"alice.example.com/widget#10": {
			Rkey:  "10",
			Title: "Nil map panic on zero Store",
			State: "open",
			Body:  "Calling GetOrSet on zero Store panics.",
		},
		"alice.example.com/widget#11": {
			Rkey:         "11",
			Title:        "Prior refactor PR",
			State:        "merged",
			TargetBranch: "main",
		},
	}
	api.pipelines = map[string]*tangledclient.PipelineListView{
		"alice.example.com/widget": {
			Repo: testRepoDID,
			Pipelines: []spindle.Pipeline{{
				ID:     "3n3pipe123",
				Commit: testHead1OID,
				Workflows: []spindle.Workflow{
					{ID: "lint.yml", Name: "lint.yml", Status: "success"},
					{ID: "test.yml", Name: "test.yml", Status: "failed", Error: "exit status 1"},
				},
			}},
		},
	}
	api.pipelineLogs = map[string]*spindle.LogCollectionResult{
		"3n3pipe123": {
			PipelineID: "3n3pipe123",
			Events: []spindle.PipelineLogEvent{
				{Type: "data", Data: &spindle.PipelineLogData{Workflow: "test.yml", Content: "FAIL: TestStorePanic"}},
			},
		},
	}

	cfg := testConfig(t)
	cfg.Scope.Authors = []string{testAuthorDID}
	cfg.Triggers.OnNewPR = true
	cfg.Triggers.OnNewPatch = true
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

	// 1. Initial PR review injects verified /issues/10, /pulls/11, and /pipelines/.../workflow/test.yml URLs.
	d.HandleEvent(ctx, commitEvent(lex.CollectionTicket, ticketRkey, "bafyticket1", map[string]any{
		"$type":        lex.CollectionTicket,
		"title":        map[string]any{"$type": "org.tangled.markup.markdown#inline", "text": "Fix race"},
		"state":        "open",
		"targetBranch": "main",
		"createdAt":    "2026-12-05T12:00:00Z",
	}))
	d.Wait()
	if len(runner.reviews) != 1 {
		t.Fatalf("expected 1 initial review, got %d", len(runner.reviews))
	}
	initialPrompt := runner.reviews[0].prompt
	for _, want := range []string{
		"https://tangled.org/alice.example.com/widget/issues/10",
		"https://tangled.org/alice.example.com/widget/pulls/11",
		"https://tangled.org/alice.example.com/widget/pipelines/3n3pipe123/workflow/test.yml",
		"FAIL: TestStorePanic",
	} {
		if !strings.Contains(initialPrompt, want) {
			t.Fatalf("initial prompt missing %q:\n%s", want, initialPrompt)
		}
	}

	sess, err := st.GetPRSession(ctx, ticketURI)
	if err != nil {
		t.Fatalf("GetPRSession: %v", err)
	}
	if sess.SummaryCommentRkey != "3lf4comm1" {
		t.Fatalf("SummaryCommentRkey = %q, want 3lf4comm1", sess.SummaryCommentRkey)
	}

	// 2. `@thimble pause` sets paused, replies threaded to the comment, and does NOT invoke the LLM runner.
	pauseCommentURI := api.setComment(ticketURI, "3lf4pause1", "bafypause1", testOwnerDID, "@thimble.example.com pause")
	d.HandleEvent(ctx, commitEvent(lex.CollectionComment, "3lf4pause1", "bafypause1", map[string]any{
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
		"createdAt": "2026-12-05T12:01:00Z",
	}))
	d.Wait()
	if len(runner.reviews) != 1 {
		t.Fatalf("pause command should not invoke LLM runner, got %d reviews", len(runner.reviews))
	}
	if len(api.postedComments) != 1 {
		t.Fatalf("expected 1 pause confirmation comment, got %d", len(api.postedComments))
	}
	if api.postedComments[0].opts.ReplyToURI != pauseCommentURI || api.postedComments[0].opts.ReplyToCID != "bafypause1" {
		t.Fatalf("pause reply not threaded: %+v", api.postedComments[0].opts)
	}

	// 3. New patch while paused is skipped automatically.
	patch2Rec := map[string]any{
		"$type":     lex.CollectionPatch,
		"ticket":    ticketRkey,
		"base":      map[string]any{"oid": testBaseOID},
		"head":      map[string]any{"oid": testHead2OID},
		"createdAt": "2026-12-05T12:02:00Z",
	}
	api.patches[ticketURI] = append([]tangledclient.PatchInfo{{
		URI: "at://" + testRepoDID + "/" + lex.CollectionPatch + "/3lf4patch2",
		Patch: &tangled.ReviewPatch{
			Ticket: ticketRkey,
			Base:   &tangled.GitOid{Oid: testBaseOID},
			Head:   &tangled.GitOid{Oid: testHead2OID},
		},
	}}, api.patches[ticketURI]...)
	d.HandleEvent(ctx, commitEvent(lex.CollectionPatch, "3lf4patch2", "bafypatch2", patch2Rec))
	d.Wait()
	if len(runner.reviews) != 1 {
		t.Fatalf("automatic new patch while paused should be skipped, got %d reviews", len(runner.reviews))
	}

	// 4. `@thimble review` while paused still runs a fresh (non-resumed) review threaded to the comment.
	reviewCommentURI := api.setComment(ticketURI, "3lf4rev1", "bafyrev1", testOwnerDID, "@thimble.example.com review")
	d.HandleEvent(ctx, commitEvent(lex.CollectionComment, "3lf4rev1", "bafyrev1", map[string]any{
		"$type": lex.CollectionComment,
		"subject": map[string]any{
			"$type": "com.atproto.repo.strongRef",
			"uri":   ticketURI,
			"cid":   "bafyticket1",
		},
		"body": map[string]any{
			"$type": "org.tangled.markup.markdown",
			"text":  "@thimble.example.com review",
		},
		"createdAt": "2026-12-05T12:03:00Z",
	}))
	d.Wait()
	if len(runner.reviews) != 2 {
		t.Fatalf("expected @thimble review to run while paused, got %d reviews", len(runner.reviews))
	}
	if runner.reviews[1].resumeID != "" {
		t.Fatalf("@thimble review should force fresh session, got resumeID=%q", runner.reviews[1].resumeID)
	}
	if runner.reviews[1].replyToURI != reviewCommentURI || runner.reviews[1].replyToCID != "bafyrev1" {
		t.Fatalf("@thimble review should thread reply, got uri=%q cid=%q", runner.reviews[1].replyToURI, runner.reviews[1].replyToCID)
	}

	// 5. `@thimble resume` unpauses, then a subsequent new patch updates the original summary comment in place.
	api.setComment(ticketURI, "3lf4res1", "bafyres1", testOwnerDID, "@thimble.example.com resume")
	d.HandleEvent(ctx, commitEvent(lex.CollectionComment, "3lf4res1", "bafyres1", map[string]any{
		"$type": lex.CollectionComment,
		"subject": map[string]any{
			"$type": "com.atproto.repo.strongRef",
			"uri":   ticketURI,
			"cid":   "bafyticket1",
		},
		"body": map[string]any{
			"$type": "org.tangled.markup.markdown",
			"text":  "@thimble.example.com resume",
		},
		"createdAt": "2026-12-05T12:04:00Z",
	}))
	d.Wait()
	if len(api.postedComments) != 2 {
		t.Fatalf("expected resume confirmation comment, got %d", len(api.postedComments))
	}

	const head3 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	patch3Rec := map[string]any{
		"$type":     lex.CollectionPatch,
		"ticket":    ticketRkey,
		"base":      map[string]any{"oid": testBaseOID},
		"head":      map[string]any{"oid": head3},
		"createdAt": "2026-12-05T12:05:00Z",
	}
	api.patches[ticketURI] = append([]tangledclient.PatchInfo{{
		URI: "at://" + testRepoDID + "/" + lex.CollectionPatch + "/3lf4patch3",
		Patch: &tangled.ReviewPatch{
			Ticket: ticketRkey,
			Base:   &tangled.GitOid{Oid: testBaseOID},
			Head:   &tangled.GitOid{Oid: head3},
		},
	}}, api.patches[ticketURI]...)
	d.HandleEvent(ctx, commitEvent(lex.CollectionPatch, "3lf4patch3", "bafypatch3", patch3Rec))
	d.Wait()
	if len(runner.reviews) != 3 {
		t.Fatalf("expected new patch after resume to trigger review, got %d", len(runner.reviews))
	}
	if runner.reviews[2].updateSummaryRkey != "3lf4comm1" {
		t.Fatalf("expected new patch to update summary comment 3lf4comm1 in place, got %q", runner.reviews[2].updateSummaryRkey)
	}
}

func TestDaemonSolRegressions(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ticketRkey := "77"
	api, ticketURI := newFixtureAPI(ticketRkey, testAuthorDID, "bob.example.com")
	api.pipelines = map[string]*tangledclient.PipelineListView{
		"alice.example.com/widget": {
			Repo: testRepoDID,
			Pipelines: []spindle.Pipeline{
				{
					ID:        "3n3pushpipe",
					Commit:    testHead1OID,
					CreatedAt: "2026-12-05T12:01:00Z",
					Trigger:   map[string]any{"kind": "push"},
					Workflows: []spindle.Workflow{
						{ID: "unit.yml", Name: "Unit tests", Status: "success"},
					},
				},
				{
					ID:        "3n3prpipe",
					Commit:    testHead1OID,
					CreatedAt: "2026-12-05T12:00:00Z",
					Trigger:   map[string]any{"kind": "pull_request"},
					Workflows: []spindle.Workflow{
						{ID: "unit.yml", Name: "Unit tests", Status: "failed", Error: "exit 1"},
					},
				},
			},
		},
	}
	api.pipelineLogs = map[string]*spindle.LogCollectionResult{
		"3n3prpipe": {
			PipelineID: "3n3prpipe",
			StopReason: "eof",
			Events: []spindle.PipelineLogEvent{
				{Type: "data", Data: &spindle.PipelineLogData{Workflow: "unit.yml", Content: "FAIL: TestPRPipeline"}},
			},
		},
	}

	cfg := testConfig(t)
	cfg.Daemon.Concurrency = 4
	cfg.Scope.Authors = []string{testAuthorDID}
	cfg.Triggers.OnNewPR = true
	cfg.Triggers.OnNewPatch = true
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

	// 1. Cross-repo comment spoofing must be rejected before applying pause.
	foreignEvent := commitEvent(lex.CollectionComment, "3lf4spoof1", "bafyspoof1", map[string]any{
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
	})
	foreignEvent.DID = "did:plc:attacker9999999999999999"
	api.editors["at://"+foreignEvent.DID+"/"+lex.CollectionComment+"/3lf4spoof1"] = testOwnerDID
	d.HandleEvent(ctx, foreignEvent)
	d.Wait()
	if _, err := st.GetPRSession(ctx, ticketURI); err == nil {
		t.Fatalf("cross-repo spoofed pause unexpectedly created PR session")
	}
	if len(api.postedComments) != 0 {
		t.Fatalf("cross-repo spoofed pause unexpectedly posted confirmation comment")
	}

	// 2. Walkthrough on head1 must NOT suppress the subsequent automatic new_pr review on head1.
	api.setComment(ticketURI, "3lf4wt1", "bafywt1", testOwnerDID, "@thimble.example.com walkthrough")
	d.HandleEvent(ctx, commitEvent(lex.CollectionComment, "3lf4wt1", "bafywt1", map[string]any{
		"$type": lex.CollectionComment,
		"subject": map[string]any{
			"$type": "com.atproto.repo.strongRef",
			"uri":   ticketURI,
			"cid":   "bafyticket1",
		},
		"body": map[string]any{
			"$type": "org.tangled.markup.markdown",
			"text":  "@thimble.example.com walkthrough",
		},
		"createdAt": "2026-12-05T12:00:10Z",
	}))
	d.Wait()
	if len(runner.reviews) != 1 {
		t.Fatalf("expected walkthrough to run, got %d reviews", len(runner.reviews))
	}
	if !strings.Contains(runner.reviews[0].prompt, "FAIL: TestPRPipeline") {
		t.Fatalf("expected PR-triggered CI failure in prompt, got:\n%s", runner.reviews[0].prompt)
	}
	if len(api.pipelineLogOpts) == 0 || len(api.pipelineLogOpts[0].Workflows) != 1 || api.pipelineLogOpts[0].Workflows[0] != "unit.yml" {
		t.Fatalf("expected CollectPipelineLogs to subscribe to workflow ID unit.yml, got %+v", api.pipelineLogOpts)
	}
	if !api.pipelineLogOpts[0].Tail {
		t.Fatalf("expected CollectPipelineLogs to request Tail=true")
	}

	// Automatic new_pr review for the SAME head1 must still run (not suppressed by walkthrough!).
	d.HandleEvent(ctx, commitEvent(lex.CollectionTicket, ticketRkey, "bafyticket1", map[string]any{
		"$type":        lex.CollectionTicket,
		"title":        map[string]any{"$type": "org.tangled.markup.markdown#inline", "text": "Fix bug"},
		"state":        "open",
		"targetBranch": "main",
		"createdAt":    "2026-12-05T12:00:20Z",
	}))
	d.Wait()
	if len(runner.reviews) != 2 {
		t.Fatalf("expected automatic PR review after walkthrough on same head, got %d reviews", len(runner.reviews))
	}

	// 3. Queue pause then resume WITHOUT calling Wait() between them; strict per-PR FIFO
	// guarantees pause executes first and resume second, leaving Paused == false.
	api.setComment(ticketURI, "3lf4fifo1", "bafyfifo1", testOwnerDID, "@thimble.example.com pause")
	api.setComment(ticketURI, "3lf4fifo2", "bafyfifo2", testOwnerDID, "@thimble.example.com resume")
	d.HandleEvent(ctx, commitEvent(lex.CollectionComment, "3lf4fifo1", "bafyfifo1", map[string]any{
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
		"createdAt": "2026-12-05T12:01:00Z",
	}))
	d.HandleEvent(ctx, commitEvent(lex.CollectionComment, "3lf4fifo2", "bafyfifo2", map[string]any{
		"$type": lex.CollectionComment,
		"subject": map[string]any{
			"$type": "com.atproto.repo.strongRef",
			"uri":   ticketURI,
			"cid":   "bafyticket1",
		},
		"body": map[string]any{
			"$type": "org.tangled.markup.markdown",
			"text":  "@thimble.example.com resume",
		},
		"createdAt": "2026-12-05T12:01:01Z",
	}))
	d.Wait()

	sess, err := st.GetPRSession(ctx, ticketURI)
	if err != nil {
		t.Fatalf("GetPRSession: %v", err)
	}
	if sess.Paused {
		t.Fatalf("expected Paused=false after FIFO pause->resume without Wait(), got Paused=true")
	}

	// 4. Superseded comment edit: a queued pause command whose live comment was edited
	// to remove the command before execution must not pause the PR.
	editedURI := api.setComment(ticketURI, "3lf4edit1", "bafyedit-old-v1", testOwnerDID, "@thimble.example.com pause")
	// Simulate live record already updated to v2 removing the command when GetCommentByURI runs.
	api.liveComments[editedURI] = &tangledclient.CommentInfo{
		URI:       editedURI,
		CID:       "bafyedit-live-v2",
		EditorDID: testOwnerDID,
		Body:      "Never mind, edited out the command.",
	}
	d.HandleEvent(ctx, commitEvent(lex.CollectionComment, "3lf4edit1", "bafyedit-old-v1", map[string]any{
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
		"createdAt": "2026-12-05T12:02:00Z",
	}))
	d.Wait()
	sess, err = st.GetPRSession(ctx, ticketURI)
	if err != nil {
		t.Fatalf("GetPRSession: %v", err)
	}
	if sess.Paused {
		t.Fatalf("superseded edited pause command unexpectedly paused the PR")
	}

	// 5. Comment edited by an unauthorized actor before execution must be rejected
	// even if the command text remains present.
	hijackURI := api.setComment(ticketURI, "3lf4hijack1", "bafyhijack-v1", testOwnerDID, "@thimble.example.com pause")
	api.liveComments[hijackURI] = &tangledclient.CommentInfo{
		URI:       hijackURI,
		CID:       "bafyhijack-v2",
		EditorDID: "did:plc:unauthorized999999999999",
		Body:      "@thimble.example.com pause",
	}
	d.HandleEvent(ctx, commitEvent(lex.CollectionComment, "3lf4hijack1", "bafyhijack-v1", map[string]any{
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
		"createdAt": "2026-12-05T12:03:00Z",
	}))
	d.Wait()
	sess, err = st.GetPRSession(ctx, ticketURI)
	if err != nil {
		t.Fatalf("GetPRSession: %v", err)
	}
	if sess.Paused {
		t.Fatalf("comment re-edited by unauthorized actor unexpectedly paused the PR")
	}
}
