package store_test

import (
	"context"
	"errors"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alyraffauf/thimble/internal/store"
	"pgregory.net/rapid"
)

type cursorModel struct {
	seq       uint64
	witnessed int64
}

type repoModel struct {
	repoDID    string
	ownerDID   string
	slug       string
	name       string
	knotHost   string
	visibility string
}

type storeStateMachine struct {
	ctx context.Context
	sut *store.Store

	// Independent reference models.
	cursors  map[string]cursorModel
	events   map[string]string // event_key -> status
	sessions map[string]store.PRSession
	repos    map[string]repoModel

	streamKeys []string
	eventKeys  []string
	ticketURIs []string
	repoDIDs   []string
	ownerDIDs  []string
	slugs      []string
}

func (m *storeStateMachine) init(t *rapid.T) {
	m.ctx = context.Background()
	st, err := store.Open(m.ctx, ":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	m.sut = st
	m.cursors = make(map[string]cursorModel)
	m.events = make(map[string]string)
	m.sessions = make(map[string]store.PRSession)
	m.repos = make(map[string]repoModel)

	m.streamKeys = []string{"jetstream-v2-time", "jetstream-v2-seq:a", "jetstream-v2-seq:b"}
	m.eventKeys = []string{"ev:1", "ev:2", "ev:3", "ev:4", "ev:5"}
	m.ticketURIs = []string{"at://did:plc:r1/org.tangled.track.ticket/1", "at://did:plc:r1/org.tangled.track.ticket/2", "at://did:plc:r2/org.tangled.track.ticket/3"}
	m.repoDIDs = []string{"did:plc:r1", "did:plc:r2", "did:plc:r3"}
	m.ownerDIDs = []string{"did:plc:o1", "did:plc:o2"}
	m.slugs = []string{"Thimble", "thimble", "Widget", "alpha"}
}

func (m *storeStateMachine) SaveCursor(t *rapid.T) {
	key := rapid.SampledFrom(m.streamKeys).Draw(t, "streamKey")
	seq := rapid.Uint64Range(0, math.MaxInt64).Draw(t, "seq")
	witnessed := rapid.Int64Range(0, math.MaxInt64).Draw(t, "witnessed")

	if err := m.sut.SaveCursor(m.ctx, key, seq, witnessed); err != nil {
		t.Fatalf("SaveCursor: %v", err)
	}
	prev, exists := m.cursors[key]
	if !exists {
		m.cursors[key] = cursorModel{seq: seq, witnessed: witnessed}
		return
	}
	if seq > prev.seq {
		prev.seq = seq
	}
	if witnessed > prev.witnessed {
		prev.witnessed = witnessed
	}
	m.cursors[key] = prev
}

func (m *storeStateMachine) ClaimEvent(t *rapid.T) {
	key := rapid.SampledFrom(m.eventKeys).Draw(t, "eventKey")
	ticket := rapid.SampledFrom(m.ticketURIs).Draw(t, "ticketURI")
	evType := rapid.SampledFrom([]string{"new_pr", "new_patch", "mention"}).Draw(t, "eventType")

	claimed, err := m.sut.ClaimEvent(m.ctx, key, evType, ticket)
	if err != nil {
		t.Fatalf("ClaimEvent: %v", err)
	}
	status, exists := m.events[key]
	wantClaimed := !exists || status == store.EventStatusFailed
	if claimed != wantClaimed {
		t.Fatalf("ClaimEvent(%q) with model status=%q: got claimed=%v, want %v", key, status, claimed, wantClaimed)
	}
	if wantClaimed {
		m.events[key] = store.EventStatusPending
	}
}

func (m *storeStateMachine) CompleteEventWithSession(t *rapid.T) {
	key := rapid.SampledFrom(m.eventKeys).Draw(t, "eventKey")
	withSess := rapid.Bool().Draw(t, "withSess")
	var sess *store.PRSession
	if withSess {
		uri := rapid.SampledFrom(m.ticketURIs).Draw(t, "ticketURI")
		s := store.PRSession{
			TicketURI:           uri,
			RepoDID:             rapid.SampledFrom(m.repoDIDs).Draw(t, "repoDID"),
			TicketRkey:          rapid.StringMatching(`[a-z0-9]{4,10}`).Draw(t, "rkey"),
			SessionID:           rapid.StringMatching(`sess-[a-z0-9]{1,8}`).Draw(t, "sessID"),
			WorkspacePath:       "/tmp/ws/" + rapid.StringMatching(`[a-z]{1,6}`).Draw(t, "ws"),
			RunnerKey:           rapid.SampledFrom([]string{"native:codex:gpt-6.2-sol", "native:anthropic:claude-sonnet-4-5"}).Draw(t, "cmd"),
			LastReviewedHeadOID: rapid.StringMatching(`[0-9a-f]{7,12}`).Draw(t, "head"),
		}
		sess = &s
	}

	err := m.sut.CompleteEventWithSession(m.ctx, key, sess)
	status, exists := m.events[key]
	if !exists || status != store.EventStatusPending {
		if !errors.Is(err, store.ErrEventNotPending) {
			t.Fatalf("CompleteEventWithSession(%q) with status=%q: got %v, want ErrEventNotPending", key, status, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("CompleteEventWithSession(%q) unexpected error: %v", key, err)
	}
	m.events[key] = store.EventStatusCompleted
	if sess != nil {
		s := *sess
		if prev, ok := m.sessions[s.TicketURI]; ok {
			s.RepoDID = prev.RepoDID
			s.TicketRkey = prev.TicketRkey
		}
		m.sessions[s.TicketURI] = s
	}
}

func (m *storeStateMachine) FailEvent(t *rapid.T) {
	key := rapid.SampledFrom(m.eventKeys).Draw(t, "eventKey")
	msg := rapid.StringN(0, 32, -1).Draw(t, "errMsg")
	var cause error
	if msg != "" {
		cause = errors.New(msg)
	}
	err := m.sut.FailEvent(m.ctx, key, cause)
	status, exists := m.events[key]
	if !exists || status != store.EventStatusPending {
		if !errors.Is(err, store.ErrEventNotPending) {
			t.Fatalf("FailEvent(%q) with status=%q: got %v, want ErrEventNotPending", key, status, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("FailEvent(%q) unexpected error: %v", key, err)
	}
	m.events[key] = store.EventStatusFailed
}

func (m *storeStateMachine) RequeuePending(t *rapid.T) {
	requeued, err := m.sut.RequeuePendingEvents(m.ctx)
	if err != nil {
		t.Fatalf("RequeuePendingEvents: %v", err)
	}
	var want int64
	for k, status := range m.events {
		if status == store.EventStatusPending {
			m.events[k] = store.EventStatusFailed
			want++
		}
	}
	if requeued != want {
		t.Fatalf("RequeuePendingEvents = %d, want %d", requeued, want)
	}
}

func (m *storeStateMachine) UpsertPRSession(t *rapid.T) {
	uri := rapid.SampledFrom(m.ticketURIs).Draw(t, "ticketURI")
	sess := store.PRSession{
		TicketURI:           uri,
		RepoDID:             rapid.SampledFrom(m.repoDIDs).Draw(t, "repoDID"),
		TicketRkey:          rapid.StringMatching(`[a-z0-9]{4,10}`).Draw(t, "rkey"),
		SessionID:           rapid.StringMatching(`sess-[a-z0-9]{1,8}`).Draw(t, "sessID"),
		WorkspacePath:       "/tmp/ws/" + rapid.StringMatching(`[a-z]{1,6}`).Draw(t, "ws"),
		RunnerKey:           rapid.SampledFrom([]string{"native:codex:gpt-6.2-sol", "native:anthropic:claude-sonnet-4-5"}).Draw(t, "cmd"),
		LastReviewedHeadOID: rapid.StringMatching(`[0-9a-f]{7,12}`).Draw(t, "head"),
	}
	if err := m.sut.UpsertPRSession(m.ctx, sess); err != nil {
		t.Fatalf("UpsertPRSession: %v", err)
	}
	if prev, exists := m.sessions[uri]; exists {
		sess.RepoDID = prev.RepoDID
		sess.TicketRkey = prev.TicketRkey
	}
	m.sessions[uri] = sess
}

func (m *storeStateMachine) UpsertRepo(t *rapid.T) {
	repoDID := rapid.SampledFrom(m.repoDIDs).Draw(t, "repoDID")
	ownerDID := rapid.SampledFrom(m.ownerDIDs).Draw(t, "ownerDID")
	name := rapid.SampledFrom(m.slugs).Draw(t, "name")
	slug := rapid.SampledFrom([]string{"", name, " " + name + " "}).Draw(t, "slug")
	knotHost := rapid.SampledFrom([]string{"", "knot1.tangled.sh", "knot2.tangled.sh"}).Draw(t, "knotHost")
	vis := rapid.SampledFrom([]string{"", "public", "private"}).Draw(t, "visibility")

	if err := m.sut.UpsertRepo(m.ctx, store.RepoRecord{
		RepoDID:    repoDID,
		OwnerDID:   ownerDID,
		Slug:       slug,
		Name:       name,
		KnotHost:   knotHost,
		Visibility: vis,
	}); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}

	normSlug := strings.ToLower(strings.TrimSpace(slug))
	if normSlug == "" {
		normSlug = strings.ToLower(strings.TrimSpace(name))
	}
	normVis := vis
	if normVis == "" {
		normVis = "public"
	}
	prev, exists := m.repos[repoDID]
	effKnot := knotHost
	if effKnot == "" && exists {
		effKnot = prev.knotHost
	}
	m.repos[repoDID] = repoModel{
		repoDID:    repoDID,
		ownerDID:   ownerDID,
		slug:       normSlug,
		name:       name,
		knotHost:   effKnot,
		visibility: normVis,
	}
}

func (m *storeStateMachine) Check(t *rapid.T) {
	for _, key := range m.streamKeys {
		got, err := m.sut.GetCursor(m.ctx, key)
		want, exists := m.cursors[key]
		if !exists {
			if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("GetCursor(%q) = (%+v, %v), want ErrNotFound", key, got, err)
			}
			continue
		}
		if err != nil || got.Seq != want.seq || got.WitnessedAtUS != want.witnessed {
			t.Fatalf("GetCursor(%q) = (%+v, %v), want %+v", key, got, err, want)
		}
	}

	for _, uri := range m.ticketURIs {
		got, err := m.sut.GetPRSession(m.ctx, uri)
		want, exists := m.sessions[uri]
		if !exists {
			if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("GetPRSession(%q) = (%+v, %v), want ErrNotFound", uri, got, err)
			}
			continue
		}
		if err != nil ||
			got.RepoDID != want.RepoDID ||
			got.TicketRkey != want.TicketRkey ||
			got.SessionID != want.SessionID ||
			got.WorkspacePath != want.WorkspacePath ||
			got.RunnerKey != want.RunnerKey ||
			got.LastReviewedHeadOID != want.LastReviewedHeadOID {
			t.Fatalf("GetPRSession(%q) = (%+v, %v), want %+v", uri, got, err, want)
		}
	}

	for _, repoDID := range m.repoDIDs {
		got, err := m.sut.GetRepo(m.ctx, repoDID)
		want, exists := m.repos[repoDID]
		if !exists {
			if !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("GetRepo(%q) = (%+v, %v), want ErrNotFound", repoDID, got, err)
			}
			continue
		}
		if err != nil ||
			got.OwnerDID != want.ownerDID ||
			got.Slug != want.slug ||
			got.Name != want.name ||
			got.KnotHost != want.knotHost ||
			got.Visibility != want.visibility {
			t.Fatalf("GetRepo(%q) = (%+v, %v), want %+v", repoDID, got, err, want)
		}
	}
}

func TestStoreStateMachine(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		var sm storeStateMachine
		sm.init(rt)
		defer func() { _ = sm.sut.Close() }()
		rt.Repeat(rapid.StateMachineActions(&sm))
	})
}

