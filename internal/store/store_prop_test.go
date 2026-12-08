package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"
)

type modelEvent struct {
	EventType string
	TicketURI string
	Status    string
	Error     string
	CreatedAt time.Time
	UpdatedAt time.Time
}

type modelBodyCommand struct {
	CommandSig string
	LastCID    string
	UpdatedAt  time.Time
}

// storeModel is an independent in-memory reference model for Store.
// It intentionally implements all state transitions directly in Go without
// sharing production helpers.
type storeModel struct {
	cursors       map[string]Cursor
	events        map[string]modelEvent
	sessions      map[string]PRSession
	conversations map[string]AgentConversation
	commands      map[string]modelBodyCommand
	repos         map[string]RepoRecord
}

func newStoreModel() *storeModel {
	return &storeModel{
		cursors:       make(map[string]Cursor),
		events:        make(map[string]modelEvent),
		sessions:      make(map[string]PRSession),
		conversations: make(map[string]AgentConversation),
		commands:      make(map[string]modelBodyCommand),
		repos:         make(map[string]RepoRecord),
	}
}

func (m *storeModel) saveCursor(streamKey string, seq uint64, witnessedAtUS int64, now time.Time) bool {
	if seq > math.MaxInt64 {
		return false
	}
	cur, ok := m.cursors[streamKey]
	if !ok {
		m.cursors[streamKey] = Cursor{
			StreamKey:     streamKey,
			Seq:           seq,
			WitnessedAtUS: witnessedAtUS,
			UpdatedAt:     now,
		}
		return true
	}
	if seq > cur.Seq {
		cur.Seq = seq
	}
	if witnessedAtUS > cur.WitnessedAtUS {
		cur.WitnessedAtUS = witnessedAtUS
	}
	cur.UpdatedAt = now
	m.cursors[streamKey] = cur
	return true
}

func (m *storeModel) claimEvent(eventKey, eventType, ticketURI string, now time.Time) bool {
	ev, ok := m.events[eventKey]
	if !ok {
		m.events[eventKey] = modelEvent{
			EventType: eventType,
			TicketURI: ticketURI,
			Status:    EventStatusPending,
			Error:     "",
			CreatedAt: now,
			UpdatedAt: now,
		}
		return true
	}
	if ev.Status == EventStatusFailed {
		ev.Status = EventStatusPending
		ev.Error = ""
		ev.UpdatedAt = now
		m.events[eventKey] = ev
		return true
	}
	return false
}

func (m *storeModel) failEvent(eventKey string, cause error, now time.Time) bool {
	ev, ok := m.events[eventKey]
	if !ok || ev.Status != EventStatusPending {
		return false
	}
	msg := ""
	if cause != nil {
		msg = cause.Error()
	}
	ev.Status = EventStatusFailed
	ev.Error = msg
	ev.UpdatedAt = now
	m.events[eventKey] = ev
	return true
}

func (m *storeModel) requeuePending(now time.Time) int64 {
	var count int64
	for k, ev := range m.events {
		if ev.Status != EventStatusPending {
			continue
		}
		ev.Status = EventStatusFailed
		ev.Error = "interrupted by daemon restart"
		ev.UpdatedAt = now
		m.events[k] = ev
		count++
	}
	return count
}

func (m *storeModel) upsertPRSession(sess PRSession, now time.Time) {
	summaryRkey := strings.TrimSpace(sess.SummaryCommentRkey)
	summaryURI := strings.TrimSpace(sess.SummaryCommentURI)
	if summaryRkey == "" {
		summaryURI = ""
	}
	cur, ok := m.sessions[sess.TicketURI]
	if !ok {
		m.sessions[sess.TicketURI] = PRSession{
			TicketURI:           sess.TicketURI,
			RepoDID:             sess.RepoDID,
			TicketRkey:          sess.TicketRkey,
			SessionID:           sess.SessionID,
			WorkspacePath:       sess.WorkspacePath,
			RunnerKey:           sess.RunnerKey,
			LastReviewedHeadOID: sess.LastReviewedHeadOID,
			SummaryCommentRkey:  summaryRkey,
			SummaryCommentURI:   summaryURI,
			Paused:              false,
			UpdatedAt:           now,
		}
		return
	}
	cur.SessionID = sess.SessionID
	cur.WorkspacePath = sess.WorkspacePath
	cur.RunnerKey = sess.RunnerKey
	cur.LastReviewedHeadOID = sess.LastReviewedHeadOID
	if summaryRkey != "" {
		cur.SummaryCommentRkey = summaryRkey
		cur.SummaryCommentURI = summaryURI
	}
	cur.UpdatedAt = now
	m.sessions[sess.TicketURI] = cur
}

func (m *storeModel) setPRPaused(ticketURI, repoDID, ticketRkey string, paused bool, now time.Time) {
	cur, ok := m.sessions[ticketURI]
	if !ok {
		m.sessions[ticketURI] = PRSession{
			TicketURI:  ticketURI,
			RepoDID:    repoDID,
			TicketRkey: ticketRkey,
			Paused:     paused,
			UpdatedAt:  now,
		}
		return
	}
	cur.Paused = paused
	cur.UpdatedAt = now
	m.sessions[ticketURI] = cur
}

// completeOutcome is the model's expected result of completing an event.
type completeOutcome int

const (
	completeOK completeOutcome = iota
	completeNotPending
	completeTicketMismatch
)

func (o completeOutcome) wantErr() error {
	switch o {
	case completeOK:
		return nil
	case completeNotPending:
		return ErrEventNotPending
	case completeTicketMismatch:
		return ErrEventTicketMismatch
	}
	return nil
}

