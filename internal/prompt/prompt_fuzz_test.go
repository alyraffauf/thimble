package prompt

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/alyraffauf/thimble/internal/repoconfig"
	"github.com/alyraffauf/thimble/internal/scope"
)

func FuzzBuildPrompt(f *testing.F) {
	f.Add("aly.codes/thimble", "rkey1", "Title", "Body text", "0123456789abcdef", "fedcba9876543210", "diff stat", "+added\n-removed", "comment", uint8(0))
	f.Add("o/r", "rk", "🚀", "````\n```\n<details>", "🚀1234567890", "éééééééé", "stat", "diff", "prior", uint8(7))
	f.Add("", "", "", "", "", "", "", "", "", uint8(255))

	triggers := []scope.TriggerKind{scope.TriggerNewPR, scope.TriggerNewPatch, scope.TriggerMention, scope.TriggerNone}
	cmds := []scope.MentionCommand{scope.CommandNone, scope.CommandReview, scope.CommandWalkthrough}

	f.Fuzz(func(t *testing.T, repo, rkey, title, body, headOID, prevOID, diffStat, diffPatch, commentBody string, flags uint8) {
		in := ReviewInput{
			Trigger:              triggers[int(flags&0x03)],
			MentionCommand:       cmds[int((flags>>2)&0x03)%len(cmds)],
			ResumedSession:       (flags & 0x10) != 0,
			SkipWalkthrough:      (flags & 0x20) != 0,
			DiffTruncated:        (flags & 0x40) != 0,
			InterdiffUnavailable: (flags & 0x80) != 0,
			RepoTarget:           repo,
			RepoDID:              "did:plc:repo",
			TicketRkey:           rkey,
			TicketURI:            "at://did:plc:repo/org.tangled.track.ticket/" + rkey,
			Title:                title,
			Body:                 body,
			HeadOID:              headOID,
			PreviousHeadOID:      prevOID,
			DiffStat:             diffStat,
			DiffPatch:            diffPatch,
			InterdiffStat:        diffStat,
			RepoInstructions: []repoconfig.InstructionDoc{
				{Path: "AGENTS.md", Content: body, Truncated: (flags & 0x40) != 0},
			},
			LinkedIssues: []LinkedIssueContext{
				{Repo: repo, Rkey: rkey, URL: "https://tangled.org/o/r/issues/1", Title: title, Body: body},
			},
			FailingCI: []FailingWorkflowContext{
				{PipelineID: "p1", WorkflowName: "ci", Status: "failed", URL: "https://tangled.org/o/r/pipelines/1", LogTail: diffPatch},
			},
			PriorComments: []Comment{
				{EditorDID: "did:plc:u", Body: commentBody, CreatedAt: "2026-01-01T00:00:00Z"},
			},
		}

		out := Build(in)
		if out != Build(in) {
			t.Fatalf("Build is not deterministic")
		}
		if !strings.Contains(out, "Pull request metadata:\n") {
			t.Fatalf("Build output missing metadata header")
		}

		allValidUTF8 := utf8.ValidString(repo) && utf8.ValidString(rkey) && utf8.ValidString(title) &&
			utf8.ValidString(body) && utf8.ValidString(headOID) && utf8.ValidString(prevOID) &&
			utf8.ValidString(diffStat) && utf8.ValidString(diffPatch) && utf8.ValidString(commentBody)
		if allValidUTF8 && !utf8.ValidString(out) {
			t.Fatalf("Build broke UTF-8 validity for valid UTF-8 inputs (head=%q prev=%q)", headOID, prevOID)
		}
	})
}