func TestStoreDiskPersistenceRequeueAndCursorBounds(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "thimble.db")

	st, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.SaveCursor(ctx, "s", math.MaxInt64+1, 1); err == nil {
		t.Fatal("expected SaveCursor to reject seq > math.MaxInt64")
	}
	if err := st.SaveCursor(ctx, "s", 42, 100); err != nil {
		t.Fatalf("SaveCursor: %v", err)
	}
	if claimed, err := st.ClaimEvent(ctx, "ev:stale", "new_pr", "at://r/t/1"); err != nil || !claimed {
		t.Fatalf("ClaimEvent = (%v, %v)", claimed, err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := store.Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("re-Open: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	cur, err := reopened.GetCursor(ctx, "s")
	if err != nil || cur.Seq != 42 || cur.WitnessedAtUS != 100 {
		t.Fatalf("reopened cursor = (%+v, %v)", cur, err)
	}
	if n, err := reopened.RequeuePendingEvents(ctx); err != nil || n != 1 {
		t.Fatalf("RequeuePendingEvents = (%d, %v), want (1, nil)", n, err)
	}
	if claimed, err := reopened.ClaimEvent(ctx, "ev:stale", "new_pr", "at://r/t/1"); err != nil || !claimed {
		t.Fatalf("re-claim after restart = (%v, %v), want (true, nil)", claimed, err)
	}
}