func (m *storeModel) completeEventWithSession(eventKey string, sess *PRSession, now time.Time) completeOutcome {
	ev, ok := m.events[eventKey]
	if !ok || ev.Status != EventStatusPending {
		return completeNotPending
	}
	if sess != nil && sess.TicketURI != ev.TicketURI {
		return completeTicketMismatch
	}
	if sess != nil {
		m.upsertPRSession(*sess, now)
	}
	ev.Status = EventStatusCompleted
	ev.Error = ""
	ev.UpdatedAt = now
	m.events[eventKey] = ev
	return completeOK
}

func (m *storeModel) completeEventWithPause(eventKey, ticketURI, repoDID, ticketRkey string, paused bool, now time.Time) completeOutcome {
	ev, ok := m.events[eventKey]
	if !ok || ev.Status != EventStatusPending {
		return completeNotPending
	}
	if ev.TicketURI != ticketURI {
		return completeTicketMismatch
	}
	m.setPRPaused(ticketURI, repoDID, ticketRkey, paused, now)
	ev.Status = EventStatusCompleted
	ev.Error = ""
	ev.UpdatedAt = now
	m.events[eventKey] = ev
	return completeOK
}

func (m *storeModel) setTicketBodyCommand(ticketURI, commandSig, cid string, now time.Time) {
	m.commands[ticketURI] = modelBodyCommand{
		CommandSig: commandSig,
		LastCID:    cid,
		UpdatedAt:  now,
	}
}

func (m *storeModel) upsertRepo(repo RepoRecord, now time.Time) {
	slug := strings.ToLower(strings.TrimSpace(repo.Slug))
	if slug == "" {
		slug = strings.ToLower(strings.TrimSpace(repo.Name))
	}
	vis := repo.Visibility
	if vis == "" {
		vis = "public"
	}
	cur, ok := m.repos[repo.RepoDID]
	if !ok {
		m.repos[repo.RepoDID] = RepoRecord{
			RepoDID:    repo.RepoDID,
			OwnerDID:   repo.OwnerDID,
			Slug:       slug,
			Name:       repo.Name,
			KnotHost:   repo.KnotHost,
			Visibility: vis,
			UpdatedAt:  now,
		}
		return
	}
	cur.OwnerDID = repo.OwnerDID
	cur.Slug = slug
	cur.Name = repo.Name
	if repo.KnotHost != "" {
		cur.KnotHost = repo.KnotHost
	}
	cur.Visibility = vis
	cur.UpdatedAt = now
	m.repos[repo.RepoDID] = cur
}

func (m *storeModel) upsertConversation(conv AgentConversation, now time.Time) {
	conv.UpdatedAt = now
	m.conversations[conv.SessionID] = conv
}

func (m *storeModel) pruneRetention(cutoff time.Time) PruneStats {
	cutoff = cutoff.UTC()
	var stats PruneStats

	for k, ev := range m.events {
		if ev.Status != EventStatusPending && ev.UpdatedAt.Before(cutoff) {
			delete(m.events, k)
			stats.Events++
		}
	}

	pendingTickets := make(map[string]bool)
	for _, ev := range m.events {
		if ev.Status == EventStatusPending {
			pendingTickets[ev.TicketURI] = true
		}
	}

	for ticketURI, sess := range m.sessions {
		if !sess.Paused && sess.UpdatedAt.Before(cutoff) && !pendingTickets[ticketURI] {
			delete(m.sessions, ticketURI)
			stats.Sessions++
		}
	}

	survivingSessionIDs := make(map[string]bool)
	survivingTickets := make(map[string]bool)
	survivingRepos := make(map[string]bool)
	for _, sess := range m.sessions {
		survivingTickets[sess.TicketURI] = true
		survivingRepos[sess.RepoDID] = true
		if sess.SessionID != "" {
			survivingSessionIDs[sess.SessionID] = true
		}
	}

	for sessID, conv := range m.conversations {
		if conv.UpdatedAt.Before(cutoff) && !survivingSessionIDs[sessID] {
			delete(m.conversations, sessID)
			stats.Conversations++
		}
	}

	for ticketURI, cmd := range m.commands {
		if cmd.UpdatedAt.Before(cutoff) && !survivingTickets[ticketURI] {
			delete(m.commands, ticketURI)
			stats.Commands++
		}
	}

	for repoDID, repo := range m.repos {
		if repo.UpdatedAt.Before(cutoff) && !survivingRepos[repoDID] {
			delete(m.repos, repoDID)
			stats.Repos++
		}
	}

	return stats
}

type storeSwarmProfile int

const (
	swarmStoreMixed storeSwarmProfile = iota
	swarmStoreEventsAndAtomicity
	swarmStoreRetentionHeavy
	swarmStoreReopenHeavy
)

type storeMachine struct {
	testingT *testing.T
	dbPath   string
	store    *Store
	model    *storeModel
	clock    time.Time
	profile  storeSwarmProfile

	streams  []string
	events   []string
	tickets  []string
	sessions []string
	repos    []string

	steps       int
	reopenCount int
}

