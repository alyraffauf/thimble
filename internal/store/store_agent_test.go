package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/alyraffauf/thimble/internal/store"
)

func TestAgentConversationPersistenceAcrossReopen(t *testing.T) {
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

	// Reopen from disk to verify persistence across restarts.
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

	// Update in place and verify overwrite.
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

	if err := reopened.DeleteAgentConversation(ctx, want.SessionID); err != nil {
		t.Fatalf("DeleteAgentConversation() error = %v", err)
	}
	if _, err := reopened.GetAgentConversation(ctx, want.SessionID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("after delete: GetAgentConversation() = %v, want ErrNotFound", err)
	}
}
