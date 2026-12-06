package prompt_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/prompt"
	"github.com/alyraffauf/thimble/internal/repoconfig"
	"github.com/alyraffauf/thimble/internal/scope"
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
		PolicyOID:    "pppp",
		HeadOID:      "bbbb",
		DiffStat:     "store.go | 4 ++--",
		DiffPatch:    "@@ -1,1 +1,1 @@\n-old\n+new\n",
	})

	for _, want := range []string{
		"comment_on_pull_request",
		"alice.example.com/thimble",
		"3lf4abc",
		"`findings`",
		"`walkthrough`",
		"`review_summary`",
		"`Do not merge`",
		"`Needs changes`",
		"`Mergeable with fixes`",
		"`Mergeable as-is`",
		"Fix race in cursor save",
		"@@ -1,1 +1,1 @@",
		"pppp",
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
		PriorComments: []prompt.Comment{
			{EditorDID: "did:plc:bob", Body: "Initial note", CreatedAt: "2026-12-04T20:00:00Z"},
		},
		ResumedSession: false,
	})
	for _, want := range []string{
		"@mention command by alice.example.com",
		"Command: `@thimble walkthrough`",
		"using the `walkthrough` parameter",
		"Recent PR discussion",
		"Initial note",
	} {
		if !strings.Contains(walkthroughMention, want) {
			t.Fatalf("walkthrough mention prompt missing %q:\n%s", want, walkthroughMention)
		}
	}
	for _, forbidden := range []string{
		"`review_summary`",
		"`Mergeable as-is`",
	} {
		if strings.Contains(walkthroughMention, forbidden) {
			t.Fatalf("walkthrough mention prompt should not contain %q:\n%s", forbidden, walkthroughMention)
		}
	}
}

func TestBuildCapsOversizedFieldsAndIncludesForkMetadata(t *testing.T) {
	comments := make([]prompt.Comment, 0, 20)
	for i := 0; i < 20; i++ {
		comments = append(comments, prompt.Comment{
			EditorDID: "did:plc:user",
			CreatedAt: "2026-12-05T10:00:00Z",
			Body:      strings.Repeat("a", 3000),
		})
	}
	comments[len(comments)-1].Body = "LATEST_COMMENT_SENTINEL"

	ignored := make([]string, 0, 60)
	for i := 0; i < 60; i++ {
		ignored = append(ignored, fmt.Sprintf("gen/file_%02d.pb.go", i))
	}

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
		DiffPatch:     "+```go\n+func trap() {}\n+```\n",
		IgnoredFiles:  ignored,
		PriorComments: comments,
	})

	for _, want := range []string{
		"- Source branch: fix-race",
		"- Source repository (fork): did:plc:fork123",
		"https://tangled.org/alice.example.com/thimble/pulls/4/1",
		"LATEST_COMMENT_SENTINEL",
		"... (truncated)",
		"````diff",
		"(+40 more)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("prompt missing %q", want)
		}
	}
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
		"walkthrough is omitted",
		"`minor_suggestions`",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt missing %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "Populate `walkthrough`") {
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
	if !strings.Contains(walkthrough, "using the `walkthrough` parameter") {
		t.Fatalf("explicit walkthrough command should request structured walkthrough:\n%s", walkthrough)
	}
}