func (sm *storeMachine) init(t *testing.T, rt *rapid.T) {
	t.Helper()
	sm.testingT = t
	sm.profile = rapid.SampledFrom([]storeSwarmProfile{
		swarmStoreMixed,
		swarmStoreEventsAndAtomicity,
		swarmStoreRetentionHeavy,
		swarmStoreReopenHeavy,
	}).Draw(rt, "swarmProfile")

	sm.clock = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	sm.model = newStoreModel()

	nStreams := rapid.IntRange(1, 3).Draw(rt, "nStreams")
	nEvents := rapid.IntRange(2, 5).Draw(rt, "nEvents")
	nTickets := rapid.IntRange(2, 5).Draw(rt, "nTickets")
	nSessions := rapid.IntRange(2, 5).Draw(rt, "nSessions")
	nRepos := rapid.IntRange(2, 4).Draw(rt, "nRepos")

	sm.streams = make([]string, nStreams)
	for i := range nStreams {
		sm.streams[i] = "stream-" + string(rune('a'+i))
	}
	sm.events = make([]string, nEvents)
	for i := range nEvents {
		sm.events[i] = "evt-" + string(rune('a'+i))
	}
	sm.tickets = make([]string, nTickets)
	for i := range nTickets {
		sm.tickets[i] = "at://did:plc:repo/sh.tangled.repo.pull/" + string(rune('a'+i))
	}
	sm.sessions = make([]string, nSessions)
	for i := range nSessions {
		if i == 0 {
			sm.sessions[i] = "" // exercise empty session_id edge case in retention join
		} else {
			sm.sessions[i] = "sess-" + string(rune('0'+i))
		}
	}
	sm.repos = make([]string, nRepos)
	for i := range nRepos {
		sm.repos[i] = "did:plc:repo" + string(rune('0'+i))
	}

	if sm.profile == swarmStoreReopenHeavy {
		dir := filepath.Join(t.TempDir(), "nested-store-dir")
		sm.dbPath = filepath.Join(dir, "thimble.db")
		sm.openStore(rt, true)
	} else {
		sm.dbPath = ":memory:"
		sm.openStore(rt, false)
	}
}

func (sm *storeMachine) openStore(t *rapid.T, verifyPerms bool) {
	ctx := context.Background()
	s, err := Open(ctx, sm.dbPath)
	if err != nil {
		t.Fatalf("Open(%q): %v", sm.dbPath, err)
	}
	s.now = func() time.Time { return sm.clock }
	sm.store = s

	if verifyPerms {
		info, err := os.Stat(filepath.Dir(sm.dbPath))
		if err != nil {
			t.Fatalf("stat store dir: %v", err)
		}
		if got := info.Mode().Perm(); got != 0o700 {
			t.Fatalf("store dir perm = %04o, want 0700", got)
		}
	}
}

func (sm *storeMachine) cleanup() {
	if sm.store != nil {
		_ = sm.store.Close()
		sm.store = nil
	}
}

// tick advances the clock by whole seconds or by sub-millisecond steps, so
// retention pruning is exercised at nanosecond precision.
func (sm *storeMachine) tick(t *rapid.T) {
	switch rapid.IntRange(0, 2).Draw(t, "advanceOnOp") {
	case 1:
		delta := rapid.Int64Range(1, 300).Draw(t, "tickSeconds")
		sm.clock = sm.clock.Add(time.Duration(delta) * time.Second)
	case 2:
		delta := rapid.Int64Range(1, int64(time.Millisecond)-1).Draw(t, "tickNanos")
		sm.clock = sm.clock.Add(time.Duration(delta))
	}
}

// ticketForEvent usually returns the ticket an existing event was claimed
// for (so completions succeed), and otherwise any ticket (to exercise
// mismatches).
func (sm *storeMachine) ticketForEvent(t *rapid.T, eventKey string) string {
	if ev, ok := sm.model.events[eventKey]; ok && rapid.IntRange(0, 3).Draw(t, "mismatchTicket") != 0 {
		return ev.TicketURI
	}
	return rapid.SampledFrom(sm.tickets).Draw(t, "ticketURI")
}

func (sm *storeMachine) drawPRSession(t *rapid.T, ticketURI string) PRSession {
	rkeyChoices := []string{"", "   ", "rkey-1", " rkey-2 "}
	uriChoices := []string{"", "  ", "at://did:plc:bot/org.tangled.feed.comment/1", " at://did:plc:bot/org.tangled.feed.comment/2 "}
	return PRSession{
		TicketURI:           ticketURI,
		RepoDID:             rapid.SampledFrom(sm.repos).Draw(t, "repoDID"),
		TicketRkey:          rapid.SampledFrom([]string{"rk1", "rk2", "rk3"}).Draw(t, "ticketRkey"),
		SessionID:           rapid.SampledFrom(sm.sessions).Draw(t, "sessionID"),
		WorkspacePath:       rapid.SampledFrom([]string{"", "/tmp/ws-1", "/tmp/ws-2"}).Draw(t, "workspacePath"),
		RunnerKey:           rapid.SampledFrom([]string{"native", "codex", "claude"}).Draw(t, "runnerKey"),
		LastReviewedHeadOID: rapid.SampledFrom([]string{"", "oid-1", "oid-2", "oid-3"}).Draw(t, "headOID"),
		SummaryCommentRkey:  rapid.SampledFrom(rkeyChoices).Draw(t, "summaryRkey"),
		SummaryCommentURI:   rapid.SampledFrom(uriChoices).Draw(t, "summaryURI"),
		// Deliberately set Paused to true/false in input to assert UpsertPRSession never mutates Paused.
		Paused: rapid.Bool().Draw(t, "ignoredPausedInput"),
	}
}

