package prompt_test

import (
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/prompt"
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
		"Fix race in cursor save",
		"@@ -1,1 +1,1 @@",
	} {
		if !strings.Contains(initial, want) {
			t.Fatalf("initial prompt missing %q:\n%s", want, initial)
		}
	}

	mention := prompt.Build(prompt.ReviewInput{
		Trigger:        scope.TriggerMention,
		RepoTarget:     "alice.example.com/thimble",
		RepoDID:        "did:plc:repo1",
		TicketRkey:     "3lf4abc",
		TicketURI:      "at://did:plc:repo1/org.tangled.track.ticket/3lf4abc",
		TriggerActor:   "alice.example.com",
		TriggerComment: "@thimble.example.com is this safe under concurrent workers?",
		PriorComments: []tangledclient.CommentInfo{
			{EditorDID: "did:plc:bob", Body: "Initial note", CreatedAt: "2026-12-04T20:00:00Z"},
		},
		ResumedSession: false,
	})
	for _, want := range []string{
		"@mention by alice.example.com",
		"is this safe under concurrent workers?",
		"Recent PR discussion",
		"Initial note",
	} {
		if !strings.Contains(mention, want) {
			t.Fatalf("mention prompt missing %q:\n%s", want, mention)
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
