package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/alyraffauf/thimble/internal/reviewformat"
	"github.com/alyraffauf/thimble/internal/tangledclient"
)

type recordingSubmitWriter struct {
	calls []tangledclient.CommentOptions
	fn    func(call int, opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error)
}

func (w *recordingSubmitWriter) CommentOnPullRequest(_ context.Context, _, _, _ string, opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error) {
	idx := len(w.calls)
	w.calls = append(w.calls, opts)
	return w.fn(idx, opts)
}

func TestCommentFallbackPreservesReplyAndAvoidsRkeyCollision(t *testing.T) {
	const (
		replyURI        = "at://did:plc:repo/org.tangled.feed.comment/3lf4mention01"
		replyCID        = "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku"
		placeholderRkey = "3lf4ph0001"
	)

	writer := &recordingSubmitWriter{
		fn: func(call int, opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error) {
			if call == 0 {
				return nil, fmt.Errorf("deleted placeholder: %w", tangledclient.ErrSummaryUpdateUnavailable)
			}
			return &tangledclient.CreatedRecordResult{
				URI:  "at://did:plc:repo/org.tangled.feed.comment/3lf4fresh01",
				CID:  replyCID,
				Rkey: "3lf4fresh01",
			}, nil
		},
	}

	sub := &submissionState{createRkey: placeholderRkey}
	tb := newTangledSubmitToolbox(writer, SessionContext{
		Meta:              reviewformat.Meta{ModelID: "claude-test"},
		AllowedRepoDID:    "did:plc:repo",
		AllowedRepos:      []string{"alice/demo", "did:plc:repo"},
		AllowedRkey:       "pr1",
		TicketURI:         "at://did:plc:repo/org.tangled.track.ticket/pr1",
		TicketCID:         replyCID,
		ReviewMode:        ReviewModeRaw,
		ReplyToURI:        replyURI,
		ReplyToCID:        replyCID,
		UpdateSummaryRkey: placeholderRkey,
	}, sub, nil)

	raw, err := json.Marshal(map[string]any{
		"repo": "alice/demo",
		"rkey": "pr1",
		"body": "Review content.",
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := tb.commentOnPullRequest(context.Background(), raw); err != nil {
		t.Fatalf("commentOnPullRequest: %v", err)
	}
	if len(writer.calls) != 2 {
		t.Fatalf("expected 2 write calls (update + fallback create), got %d", len(writer.calls))
	}

	// Primary putRecord call omits ReplyTo so writes.go accepts UpdateRkey
	// (loadExistingCommentForUpdate preserves replyTo on the knot).
	if writer.calls[0].UpdateRkey != placeholderRkey || writer.calls[0].ReplyToURI != "" || writer.calls[0].CreateRkey != "" {
		t.Fatalf("call 0 opts = %+v, want UpdateRkey=%q with empty ReplyTo/CreateRkey", writer.calls[0], placeholderRkey)
	}
	// Fallback createRecord restores ReplyTo and clears CreateRkey when it
	// matches the unavailable UpdateRkey to avoid colliding with an existing record.
	if writer.calls[1].UpdateRkey != "" || writer.calls[1].ReplyToURI != replyURI || writer.calls[1].ReplyToCID != replyCID {
		t.Fatalf("call 1 opts = %+v, want threaded fallback reply", writer.calls[1])
	}
	if writer.calls[1].CreateRkey != "" {
		t.Fatalf("call 1 CreateRkey = %q, want empty when matching UpdateRkey", writer.calls[1].CreateRkey)
	}
}