func (sm *storeMachine) ClaimEvent(t *rapid.T) {
	sm.tick(t)
	eventKey := rapid.SampledFrom(sm.events).Draw(t, "eventKey")
	eventType := rapid.SampledFrom([]string{"pull.create", "pull.update", "comment.create"}).Draw(t, "eventType")
	ticketURI := rapid.SampledFrom(sm.tickets).Draw(t, "ticketURI")

	got, err := sm.store.ClaimEvent(context.Background(), eventKey, eventType, ticketURI)
	if err != nil {
		t.Fatalf("ClaimEvent(%q): unexpected error: %v", eventKey, err)
	}
	want := sm.model.claimEvent(eventKey, eventType, ticketURI, sm.clock)
	if got != want {
		t.Fatalf("ClaimEvent(%q) = %v, want %v", eventKey, got, want)
	}
}

func (sm *storeMachine) FailEvent(t *rapid.T) {
	sm.tick(t)
	eventKey := rapid.SampledFrom(sm.events).Draw(t, "eventKey")
	var cause error
	if rapid.Bool().Draw(t, "hasCause") {
		cause = errors.New(rapid.SampledFrom([]string{"boom", "timeout", "transient"}).Draw(t, "causeMsg"))
	}

	err := sm.store.FailEvent(context.Background(), eventKey, cause)
	wantOK := sm.model.failEvent(eventKey, cause, sm.clock)
	if wantOK {
		if err != nil {
			t.Fatalf("FailEvent(%q): unexpected error %v", eventKey, err)
		}
	} else {
		if !errors.Is(err, ErrEventNotPending) {
			t.Fatalf("FailEvent(%q) err = %v, want ErrEventNotPending", eventKey, err)
		}
	}
}

func (sm *storeMachine) RequeuePendingEvents(t *rapid.T) {
	if sm.profile == swarmStoreRetentionHeavy && rapid.IntRange(0, 3).Draw(t, "skipRequeue") != 0 {
		return
	}
	sm.tick(t)
	got, err := sm.store.RequeuePendingEvents(context.Background())
	if err != nil {
		t.Fatalf("RequeuePendingEvents: %v", err)
	}
	want := sm.model.requeuePending(sm.clock)
	if got != want {
		t.Fatalf("RequeuePendingEvents() = %d, want %d", got, want)
	}
}

func (sm *storeMachine) CompleteEventWithSession(t *rapid.T) {
	sm.tick(t)
	eventKey := rapid.SampledFrom(sm.events).Draw(t, "eventKey")
	ticketURI := sm.ticketForEvent(t, eventKey)
	var sess *PRSession
	if rapid.Bool().Draw(t, "withSession") {
		s := sm.drawPRSession(t, ticketURI)
		sess = &s
	}

	err := sm.store.CompleteEventWithSession(context.Background(), eventKey, sess)
	want := sm.model.completeEventWithSession(eventKey, sess, sm.clock)
	sm.assertCompleteResult(t, "CompleteEventWithSession", eventKey, err, want)

	// Verify atomicity immediately: session and event must match model
	// (rolled back on failure, including ticket mismatches).
	sm.assertPRSessionMatches(t, ticketURI)
	sm.assertEventMatches(t, eventKey)
}

func (sm *storeMachine) CompleteEventWithPause(t *rapid.T) {
	sm.tick(t)
	eventKey := rapid.SampledFrom(sm.events).Draw(t, "eventKey")
	ticketURI := sm.ticketForEvent(t, eventKey)
	repoDID := rapid.SampledFrom(sm.repos).Draw(t, "repoDID")
	ticketRkey := rapid.SampledFrom([]string{"rk1", "rk2", "rk3"}).Draw(t, "ticketRkey")
	paused := rapid.Bool().Draw(t, "paused")

	err := sm.store.CompleteEventWithPause(context.Background(), eventKey, ticketURI, repoDID, ticketRkey, paused)
	want := sm.model.completeEventWithPause(eventKey, ticketURI, repoDID, ticketRkey, paused, sm.clock)
	sm.assertCompleteResult(t, "CompleteEventWithPause", eventKey, err, want)

	// Verify atomicity immediately: pause change must have rolled back if the
	// event was not pending or belongs to another ticket.
	sm.assertPRSessionMatches(t, ticketURI)
	sm.assertEventMatches(t, eventKey)
}

func (sm *storeMachine) assertCompleteResult(t *rapid.T, op, eventKey string, err error, want completeOutcome) {
	wantErr := want.wantErr()
	if wantErr == nil {
		if err != nil {
			t.Fatalf("%s(%q): unexpected error: %v", op, eventKey, err)
		}
		return
	}
	if !errors.Is(err, wantErr) {
		t.Fatalf("%s(%q) err = %v, want %v", op, eventKey, err, wantErr)
	}
}

