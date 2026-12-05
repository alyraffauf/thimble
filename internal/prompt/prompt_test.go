package prompt_test

import (
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/prompt"
	"github.com/alyraffauf/thimble/internal/repoconfig"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/tangledclient"
)

func TestBuildInitialAndMentionPrompts(t *testing.T) {
	initial := prompt.Build(prompt.ReviewInput{
		Trigger:      scope.TriggerNewPR,
		RepoTarget:   "alice.example.com/thimble",
		RepoDID:      "did:plc:repo1",
		TicketRkey:   "3lf4abc",
		TicketURI:    "at://did:plc:repo1/org.tangled.track.ticket/3lf4abc",
		Title:        "Fix race in cursor save",
		Body:         "Makes cursor updates monotonic.",
		Author:       "bob.example.com",
		TargetBranch: "main",
		WorkspaceDir: "/tmp/ws/3lf4abc",
		BaseOID:      "aaaa",
		HeadOID:      "bbbb",
		DiffStat:     "store.go | 4 ++--",
		DiffPatch:    "@@ -1,1 +1,1 @@\n-old\n+new\n",
	})

	for _, want := range []string{
		"comment_on_pull_request",
		"alice.example.com/thimble",
		"3lf4abc",
		"path/to/file:line",
		"<details><summary>Walkthrough</summary>",
		"<details><summary>Review (N findings)</summary>",
		"**Verdict: Mergeable as-is**",
		"**Verdict: Mergeable with fixes**",
		"**Verdict: Needs changes**",
		"**Verdict: Do not merge**",
		"Fix race in cursor save",
		"@@ -1,1 +1,1 @@",
	} {
		if !strings.Contains(initial, want) {
			t.Fatalf("initial prompt missing %q:\n%s", want, initial)
		}
	}

	walkthroughMention := prompt.Build(prompt.ReviewInput{
		Trigger:        scope.TriggerMention,
		MentionCommand: scope.CommandWalkthrough,
		RepoTarget:     "alice.example.com/thimble",
		RepoDID:        "did:plc:repo1",
		TicketRkey:     "3lf4abc",
		TicketURI:      "at://did:plc:repo1/org.tangled.track.ticket/3lf4abc",
		TriggerActor:   "alice.example.com",
		PriorComments: []tangledclient.CommentInfo{
			{EditorDID: "did:plc:bob", Body: "Initial note", CreatedAt: "2026-12-04T20:00:00Z"},
		},
		ResumedSession: false,
	})
	for _, want := range []string{
		"@mention command by alice.example.com",
		"Command: `@thimble walkthrough`",
		"<details><summary>Walkthrough</summary>",
		"Recent PR discussion",
		"Initial note",
	} {
		if !strings.Contains(walkthroughMention, want) {
			t.Fatalf("walkthrough mention prompt missing %q:\n%s", want, walkthroughMention)
		}
	}
	for _, forbidden := range []string{
		"<details><summary>Review (N findings)</summary>",
		"**Verdict: Mergeable as-is**",
	} {
		if strings.Contains(walkthroughMention, forbidden) {
			t.Fatalf("walkthrough mention prompt should not contain %q:\n%s", forbidden, walkthroughMention)
		}
	}
}

func TestBuildCapsOversizedFieldsAndIncludesForkMetadata(t *testing.T) {
	comments := make([]tangledclient.CommentInfo, 0, 20)
	for i := 0; i < 20; i++ {
		comments = append(comments, tangledclient.CommentInfo{
			EditorDID: "did:plc:user",
			CreatedAt: "2026-12-05T10:00:00Z",
			Body:      strings.Repeat("a", 3000),
		})
	}
	comments[len(comments)-1].Body = "LATEST_COMMENT_SENTINEL"

	out := prompt.Build(prompt.ReviewInput{
		Trigger:       scope.TriggerNewPR,
		RepoTarget:    "alice.example.com/thimble",
		RepoDID:       "did:plc:repo1",
		TicketRkey:    "4",
		DiffBaseURL:   "https://tangled.org/alice.example.com/thimble/pulls/4/1",
		TargetBranch:  "main",
		SourceBranch:  "fix-race",
		SourceRepo:    "did:plc:fork123",
		Body:          strings.Repeat("B", 30000),
		DiffStat:      strings.Repeat("S", 30000),
		PriorComments: comments,
	})

	for _, want := range []string{
		"- Source branch: fix-race",
		"- Source repository (fork): did:plc:fork123",
		"https://tangled.org/alice.example.com/thimble/pulls/4/1",
		"LATEST_COMMENT_SENTINEL",
		"... (truncated)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("prompt missing %q", want)
		}
	}
	// Total prompt should remain bounded well below the raw ~120 KiB input.
	if len(out) > 60*1024 {
		t.Fatalf("prompt was not bounded: len=%d", len(out))
	}
}

func TestBuildRepoInstructionsTrivialDiffAndWalkthroughCommand(t *testing.T) {
	p := prompt.Build(prompt.ReviewInput{
		Trigger:         scope.TriggerNewPatch,
		RepoTarget:      "alice.example.com/thimble",
		RepoDID:         "did:plc:repo1",
		TicketRkey:      "4",
		BaseOID:         "aaaa",
		HeadOID:         "cccc",
		PreviousHeadOID: "bbbb",
		InterdiffStat:   "pkg/auth/token.go | 2 +-",
		InterdiffPatch:  "@@ -1 +1 @@\n-old\n+new\n",
		IgnoredFiles:    []string{"go.sum"},
		RepoInstructions: []repoconfig.InstructionDoc{
			{Path: "AGENTS.md", Content: "Always check context cancellation."},
		},
		PathInstructions: []repoconfig.MatchedPathInstruction{
			{Pattern: "pkg/auth/**", Instructions: "Verify token expiry checks.", MatchedFiles: []string{"pkg/auth/token.go"}},
		},
		LinkedIssues: []prompt.LinkedIssueContext{
			{Repo: "alice.example.com/thimble", Rkey: "12", URL: "https://tangled.org/alice.example.com/thimble/issues/12", Title: "Token leak", State: "open", Body: "Tokens stay valid after logout."},
		},
		FailingCI: []prompt.FailingWorkflowContext{
			{PipelineID: "42", WorkflowName: "test.yml", Status: "failed", URL: "https://tangled.org/alice.example.com/thimble/pipelines/42/workflow/test.yml", LogTail: "FAIL TestToken"},
		},
		SkipWalkthrough: true,
		UpdatingSummary: true,
	})

	for _, want := range []string{
		"Always check context cancellation.",
		"Verify token expiry checks.",
		"go.sum",
		"Incremental changes since previous review",
		"https://tangled.org/alice.example.com/thimble/issues/12",
		"https://tangled.org/alice.example.com/thimble/pipelines/42/workflow/test.yml",
		"FAIL TestToken",
		"skip the walkthrough",
		"Minor suggestions",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt missing %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "<details><summary>Walkthrough</summary>") {
		t.Fatalf("trivial diff prompt should omit walkthrough request:\n%s", p)
	}

	walkthrough := prompt.Build(prompt.ReviewInput{
		Trigger:         scope.TriggerMention,
		MentionCommand:  scope.CommandWalkthrough,
		RepoTarget:      "alice.example.com/thimble",
		TicketRkey:      "4",
		TriggerActor:    "alice.example.com",
		SkipWalkthrough: true,
	})
	if !strings.Contains(walkthrough, "<details><summary>Walkthrough</summary>") {
		t.Fatalf("explicit walkthrough command should request collapsed walkthrough:\n%s", walkthrough)
	}
}
