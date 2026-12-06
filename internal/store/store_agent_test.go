package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/store"
)

func TestAgentConversationPersistenceAcrossReopenAndRetentionPrune(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}

	if _, err := st.GetAgentConversation(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("GetAgentConversation(missing) = %v, want ErrNotFound", err)
	}

	want := store.AgentConversation{
		SessionID:    "native-sess-1",
		TicketURI:    "at://did:plc:repo/org.tangled.track.ticket/rkey1",
		Provider:     "anthropic",
		Model:        "claude-sonnet-4-5",
		MessagesJSON: `[{"role":"user","content":[{"type":"text","text":"review this"}]}]`,
	}
	if err := st.UpsertAgentConversation(ctx, want); err != nil {
		t.Fatalf("UpsertAgentConversation() error = %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	reopened, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("reopen Open() error = %v", err)
	}
	defer func() { _ = reopened.Close() }()

	got, err := reopened.GetAgentConversation(ctx, want.SessionID)
	if err != nil {
		t.Fatalf("GetAgentConversation() error = %v", err)
	}
	if got.TicketURI != want.TicketURI || got.Provider != want.Provider || got.Model != want.Model || got.MessagesJSON != want.MessagesJSON {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if got.UpdatedAt.IsZero() {
		t.Fatal("UpdatedAt should be populated")
	}

	want.MessagesJSON = `[{"role":"user","content":[{"type":"text","text":"updated"}]}]`
	if err := reopened.UpsertAgentConversation(ctx, want); err != nil {
		t.Fatalf("second UpsertAgentConversation() error = %v", err)
	}
	got, err = reopened.GetAgentConversation(ctx, want.SessionID)
	if err != nil {
		t.Fatalf("second GetAgentConversation() error = %v", err)
	}
	if got.MessagesJSON != want.MessagesJSON {
		t.Fatalf("updated MessagesJSON = %q, want %q", got.MessagesJSON, want.MessagesJSON)
	}

	// Verify retention pruning deletes unreferenced expired records while
	// preserving pending events and their referenced PR sessions/conversations/repos.
	if _, err := reopened.ClaimEvent(ctx, "ev:pending", "new_pr", "at://did:plc:rkeep/org.tangled.track.ticket/keep"); err != nil {
		t.Fatal(err)
	}
	if _, err := reopened.ClaimEvent(ctx, "ev:done", "new_pr", want.TicketURI); err != nil {
		t.Fatal(err)
	}
	if err := reopened.CompleteEventWithSession(ctx, "ev:done", nil); err != nil {
		t.Fatal(err)
	}
	if err := reopened.UpsertPRSession(ctx, store.PRSession{
		TicketURI:  "at://did:plc:rkeep/org.tangled.track.ticket/keep",
		RepoDID:    "did:plc:rkeep",
		TicketRkey: "keep",
		SessionID:  "sess-keep",
	}); err != nil {
		t.Fatal(err)
	}
	if err := reopened.UpsertAgentConversation(ctx, store.AgentConversation{
		SessionID:    "sess-keep",
		TicketURI:    "at://did:plc:rkeep/org.tangled.track.ticket/keep",
		Provider:     "anthropic",
		Model:        "claude-sonnet-4-5",
		MessagesJSON: `[]`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := reopened.UpsertRepo(ctx, store.RepoRecord{RepoDID: "did:plc:rkeep", OwnerDID: "did:plc:o1", Slug: "keep", Name: "keep"}); err != nil {
		t.Fatal(err)
	}
	if err := reopened.UpsertRepo(ctx, store.RepoRecord{RepoDID: "did:plc:rexpire", OwnerDID: "did:plc:o1", Slug: "old", Name: "old"}); err != nil {
		t.Fatal(err)
	}
	if err := reopened.SetTicketBodyCommand(ctx, want.TicketURI, "pause", "bafycmd1"); err != nil {
		t.Fatal(err)
	}

	stats, err := reopened.PruneRetention(ctx, time.Now().UTC().Add(time.Hour))
	if err != nil {
		t.Fatalf("PruneRetention() error = %v", err)
	}
	if stats.Events != 1 || stats.Conversations != 1 || stats.Commands != 1 || stats.Repos != 1 {
		t.Fatalf("unexpected PruneStats: %+v", stats)
	}

	if _, err := reopened.GetAgentConversation(ctx, want.SessionID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expired unreferenced conversation should be pruned, got %v", err)
	}
	if _, err := reopened.GetAgentConversation(ctx, "sess-keep"); err != nil {
		t.Fatalf("conversation referenced by pending PR session should be kept, got %v", err)
	}
	if _, err := reopened.GetRepo(ctx, "did:plc:rkeep"); err != nil {
		t.Fatalf("repo referenced by surviving PR session should be kept, got %v", err)
	}
	if _, err := reopened.GetRepo(ctx, "did:plc:rexpire"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("unreferenced expired repo should be pruned, got %v", err)
	}
}

func TestCompleteEventWithSessionRequiresPendingAndRollsBackSession(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	sess := &store.PRSession{
		TicketURI:  "at://did:plc:r1/org.tangled.track.ticket/t1",
		RepoDID:    "did:plc:r1",
		TicketRkey: "t1",
		SessionID:  "sess-1",
	}

	// Missing event must fail with ErrEventNotPending and NOT commit sess.
	err = st.CompleteEventWithSession(ctx, "ev:missing", sess)
	if !errors.Is(err, store.ErrEventNotPending) {
		t.Fatalf("CompleteEventWithSession(missing) = %v, want ErrEventNotPending", err)
	}
	if _, gerr := st.GetPRSession(ctx, sess.TicketURI); !errors.Is(gerr, store.ErrNotFound) {
		t.Fatalf("session write should have rolled back, got %v", gerr)
	}

	// Claim, complete once, then a second completion must fail with ErrEventNotPending.
	if claimed, err := st.ClaimEvent(ctx, "ev:1", "new_pr", sess.TicketURI); err != nil || !claimed {
		t.Fatalf("ClaimEvent = (%v, %v)", claimed, err)
	}
	if err := st.CompleteEventWithSession(ctx, "ev:1", sess); err != nil {
		t.Fatalf("CompleteEventWithSession(pending) error = %v", err)
	}
	sess2 := *sess
	sess2.SessionID = "sess-overwrite"
	if err := st.CompleteEventWithSession(ctx, "ev:1", &sess2); !errors.Is(err, store.ErrEventNotPending) {
		t.Fatalf("CompleteEventWithSession(completed) = %v, want ErrEventNotPending", err)
	}
	got, err := st.GetPRSession(ctx, sess.TicketURI)
	if err != nil || got.SessionID != "sess-1" {
		t.Fatalf("session was overwritten on rolled-back completion: got=%+v err=%v", got, err)
	}

	// CompleteEventWithPause atomically sets paused and completes the pending event.
	if claimed, err := st.ClaimEvent(ctx, "ev:pause", "mention", sess.TicketURI); err != nil || !claimed {
		t.Fatalf("ClaimEvent(pause) = (%v, %v)", claimed, err)
	}
	if err := st.CompleteEventWithPause(ctx, "ev:pause", sess.TicketURI, sess.RepoDID, sess.TicketRkey, true); err != nil {
		t.Fatalf("CompleteEventWithPause() error = %v", err)
	}
	got, err = st.GetPRSession(ctx, sess.TicketURI)
	if err != nil || !got.Paused {
		t.Fatalf("expected Paused=true after CompleteEventWithPause, got %+v err=%v", got, err)
	}
}

func TestPruneRetentionPreservesPausedPRSessions(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	pausedURI := "at://did:plc:repo/org.tangled.track.ticket/paused"
	activeURI := "at://did:plc:repo/org.tangled.track.ticket/active"
	if err := st.SetPRPaused(ctx, pausedURI, "did:plc:repo", "paused", true); err != nil {
		t.Fatalf("SetPRPaused(paused): %v", err)
	}
	if err := st.UpsertPRSession(ctx, store.PRSession{
		TicketURI:  activeURI,
		RepoDID:    "did:plc:repo",
		TicketRkey: "active",
		Paused:     false,
	}); err != nil {
		t.Fatalf("UpsertPRSession(active): %v", err)
	}

	stats, err := st.PruneRetention(ctx, time.Now().UTC().Add(48*time.Hour))
	if err != nil {
		t.Fatalf("PruneRetention: %v", err)
	}
	if stats.Sessions != 1 {
		t.Fatalf("PruneRetention pruned %d sessions, want 1 (only unpaused)", stats.Sessions)
	}
	got, err := st.GetPRSession(ctx, pausedURI)
	if err != nil || !got.Paused {
		t.Fatalf("expected paused PR session preserved after retention prune, got (%+v, %v)", got, err)
	}
	if _, err := st.GetPRSession(ctx, activeURI); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected unpaused old PR session pruned, got err=%v", err)
	}
}