func (sm *storeMachine) assertEventMatches(t *rapid.T, eventKey string) {
	var ticketURI, status, updatedAtRaw string
	err := sm.store.db.QueryRowContext(context.Background(),
		`SELECT ticket_uri, status, updated_at FROM processed_events WHERE event_key = ?`, eventKey,
	).Scan(&ticketURI, &status, &updatedAtRaw)
	want, ok := sm.model.events[eventKey]
	if !ok {
		if !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("event %q: err = %v, want no row", eventKey, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("event %q: %v", eventKey, err)
	}
	if ticketURI != want.TicketURI || status != want.Status || !parseTimestamp(updatedAtRaw).Equal(want.UpdatedAt) {
		t.Fatalf("event %q = (%q, %q, %s), want (%q, %q, %v)", eventKey, ticketURI, status, updatedAtRaw, want.TicketURI, want.Status, want.UpdatedAt)
	}
}

func (sm *storeMachine) UpsertPRSession(t *rapid.T) {
	sm.tick(t)
	ticketURI := rapid.SampledFrom(sm.tickets).Draw(t, "ticketURI")
	sess := sm.drawPRSession(t, ticketURI)
	if err := sm.store.UpsertPRSession(context.Background(), sess); err != nil {
		t.Fatalf("UpsertPRSession(%q): %v", ticketURI, err)
	}
	sm.model.upsertPRSession(sess, sm.clock)
	sm.assertPRSessionMatches(t, ticketURI)
}

func (sm *storeMachine) SetPRPaused(t *rapid.T) {
	sm.tick(t)
	ticketURI := rapid.SampledFrom(sm.tickets).Draw(t, "ticketURI")
	repoDID := rapid.SampledFrom(sm.repos).Draw(t, "repoDID")
	ticketRkey := rapid.SampledFrom([]string{"rk1", "rk2", "rk3"}).Draw(t, "ticketRkey")
	paused := rapid.Bool().Draw(t, "paused")

	if err := sm.store.SetPRPaused(context.Background(), ticketURI, repoDID, ticketRkey, paused); err != nil {
		t.Fatalf("SetPRPaused(%q): %v", ticketURI, err)
	}
	sm.model.setPRPaused(ticketURI, repoDID, ticketRkey, paused, sm.clock)
	sm.assertPRSessionMatches(t, ticketURI)
}

func (sm *storeMachine) SaveCursor(t *rapid.T) {
	sm.tick(t)
	streamKey := rapid.SampledFrom(sm.streams).Draw(t, "streamKey")
	var seq uint64
	switch rapid.IntRange(0, 6).Draw(t, "seqKind") {
	case 0:
		seq = 0
	case 1:
		seq = math.MaxInt64
	case 2:
		seq = uint64(math.MaxInt64) + rapid.Uint64Range(1, 1000).Draw(t, "overflow")
	default:
		seq = rapid.Uint64Range(1, 5000).Draw(t, "seq")
	}
	witnessed := rapid.Int64Range(-100, 10000).Draw(t, "witnessedAtUS")

	err := sm.store.SaveCursor(context.Background(), streamKey, seq, witnessed)
	wantOK := sm.model.saveCursor(streamKey, seq, witnessed, sm.clock)
	if wantOK && err != nil {
		t.Fatalf("SaveCursor(%q, %d): unexpected error: %v", streamKey, seq, err)
	}
	if !wantOK && err == nil {
		t.Fatalf("SaveCursor(%q, %d): expected overflow error, got nil", streamKey, seq)
	}
	sm.assertCursorMatches(t, streamKey)
}

func (sm *storeMachine) UpsertAgentConversation(t *rapid.T) {
	sm.tick(t)
	conv := AgentConversation{
		SessionID:    rapid.SampledFrom(sm.sessions).Draw(t, "sessionID"),
		TicketURI:    rapid.SampledFrom(sm.tickets).Draw(t, "ticketURI"),
		Provider:     rapid.SampledFrom([]string{"openai", "anthropic", "codex"}).Draw(t, "provider"),
		Model:        rapid.SampledFrom([]string{"gpt-5", "claude-sonnet", "o3"}).Draw(t, "model"),
		MessagesJSON: rapid.SampledFrom([]string{"[]", `[{"role":"user","content":"review"}]`, `[{"role":"assistant","content":"lgtm"}]`}).Draw(t, "messagesJSON"),
	}
	if err := sm.store.UpsertAgentConversation(context.Background(), conv); err != nil {
		t.Fatalf("UpsertAgentConversation(%q): %v", conv.SessionID, err)
	}
	sm.model.upsertConversation(conv, sm.clock)
	sm.assertConversationMatches(t, conv.SessionID)
}

func (sm *storeMachine) SetTicketBodyCommand(t *rapid.T) {
	sm.tick(t)
	ticketURI := rapid.SampledFrom(sm.tickets).Draw(t, "ticketURI")
	cmd := rapid.SampledFrom([]string{"", "review", "pause", "resume"}).Draw(t, "commandSig")
	cid := rapid.SampledFrom([]string{"", "bafy1", "bafy2", "bafy3"}).Draw(t, "cid")

	if err := sm.store.SetTicketBodyCommand(context.Background(), ticketURI, cmd, cid); err != nil {
		t.Fatalf("SetTicketBodyCommand(%q): %v", ticketURI, err)
	}
	sm.model.setTicketBodyCommand(ticketURI, cmd, cid, sm.clock)
	sm.assertBodyCommandMatches(t, ticketURI)
}

func (sm *storeMachine) UpsertRepo(t *rapid.T) {
	sm.tick(t)
	repo := RepoRecord{
		RepoDID:    rapid.SampledFrom(sm.repos).Draw(t, "repoDID"),
		OwnerDID:   rapid.SampledFrom([]string{"did:plc:alice", "did:plc:bob"}).Draw(t, "ownerDID"),
		Slug:       rapid.SampledFrom([]string{"", "  ", "Thimble", " my-Repo "}).Draw(t, "slug"),
		Name:       rapid.SampledFrom([]string{"Thimble", "Other-Name", "  Spaced  "}).Draw(t, "name"),
		KnotHost:   rapid.SampledFrom([]string{"", "knot1.example", "knot2.example"}).Draw(t, "knotHost"),
		Visibility: rapid.SampledFrom([]string{"", "public", "private"}).Draw(t, "visibility"),
	}
	if err := sm.store.UpsertRepo(context.Background(), repo); err != nil {
		t.Fatalf("UpsertRepo(%q): %v", repo.RepoDID, err)
	}
	sm.model.upsertRepo(repo, sm.clock)
	sm.assertRepoMatches(t, repo.RepoDID)
}

func (sm *storeMachine) AdvanceClock(t *rapid.T) {
	delta := rapid.Int64Range(1, 3600).Draw(t, "advanceSeconds")
	sm.clock = sm.clock.Add(time.Duration(delta) * time.Second)
}

func (sm *storeMachine) PruneRetention(t *rapid.T) {
	// Pick cutoff from exact observed timestamps (tests strict `<` boundary),
	// one nanosecond either side, or coarser offsets.
	candidates := []time.Time{
		sm.clock.Add(-7200 * time.Second),
		sm.clock.Add(-600 * time.Second),
		sm.clock,
		sm.clock.Add(1 * time.Second),
	}
	addAround := func(ts time.Time) {
		candidates = append(candidates, ts, ts.Add(time.Nanosecond), ts.Add(-time.Nanosecond), ts.Add(time.Second))
	}
	for _, ev := range sm.model.events {
		addAround(ev.UpdatedAt)
	}
	for _, sess := range sm.model.sessions {
		addAround(sess.UpdatedAt)
	}
	// Map iteration order is random; sort and dedupe so Rapid draws replay
	// to the same cutoff.
	slices.SortFunc(candidates, time.Time.Compare)
	candidates = slices.CompactFunc(candidates, time.Time.Equal)
	cutoff := rapid.SampledFrom(candidates).Draw(t, "cutoff")

	// Snapshot paused sessions before pruning to explicitly assert they survive.
	pausedBefore := make(map[string]PRSession)
	for k, sess := range sm.model.sessions {
		if sess.Paused {
			pausedBefore[k] = sess
		}
	}

	gotStats, err := sm.store.PruneRetention(context.Background(), cutoff)
	if err != nil {
		t.Fatalf("PruneRetention(%v): %v", cutoff, err)
	}
	wantStats := sm.model.pruneRetention(cutoff)
	if gotStats != wantStats {
		t.Fatalf("PruneRetention(%v) stats = %+v, want %+v", cutoff, gotStats, wantStats)
	}

	for ticketURI := range pausedBefore {
		sess, err := sm.store.GetPRSession(context.Background(), ticketURI)
		if err != nil {
			t.Fatalf("paused PR session %q vanished after PruneRetention(%v): %v", ticketURI, cutoff, err)
		}
		if !sess.Paused {
			t.Fatalf("paused PR session %q lost Paused=true after PruneRetention", ticketURI)
		}
	}
	sm.verifyAll(t)
}

func (sm *storeMachine) Reopen(t *rapid.T) {
	if sm.dbPath == ":memory:" || sm.reopenCount >= 2 {
		return
	}
	sm.reopenCount++
	if err := sm.store.Close(); err != nil {
		t.Fatalf("Close before reopen: %v", err)
	}
	sm.store = nil
	sm.openStore(t, false)
	sm.verifyAll(t)
}

func (sm *storeMachine) assertCursorMatches(t *rapid.T, streamKey string) {
	got, err := sm.store.GetCursor(context.Background(), streamKey)
	want, ok := sm.model.cursors[streamKey]
	if !ok {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetCursor(%q) err = %v, want ErrNotFound", streamKey, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("GetCursor(%q): %v", streamKey, err)
	}
	if got.StreamKey != want.StreamKey ||
		got.Seq != want.Seq ||
		got.WitnessedAtUS != want.WitnessedAtUS ||
		!got.UpdatedAt.Equal(want.UpdatedAt) {
		t.Fatalf("GetCursor(%q) mismatch:\n got: %+v\nwant: %+v", streamKey, got, want)
	}
}

func (sm *storeMachine) assertPRSessionMatches(t *rapid.T, ticketURI string) {
	got, err := sm.store.GetPRSession(context.Background(), ticketURI)
	want, ok := sm.model.sessions[ticketURI]
	if !ok {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetPRSession(%q) err = %v, want ErrNotFound", ticketURI, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("GetPRSession(%q): unexpected error: %v", ticketURI, err)
	}
	if got.TicketURI != want.TicketURI ||
		got.RepoDID != want.RepoDID ||
		got.TicketRkey != want.TicketRkey ||
		got.SessionID != want.SessionID ||
		got.WorkspacePath != want.WorkspacePath ||
		got.RunnerKey != want.RunnerKey ||
		got.LastReviewedHeadOID != want.LastReviewedHeadOID ||
		got.SummaryCommentRkey != want.SummaryCommentRkey ||
		got.SummaryCommentURI != want.SummaryCommentURI ||
		got.Paused != want.Paused ||
		!got.UpdatedAt.Equal(want.UpdatedAt) {
		t.Fatalf("GetPRSession(%q) mismatch:\n got: %+v\nwant: %+v", ticketURI, got, want)
	}
}

func (sm *storeMachine) assertBodyCommandMatches(t *rapid.T, ticketURI string) {
	gotCmd, gotCID, err := sm.store.GetTicketBodyCommand(context.Background(), ticketURI)
	if err != nil {
		t.Fatalf("GetTicketBodyCommand(%q): %v", ticketURI, err)
	}
	wantCmd, ok := sm.model.commands[ticketURI]
	if !ok {
		if gotCmd != "" || gotCID != "" {
			t.Fatalf("GetTicketBodyCommand(%q) = (%q, %q), want empty", ticketURI, gotCmd, gotCID)
		}
	} else if gotCmd != wantCmd.CommandSig || gotCID != wantCmd.LastCID {
		t.Fatalf("GetTicketBodyCommand(%q) = (%q, %q), want (%q, %q)", ticketURI, gotCmd, gotCID, wantCmd.CommandSig, wantCmd.LastCID)
	}
}

func (sm *storeMachine) assertConversationMatches(t *rapid.T, sessID string) {
	got, err := sm.store.GetAgentConversation(context.Background(), sessID)
	want, ok := sm.model.conversations[sessID]
	if !ok {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetAgentConversation(%q) err = %v, want ErrNotFound", sessID, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("GetAgentConversation(%q): %v", sessID, err)
	}
	if got.SessionID != want.SessionID ||
		got.TicketURI != want.TicketURI ||
		got.Provider != want.Provider ||
		got.Model != want.Model ||
		got.MessagesJSON != want.MessagesJSON ||
		!got.UpdatedAt.Equal(want.UpdatedAt) {
		t.Fatalf("GetAgentConversation(%q) mismatch:\n got: %+v\nwant: %+v", sessID, got, want)
	}
}

func (sm *storeMachine) assertRepoMatches(t *rapid.T, repoDID string) {
	got, err := sm.store.GetRepo(context.Background(), repoDID)
	want, ok := sm.model.repos[repoDID]
	if !ok {
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("GetRepo(%q) err = %v, want ErrNotFound", repoDID, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("GetRepo(%q): %v", repoDID, err)
	}
	if got.RepoDID != want.RepoDID ||
		got.OwnerDID != want.OwnerDID ||
		got.Slug != want.Slug ||
		got.Name != want.Name ||
		got.KnotHost != want.KnotHost ||
		got.Visibility != want.Visibility ||
		!got.UpdatedAt.Equal(want.UpdatedAt) {
		t.Fatalf("GetRepo(%q) mismatch:\n got: %+v\nwant: %+v", repoDID, got, want)
	}
}

func (sm *storeMachine) Check(t *rapid.T) {
	sm.steps++
	if sm.steps%12 == 0 {
		sm.verifyAll(t)
	}
}

func (sm *storeMachine) verifyAll(t *rapid.T) {
	ctx := context.Background()

	for _, streamKey := range sm.streams {
		sm.assertCursorMatches(t, streamKey)
	}
	for _, ticketURI := range sm.tickets {
		sm.assertPRSessionMatches(t, ticketURI)
		sm.assertBodyCommandMatches(t, ticketURI)
	}
	for _, sessID := range sm.sessions {
		sm.assertConversationMatches(t, sessID)
	}
	for _, repoDID := range sm.repos {
		sm.assertRepoMatches(t, repoDID)
	}

	// Verify processed_events table matches model exactly (status, ticket_uri, updated_at).
	rows, err := sm.store.db.QueryContext(ctx, `SELECT event_key, event_type, ticket_uri, status, error, updated_at FROM processed_events`)
	if err != nil {
		t.Fatalf("query processed_events: %v", err)
	}
	defer func() { _ = rows.Close() }()
	seen := 0
	for rows.Next() {
		var key, evType, ticketURI, status, errMsg, updatedAtRaw string
		if err := rows.Scan(&key, &evType, &ticketURI, &status, &errMsg, &updatedAtRaw); err != nil {
			t.Fatalf("scan processed_events: %v", err)
		}
		seen++
		want, ok := sm.model.events[key]
		if !ok {
			t.Fatalf("unexpected row in processed_events: %q", key)
		}
		gotUpdated := parseTimestamp(updatedAtRaw)
		if evType != want.EventType || ticketURI != want.TicketURI || status != want.Status || errMsg != want.Error || !gotUpdated.Equal(want.UpdatedAt) {
			t.Fatalf("processed_events[%q] mismatch:\n got: (%q,%q,%q,%q,%v)\nwant: (%q,%q,%q,%q,%v)",
				key, evType, ticketURI, status, errMsg, gotUpdated,
				want.EventType, want.TicketURI, want.Status, want.Error, want.UpdatedAt)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows.Err(): %v", err)
	}
	if seen != len(sm.model.events) {
		t.Fatalf("processed_events count = %d, want %d", seen, len(sm.model.events))
	}
}

func TestStoreStateMachine(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		sm := &storeMachine{}
		sm.init(t, rt)
		defer sm.cleanup()
		rt.Repeat(rapid.StateMachineActions(sm))
		sm.verifyAll(rt)
	})
}

func TestStoreCursorMonotonicityAndOverflowProperty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:): %v", err)
	}
	defer func() { _ = s.Close() }()

	iter := 0
	rapid.Check(t, func(rt *rapid.T) {
		iter++
		streamKey := "jetstream-" + string(rune('a'+(iter%26))) + "-" + time.Duration(iter).String()
		clock := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		s.now = func() time.Time { return clock }

		var (
			hasSaved      bool
			maxSeq        uint64
			maxWitnessed  int64
			lastUpdatedAt time.Time
		)

		steps := rapid.IntRange(1, 25).Draw(rt, "steps")
		for i := range steps {
			clock = clock.Add(time.Second)
			var seq uint64
			if rapid.IntRange(0, 4).Draw(rt, "overflowRoll") == 0 {
				seq = uint64(math.MaxInt64) + rapid.Uint64Range(1, 1<<32).Draw(rt, "seqOverflow")
			} else {
				seq = rapid.Uint64Range(0, math.MaxInt64).Draw(rt, "seqValid")
			}
			witnessed := rapid.Int64().Draw(rt, "witnessed")

			err := s.SaveCursor(ctx, streamKey, seq, witnessed)
			if seq > math.MaxInt64 {
				if err == nil {
					rt.Fatalf("step %d: expected error for seq=%d > MaxInt64", i, seq)
				}
			} else {
				if err != nil {
					rt.Fatalf("step %d: SaveCursor(%d, %d): %v", i, seq, witnessed, err)
				}
				if !hasSaved {
					hasSaved = true
					maxSeq = seq
					maxWitnessed = witnessed
				} else {
					if seq > maxSeq {
						maxSeq = seq
					}
					if witnessed > maxWitnessed {
						maxWitnessed = witnessed
					}
				}
				lastUpdatedAt = clock
			}

			got, gerr := s.GetCursor(ctx, streamKey)
			if !hasSaved {
				if !errors.Is(gerr, ErrNotFound) {
					rt.Fatalf("step %d: GetCursor err = %v, want ErrNotFound", i, gerr)
				}
			} else {
				if gerr != nil {
					rt.Fatalf("step %d: GetCursor: %v", i, gerr)
				}
				if got.Seq != maxSeq || got.WitnessedAtUS != maxWitnessed || !got.UpdatedAt.Equal(lastUpdatedAt) {
					rt.Fatalf("step %d: GetCursor = %+v, want seq=%d witnessed=%d updated=%v",
						i, got, maxSeq, maxWitnessed, lastUpdatedAt)
				}
			}
		}
	})
}

