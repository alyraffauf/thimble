package daemon

import (
	"testing"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/workspace"
)

func TestBuildPRSession(t *testing.T) {
	const (
		ticketURI = "at://did:web:repo1.test/org.tangled.track.ticket/3lf4ticket001"
		runnerKey = "native:anthropic:model"
		dir       = "/ws/3lf4ticket001"
		oldHead   = "1111111111111111111111111111111111111111"
		newHead   = "2222222222222222222222222222222222222222"
		summaryRK = "3lf4summary01"
	)
	summaryURI := "at://did:web:repo1.test/org.tangled.feed.comment/" + summaryRK
	posted := []agent.CommentReceipt{{URI: summaryURI, CommentRkey: summaryRK}}
	prev := store.PRSession{LastReviewedHeadOID: oldHead, SessionID: "old-sess"}

	tests := []struct {
		name     string
		job      reviewJob
		prepared workspace.Prepared
		res      agent.ReviewResult
		want     *store.PRSession
	}{
		{
			name:     "walkthrough never persists a session",
			job:      reviewJob{Trigger: scope.TriggerMention, MentionCommand: scope.CommandWalkthrough},
			prepared: workspace.Prepared{Dir: dir, HeadOID: newHead},
			res:      agent.ReviewResult{SessionID: "sess-1", PostedComments: posted},
			want:     nil,
		},
		{
			name:     "automatic review records head, session, and summary pointer",
			job:      reviewJob{Trigger: scope.TriggerNewPR},
			prepared: workspace.Prepared{Dir: dir, HeadOID: newHead},
			res:      agent.ReviewResult{SessionID: "sess-1", PostedComments: posted},
			want: &store.PRSession{
				SessionID: "sess-1", LastReviewedHeadOID: newHead,
				SummaryCommentRkey: summaryRK, SummaryCommentURI: summaryURI,
			},
		},
		{
			name:     "mention review never moves the summary pointer",
			job:      reviewJob{Trigger: scope.TriggerMention, MentionCommand: scope.CommandReview},
			prepared: workspace.Prepared{Dir: dir, HeadOID: newHead},
			res:      agent.ReviewResult{SessionID: "sess-1", PostedComments: posted},
			want:     &store.PRSession{SessionID: "sess-1", LastReviewedHeadOID: newHead},
		},
		{
			name:     "summary rkey falls back to the comment URI",
			job:      reviewJob{Trigger: scope.TriggerNewPatch},
			prepared: workspace.Prepared{Dir: dir, HeadOID: newHead},
			res:      agent.ReviewResult{PostedComments: []agent.CommentReceipt{{URI: summaryURI}}},
			want: &store.PRSession{
				LastReviewedHeadOID: newHead,
				SummaryCommentRkey:  summaryRK, SummaryCommentURI: summaryURI,
			},
		},
		{
			name:     "unknown prepared head keeps the previous head",
			job:      reviewJob{Trigger: scope.TriggerMention, MentionCommand: scope.CommandReview},
			prepared: workspace.Prepared{Dir: dir},
			res:      agent.ReviewResult{SessionID: "sess-2", PostedComments: posted},
			want:     &store.PRSession{SessionID: "sess-2", LastReviewedHeadOID: oldHead},
		},
		{
			name:     "nothing changed persists nothing",
			job:      reviewJob{Trigger: scope.TriggerMention, MentionCommand: scope.CommandReview},
			prepared: workspace.Prepared{Dir: dir, HeadOID: oldHead},
			res:      agent.ReviewResult{PostedComments: posted},
			want:     nil,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.job.TicketURI = ticketURI
			tc.job.TicketRkey = "3lf4ticket001"
			got := buildPRSession(tc.job, testRepoDID, tc.prepared, prev, tc.res, runnerKey)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("got %+v, want nil", *got)
				}
				return
			}
			want := *tc.want
			want.TicketURI = ticketURI
			want.RepoDID = testRepoDID
			want.TicketRkey = "3lf4ticket001"
			want.WorkspacePath = tc.prepared.Dir
			want.RunnerKey = runnerKey
			if got == nil || *got != want {
				t.Fatalf("got %+v, want %+v", got, want)
			}
		})
	}
}

func TestBuildWorkspaceRequestForkPatch(t *testing.T) {
	branch := "main"
	view := &tangled.TrackDefs_TicketViewDetailed{
		TargetBranch: &branch,
		Repo:         &tangled.RepoDefs_RepoViewBasic{Did: testRepoDID},
	}
	patch := &tangled.ReviewPatch{
		Source: &tangled.ReviewPatch_Source{Repo: "did:web:fork.test", Branch: "feature"},
		Base:   &tangled.GitOid{Oid: testBaseOID},
		Head:   &tangled.GitOid{Oid: testHeadOID2},
	}
	got := buildWorkspaceRequest(view, "3lf4ticket001", patch, store.PRSession{LastReviewedHeadOID: testHeadOID1}, "https://git/target", "https://git/fork")
	want := workspace.Request{
		RepoDID:        testRepoDID,
		TicketRkey:     "3lf4ticket001",
		TargetCloneURL: "https://git/target",
		SourceCloneURL: "https://git/fork",
		SourceBranch:   "feature",
		BaseOID:        testBaseOID,
		HeadOID:        testHeadOID2,
		PrevHeadOID:    testHeadOID1,
		TargetBranch:   "main",
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if repo := forkSourceRepo(view, patch); repo != "did:web:fork.test" {
		t.Fatalf("forkSourceRepo = %q, want fork DID", repo)
	}
	patch.Source.Repo = testRepoDID
	if repo := forkSourceRepo(view, patch); repo != "" {
		t.Fatalf("forkSourceRepo for same-repo patch = %q, want empty", repo)
	}
}