func FuzzStoreParsingAndRoundTrip(f *testing.F) {
	f.Add("2026-06-01T12:00:00.123456789Z", "  My-Repo  ", "Fallback", "public", "cmd:review", "bafy123", `[{"role":"user"}]`)
	f.Add("not-a-timestamp", "", "  UPPER_NAME ", "", "", "", "")
	f.Add("", "   ", "", "private", "a\x00b", "cid", "{invalid")

	ctx := context.Background()
	s, err := Open(ctx, ":memory:")
	if err != nil {
		f.Fatalf("Open(:memory:): %v", err)
	}
	f.Cleanup(func() { _ = s.Close() })

	f.Fuzz(func(t *testing.T, rawTS, slug, name, vis, cmdSig, cid, msgs string) {
		ts := parseTimestamp(rawTS)
		if !ts.IsZero() {
			// Round-tripping a valid parsed timestamp must produce an equal instant.
			reparsed := parseTimestamp(ts.UTC().Format(time.RFC3339Nano))
			if !reparsed.Equal(ts) {
				t.Fatalf("parseTimestamp round-trip mismatch: %v vs %v", reparsed, ts)
			}
			// The stored fixed-width form round-trips and orders lexically
			// like the instants it encodes (for four-digit years).
			if y := ts.UTC().Year(); y >= 0 && y <= 9999 {
				stored := formatTimestamp(ts)
				if back := parseTimestamp(stored); !back.Equal(ts) {
					t.Fatalf("formatTimestamp round-trip mismatch: %q -> %v, want %v", stored, back, ts)
				}
				for _, delta := range []time.Duration{time.Nanosecond, time.Microsecond, time.Second} {
					later := formatTimestamp(ts.Add(delta))
					if ts.Add(delta).UTC().Year() <= 9999 && (stored >= later) {
						t.Fatalf("fixed-width timestamps not lexically ordered: %q !< %q", stored, later)
					}
				}
			}
		}

		// SQLite TEXT round-trip invariant for arbitrary UTF-8/byte strings.
		if err := s.UpsertRepo(ctx, RepoRecord{
			RepoDID:    "did:plc:fuzz",
			OwnerDID:   "did:plc:owner",
			Slug:       slug,
			Name:       name,
			KnotHost:   "knot.example",
			Visibility: vis,
		}); err != nil {
			t.Fatalf("UpsertRepo: %v", err)
		}
		gotRepo, err := s.GetRepo(ctx, "did:plc:fuzz")
		if err != nil {
			t.Fatalf("GetRepo: %v", err)
		}
		wantSlug := strings.ToLower(strings.TrimSpace(slug))
		if wantSlug == "" {
			wantSlug = strings.ToLower(strings.TrimSpace(name))
		}
		wantVis := vis
		if wantVis == "" {
			wantVis = "public"
		}
		if gotRepo.Slug != wantSlug || gotRepo.Visibility != wantVis || gotRepo.Name != name {
			t.Fatalf("GetRepo mismatch: got (%q,%q,%q), want (%q,%q,%q)",
				gotRepo.Slug, gotRepo.Visibility, gotRepo.Name, wantSlug, wantVis, name)
		}

		if err = s.SetTicketBodyCommand(ctx, "at://fuzz/pull/1", cmdSig, cid); err != nil {
			t.Fatalf("SetTicketBodyCommand: %v", err)
		}
		gotCmd, gotCID, err := s.GetTicketBodyCommand(ctx, "at://fuzz/pull/1")
		if err != nil {
			t.Fatalf("GetTicketBodyCommand: %v", err)
		}
		if gotCmd != cmdSig || gotCID != cid {
			t.Fatalf("GetTicketBodyCommand = (%q, %q), want (%q, %q)", gotCmd, gotCID, cmdSig, cid)
		}

		if err = s.UpsertAgentConversation(ctx, AgentConversation{
			SessionID:    "sess-fuzz",
			TicketURI:    "at://fuzz/pull/1",
			Provider:     "openai",
			Model:        "gpt-5",
			MessagesJSON: msgs,
		}); err != nil {
			t.Fatalf("UpsertAgentConversation: %v", err)
		}
		gotConv, err := s.GetAgentConversation(ctx, "sess-fuzz")
		if err != nil {
			t.Fatalf("GetAgentConversation: %v", err)
		}
		if gotConv.MessagesJSON != msgs {
			t.Fatalf("GetAgentConversation MessagesJSON mismatch: got %q, want %q", gotConv.MessagesJSON, msgs)
		}
	})
}
