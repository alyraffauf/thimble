package daemon

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/bluesky-social/jetstream"
	"pgregory.net/rapid"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/metrics"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
)

const (
	testRepoDID    = "did:web:repo1.test"
	testOwnerDID   = "did:web:alice.test"
	testBotDID     = "did:web:bot.test"
	testIgnoredDID = "did:web:ignored.test"
	testValidCID1  = "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku"
	testValidCID2  = "bafyreigdyrzt5sfp7udm7hu76uh7y26nf3efuylqabf3oclgtqy55fbzdi"
	testValidCID3  = "bafyreif2pall7dybz7vecqka3zo24irdwabwdi4wc55jznaq75q7eaavvu"
	testBaseOID    = "1111111111111111111111111111111111111111"
	testHeadOID1   = "2222222222222222222222222222222222222222"
	testHeadOID2   = "3333333333333333333333333333333333333333"
	testHeadOID3   = "4444444444444444444444444444444444444444"
)

type recordedRun struct {
	ticketURI         string
	headOID           string
	resumeSessionID   string
	updateSummaryRkey string
}

type fakeWorktreeCleaner struct {
	mu      sync.Mutex
	cleaned []string
}

func (c *fakeWorktreeCleaner) RemoveWorktree(_ context.Context, repoDID, ticketRkey string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cleaned = append(c.cleaned, repoDID+"/"+ticketRkey)
	return nil
}

type daemonEventSM struct {
	ctx     context.Context
	st      *store.Store
	api     *stubTangledAPI
	cleaner *fakeWorktreeCleaner
	d       *Daemon

	mu          sync.Mutex
	runs        []recordedRun
	nextRevTime int64
	nextPatchID int
	nextCommID  int

	// Independent reference model state for our primary PR.
	ticketRkey      string
	ticketURI       string
	prOpened        bool
	paused          bool
	lastReviewedOID string
	lastSessionID   string
	lastSummaryRkey string
	prevBodyCmd     string
	currentBodyCID  string
	currentHeadOID  string
	currentTitle    string
	currentBody     string
	expectedRuns    int
	expectedPauses  int // number of pause/resume confirmation comments expected
	pauseCID        string
	lastPauseRev    string
	lastResumeRev   string
	iterPrefix      string
}

func newDaemonEventSM(rt *rapid.T, st *store.Store, dataDir string, val *lex.Validator, iter int) *daemonEventSM {
	ctx := context.Background()

	api := &stubTangledAPI{
		ticketViews:  make(map[string]*tangled.TrackDefs_TicketViewDetailed),
		patches:      make(map[string]*tangledclient.PatchList),
		comments:     make(map[string][]tangledclient.CommentInfo),
		commentByURI: make(map[string]*tangledclient.CommentInfo),
		editors:      make(map[string]editorInfo),
		collab:       map[string]bool{testRepoDID + ":" + testOwnerDID: true},
	}
	cleaner := &fakeWorktreeCleaner{}

	iterPrefix := fmt.Sprintf("i%04d", iter)
	ticketRkey := fmt.Sprintf("3lf4t%07d", iter)
	sm := &daemonEventSM{
		ctx:         ctx,
		st:          st,
		api:         api,
		cleaner:     cleaner,
		nextRevTime: 1735689600_000000 + int64(iter)*1_000_000,
		ticketRkey:  ticketRkey,
		ticketURI:   fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionTicket, ticketRkey),
		pauseCID:    testValidCID2,
		iterPrefix:  iterPrefix,
	}

	runner := &funcRunner{
		fn: func(_ context.Context, req agent.ReviewRequest) (agent.ReviewResult, error) {
			sm.mu.Lock()
			runIdx := len(sm.runs) + 1
			sm.runs = append(sm.runs, recordedRun{
				ticketURI:         req.TicketURI,
				headOID:           req.HeadOID,
				resumeSessionID:   req.ResumeSessionID,
				updateSummaryRkey: req.UpdateSummaryRkey,
			})
			sm.mu.Unlock()

			sessID := req.ResumeSessionID
			if sessID == "" {
				sessID = fmt.Sprintf("thimble-sess-%d", runIdx)
			}
			sumRkey := req.UpdateSummaryRkey
			updated := true
			if sumRkey == "" {
				sumRkey = fmt.Sprintf("3lf4sum%06d", runIdx)
				updated = false
			}
			return agent.ReviewResult{
				SessionID: sessID,
				Resumed:   req.ResumeSessionID != "",
				PostedComments: []agent.CommentReceipt{{
					URI:         fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionComment, sumRkey),
					CID:         testValidCID1,
					CommentRkey: sumRkey,
					Updated:     updated,
				}},
			}, nil
		},
	}

	cfg := config.DefaultConfig()
	cfg.Daemon.DataDir = dataDir
	cfg.Daemon.StateDB = ":memory:"
	cfg.Daemon.Concurrency = 2
	cfg.Daemon.ReviewTimeout = 5 * time.Second
	cfg.Scope.Owners = []string{testOwnerDID}
	cfg.Scope.IgnoreAuthors = []string{testIgnoredDID}
	cfg.Triggers.OnNewPR = true
	cfg.Triggers.OnNewPatch = true
	cfg.Mentions.Accounts = []string{testBotDID}
	cfg.Mentions.Scope = config.MentionScopeConfigured
	cfg.Agent.ResumeSessions = true

	d, err := New(ctx, Dependencies{
		Config:          cfg,
		Store:           st,
		Tangled:         api,
		Workspace:       &stubWorkspace{baseOID: testBaseOID, headOID: testHeadOID1},
		WorktreeCleaner: cleaner,
		Runner:          runner,
		Validator:       val,
		Logger:          slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics:         metrics.New("test"),
	})
	if err != nil {
		rt.Fatalf("daemon.New: %v", err)
	}
	sm.d = d
	return sm
}

func (m *daemonEventSM) nextRev() string {
	m.nextRevTime += 1000
	return syntax.NewTID(m.nextRevTime, 1).String()
}

func (m *daemonEventSM) updateLiveTicket(title, body, cid string) {
	tb := "main"
	st := "open"
	m.api.mu.Lock()
	m.api.ticketViews[m.ticketURI] = &tangled.TrackDefs_TicketViewDetailed{
		Uri:          m.ticketURI,
		Cid:          cid,
		TargetBranch: &tb,
		State:        &st,
		Title:        &tangled.TrackDefs_TicketViewDetailed_Title{MarkupMarkdown_Inline: &tangled.MarkupMarkdown_Inline{Text: title}},
		Body:         &tangled.TrackDefs_TicketViewDetailed_Body{MarkupMarkdown: &tangled.MarkupMarkdown{Text: body}},
		Repo: &tangled.RepoDefs_RepoViewBasic{
			Did:   testRepoDID,
			Slug:  "demo",
			Owner: &tangled.ActorDefs_ProfileViewBasic{Did: testOwnerDID, Handle: "alice.test"},
		},
		Author: &tangled.ActorDefs_ProfileViewBasic{Did: testOwnerDID, Handle: "alice.test"},
	}
	m.api.editors[m.ticketURI] = editorInfo{did: testOwnerDID, cid: cid}
	m.api.mu.Unlock()
}

func (m *daemonEventSM) setLivePatch(rkey, headOID string) {
	patchURI := fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionPatch, rkey)
	m.api.mu.Lock()
	existing := m.api.patches[m.ticketURI]
	var items []tangledclient.PatchInfo
	if existing != nil {
		items = append([]tangledclient.PatchInfo{}, existing.Items...)
	}
	// Prepend newest patch first.
	items = append([]tangledclient.PatchInfo{{
		URI: patchURI,
		Patch: &tangled.ReviewPatch{
			Ticket: m.ticketRkey,
			Base:   &tangled.GitOid{Oid: testBaseOID},
			Head:   &tangled.GitOid{Oid: headOID},
		},
	}}, items...)
	m.api.patches[m.ticketURI] = &tangledclient.PatchList{
		Items:    items,
		Total:    len(items),
		HasTotal: true,
	}
	m.api.editors[patchURI] = editorInfo{did: testOwnerDID, cid: testValidCID1}
	m.api.mu.Unlock()
}

func makeTicketCommitEvent(rkey, op, rev, cid, title, body string) *jetstream.Event {
	jetOp := jetstream.OpCreate
	if op == "update" {
		jetOp = jetstream.OpUpdate
	}
	return &jetstream.Event{
		DID:           testRepoDID,
		Kind:          jetstream.KindCommit,
		TimeUS:        1735689600_000000,
		WitnessedAtUS: 1735689600_000000,
		Commit: &jetstream.Commit{
			Operation:  jetOp,
			Collection: lex.CollectionTicket,
			Rkey:       rkey,
			Rev:        rev,
			CID:        cid,
			Record: map[string]any{
				"$type":        lex.CollectionTicket,
				"title":        map[string]any{"$type": "org.tangled.markup.markdown#inline", "text": title},
				"body":         map[string]any{"$type": "org.tangled.markup.markdown", "text": body},
				"targetBranch": "main",
				"state":        "open",
				"createdAt":    "2026-01-01T00:00:00Z",
			},
		},
	}
}

func makePatchCommitEvent(did, rkey, ticketRkey, rev, cid, baseOID, headOID string) *jetstream.Event {
	return &jetstream.Event{
		DID:           did,
		Kind:          jetstream.KindCommit,
		TimeUS:        1735689600_000000,
		WitnessedAtUS: 1735689600_000000,
		Commit: &jetstream.Commit{
			Operation:  jetstream.OpCreate,
			Collection: lex.CollectionPatch,
			Rkey:       rkey,
			Rev:        rev,
			CID:        cid,
			Record: map[string]any{
				"$type":     lex.CollectionPatch,
				"ticket":    ticketRkey,
				"base":      map[string]any{"oid": baseOID},
				"head":      map[string]any{"oid": headOID},
				"createdAt": "2026-01-01T00:00:00Z",
			},
		},
	}
}

func makeCommentCommitEvent(did, rkey, ticketURI, ticketCID, rev, cid, body string) *jetstream.Event {
	return &jetstream.Event{
		DID:           did,
		Kind:          jetstream.KindCommit,
		TimeUS:        1735689600_000000,
		WitnessedAtUS: 1735689600_000000,
		Commit: &jetstream.Commit{
			Operation:  jetstream.OpCreate,
			Collection: lex.CollectionComment,
			Rkey:       rkey,
			Rev:        rev,
			CID:        cid,
			Record: map[string]any{
				"$type": lex.CollectionComment,
				"subject": map[string]any{
					"uri": ticketURI,
					"cid": ticketCID,
				},
				"body":      map[string]any{"$type": "org.tangled.markup.markdown", "text": body},
				"createdAt": "2026-01-01T00:00:00Z",
			},
		},
	}
}

func (m *daemonEventSM) OpenNewPR(t *rapid.T) {
	if m.prOpened {
		return
	}
	m.prOpened = true
	m.currentTitle = "Initial PR"
	m.currentBody = "Implements feature"
	m.currentBodyCID = testValidCID1
	m.currentHeadOID = testHeadOID1
	m.updateLiveTicket(m.currentTitle, m.currentBody, m.currentBodyCID)
	m.nextPatchID++
	m.setLivePatch(fmt.Sprintf("3lf4p%s%04d", m.iterPrefix, m.nextPatchID), m.currentHeadOID)

	ev := makeTicketCommitEvent(m.ticketRkey, "create", m.nextRev(), m.currentBodyCID, m.currentTitle, m.currentBody)
	m.d.HandleEvent(m.ctx, ev)
	m.d.Wait()

	m.expectedRuns++
	m.lastReviewedOID = m.currentHeadOID
	m.lastSessionID = fmt.Sprintf("thimble-sess-%d", m.expectedRuns)
	m.mu.Lock()
	openRun := m.runs[len(m.runs)-1]
	m.mu.Unlock()
	if openRun.updateSummaryRkey == "" {
		t.Fatalf("OpenNewPR review did not receive placeholder UpdateSummaryRkey")
	}
	m.lastSummaryRkey = openRun.updateSummaryRkey
}

func (m *daemonEventSM) CompanionRound1Patch(t *rapid.T) {
	if !m.prOpened {
		return
	}
	// Companion patch with the exact same headOID as lastReviewedOID MUST be deduplicated.
	m.nextPatchID++
	patchRkey := fmt.Sprintf("3lf4p%s%04d", m.iterPrefix, m.nextPatchID)
	m.setLivePatch(patchRkey, m.currentHeadOID)

	ev := makePatchCommitEvent(testRepoDID, patchRkey, m.ticketRkey, m.nextRev(), testValidCID1, testBaseOID, m.currentHeadOID)
	m.d.HandleEvent(m.ctx, ev)
	m.d.Wait()
	// If currentHeadOID was already reviewed OR PR is paused, no new review runs!
	if !m.paused && m.lastReviewedOID != m.currentHeadOID {
		m.expectedRuns++
		m.lastReviewedOID = m.currentHeadOID
		m.mu.Lock()
		lastRun := m.runs[len(m.runs)-1]
		m.mu.Unlock()
		if lastRun.updateSummaryRkey == "" {
			t.Fatalf("new PR review did not receive placeholder UpdateSummaryRkey")
		}
		if m.lastSessionID == "" {
			m.lastSessionID = fmt.Sprintf("thimble-sess-%d", m.expectedRuns)
		}
		m.lastSummaryRkey = lastRun.updateSummaryRkey
	}
}

func (m *daemonEventSM) PushNewPatchRound(t *rapid.T) {
	if !m.prOpened {
		return
	}
	nextHead := rapid.SampledFrom([]string{testHeadOID2, testHeadOID3}).Draw(t, "next_head")
	if nextHead == m.currentHeadOID {
		if nextHead == testHeadOID2 {
			nextHead = testHeadOID3
		} else {
			nextHead = testHeadOID2
		}
	}
	m.currentHeadOID = nextHead
	m.nextPatchID++
	patchRkey := fmt.Sprintf("3lf4p%s%04d", m.iterPrefix, m.nextPatchID)
	m.setLivePatch(patchRkey, nextHead)

	prevSess := m.lastSessionID
	prevSum := m.lastSummaryRkey

	ev := makePatchCommitEvent(testRepoDID, patchRkey, m.ticketRkey, m.nextRev(), testValidCID2, testBaseOID, nextHead)
	m.d.HandleEvent(m.ctx, ev)
	m.d.Wait()

	if !m.paused && m.lastReviewedOID != nextHead {
		m.expectedRuns++
		m.lastReviewedOID = nextHead
		// Verify round-2 patch resumed prior session and received a fresh
		// placeholder rkey without overwriting round 1's comment.
		m.mu.Lock()
		lastRun := m.runs[len(m.runs)-1]
		m.mu.Unlock()
		if prevSess != "" && lastRun.resumeSessionID != prevSess {
			t.Fatalf("new patch did not resume session: got %q want %q", lastRun.resumeSessionID, prevSess)
		}
		if lastRun.updateSummaryRkey == "" {
			t.Fatalf("new patch did not receive placeholder UpdateSummaryRkey")
		}
		if prevSum != "" && lastRun.updateSummaryRkey == prevSum {
			t.Fatalf("new patch reused previous round comment rkey %q; want a fresh placeholder comment", prevSum)
		}
		if m.lastSessionID == "" {
			m.lastSessionID = fmt.Sprintf("thimble-sess-%d", m.expectedRuns)
		}
		m.lastSummaryRkey = lastRun.updateSummaryRkey
	}
}

func (m *daemonEventSM) PauseViaTicketEdit(t *rapid.T) {
	if !m.prOpened {
		return
	}
	// Edit ticket body to "@bot.test pause" with stable pauseCID.
	// - If already paused with identical pauseCID (stream replay), reuse the same Rev -> deduped by ClaimEvent.
	// - If transitioning from unpaused (including re-pause with identical CID after unpause), use a distinct Rev -> executes!
	rev := m.lastPauseRev
	if m.prevBodyCmd != "pause" || m.currentBodyCID != m.pauseCID || rev == "" {
		rev = m.nextRev()
		m.lastPauseRev = rev
	}
	m.currentBody = "@bot.test pause"
	m.currentBodyCID = m.pauseCID
	m.updateLiveTicket(m.currentTitle, m.currentBody, m.currentBodyCID)

	ev := makeTicketCommitEvent(m.ticketRkey, "update", rev, m.currentBodyCID, m.currentTitle, m.currentBody)
	m.d.HandleEvent(m.ctx, ev)
	m.d.Wait()

	if m.prevBodyCmd != "pause" {
		m.paused = true
		m.prevBodyCmd = "pause"
		m.expectedPauses++
	}
}

func (m *daemonEventSM) TitleEditWhilePaused(t *rapid.T) {
	if !m.prOpened || m.prevBodyCmd != "pause" {
		return
	}
	// Change title -> produces a distinct CID while keeping body "@bot.test pause" unchanged.
	m.currentTitle = "Edited title " + rapid.StringMatching(`[a-z]{3,6}`).Draw(t, "suffix")
	newCID := testValidCID3
	if m.currentBodyCID == testValidCID3 {
		newCID = testValidCID1
	}
	m.currentBodyCID = newCID
	m.updateLiveTicket(m.currentTitle, m.currentBody, m.currentBodyCID)

	ev := makeTicketCommitEvent(m.ticketRkey, "update", m.nextRev(), m.currentBodyCID, m.currentTitle, m.currentBody)
	m.d.HandleEvent(m.ctx, ev)
	m.d.Wait()
	// Unchanged directive across adjacent edit -> MUST be ignored (no new pause confirmation).
}

func (m *daemonEventSM) UnpauseViaTicketEdit(t *rapid.T) {
	if !m.prOpened {
		return
	}
	// Switch ticket body command to "@bot.test resume".
	// If already in "resume" with the same CID (stream replay), reuse the same Rev -> deduped by ClaimEvent.
	rev := m.lastResumeRev
	if m.prevBodyCmd != "resume" || m.currentBodyCID != testValidCID1 || rev == "" {
		rev = m.nextRev()
		m.lastResumeRev = rev
	}
	m.currentBody = "@bot.test resume"
	m.currentBodyCID = testValidCID1
	m.updateLiveTicket(m.currentTitle, m.currentBody, m.currentBodyCID)

	ev := makeTicketCommitEvent(m.ticketRkey, "update", rev, m.currentBodyCID, m.currentTitle, m.currentBody)
	m.d.HandleEvent(m.ctx, ev)
	m.d.Wait()

	if m.prevBodyCmd != "resume" {
		m.paused = false
		m.prevBodyCmd = "resume"
		m.expectedPauses++
	}
}

func (m *daemonEventSM) IgnoredAuthorPR(t *rapid.T) {
	m.nextCommID++
	ignRkey := fmt.Sprintf("3lf4g%s%04d", m.iterPrefix, m.nextCommID)
	ignURI := fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionTicket, ignRkey)
	tb := "main"
	st := "open"
	m.api.mu.Lock()
	m.api.ticketViews[ignURI] = &tangled.TrackDefs_TicketViewDetailed{
		Uri:          ignURI,
		Cid:          testValidCID1,
		TargetBranch: &tb,
		State:        &st,
		Repo: &tangled.RepoDefs_RepoViewBasic{
			Did:   testRepoDID,
			Slug:  "demo",
			Owner: &tangled.ActorDefs_ProfileViewBasic{Did: testOwnerDID, Handle: "alice.test"},
		},
		Author: &tangled.ActorDefs_ProfileViewBasic{Did: testIgnoredDID, Handle: "ignored.test"},
	}
	m.api.mu.Unlock()

	ev := makeTicketCommitEvent(ignRkey, "create", m.nextRev(), testValidCID1, "Ignored PR", "body")
	m.d.HandleEvent(m.ctx, ev)
	m.d.Wait()
	// Ignored author must NEVER trigger a review.
}

func (m *daemonEventSM) SelfCommentMention(t *rapid.T) {
	if !m.prOpened {
		return
	}
	m.nextCommID++
	cRkey := fmt.Sprintf("3lf4s%s%04d", m.iterPrefix, m.nextCommID)
	cURI := fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionComment, cRkey)
	body := "@bot.test review"

	m.api.mu.Lock()
	m.api.editors[cURI] = editorInfo{did: testBotDID, cid: testValidCID1}
	m.api.commentByURI[cURI] = &tangledclient.CommentInfo{URI: cURI, CID: testValidCID1, EditorDID: testBotDID, Body: body}
	m.api.mu.Unlock()

	ev := makeCommentCommitEvent(testRepoDID, cRkey, m.ticketURI, m.currentBodyCID, m.nextRev(), testValidCID1, body)
	m.d.HandleEvent(m.ctx, ev)
	m.d.Wait()
	// Self-authored bot comment must NEVER trigger a review loop!
}

func (m *daemonEventSM) CommentWithCIDMismatch(t *rapid.T) {
	if !m.prOpened {
		return
	}
	m.nextCommID++
	cRkey := fmt.Sprintf("3lf4m%s%04d", m.iterPrefix, m.nextCommID)
	cURI := fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionComment, cRkey)
	body := "@bot.test review"

	// Event advertises testValidCID1, but GetRecordEditor reports newer testValidCID2 and ListComments doesn't have CID1.
	m.api.mu.Lock()
	m.api.editors[cURI] = editorInfo{did: testOwnerDID, cid: testValidCID2}
	m.api.commentByURI[cURI] = &tangledclient.CommentInfo{URI: cURI, CID: testValidCID2, EditorDID: testOwnerDID, Body: "edited away"}
	m.api.mu.Unlock()

	ev := makeCommentCommitEvent(testRepoDID, cRkey, m.ticketURI, m.currentBodyCID, m.nextRev(), testValidCID1, body)
	m.d.HandleEvent(m.ctx, ev)
	m.d.Wait()
	// Superseded CID mismatch must be rejected as eventIgnored!
}

func (m *daemonEventSM) Check(t *rapid.T) {
	m.mu.Lock()
	gotRuns := len(m.runs)
	m.mu.Unlock()
	if gotRuns != m.expectedRuns {
		t.Fatalf("runner invocations=%d want %d", gotRuns, m.expectedRuns)
	}

	m.api.mu.Lock()
	var gotPauses, gotPlaceholders int
	for _, p := range m.api.posted {
		if strings.Contains(p.body, "This comment will update in place when finished.") {
			gotPlaceholders++
		} else {
			gotPauses++
		}
	}
	m.api.mu.Unlock()
	if gotPauses != m.expectedPauses {
		t.Fatalf("pause/resume confirmation comments=%d want %d", gotPauses, m.expectedPauses)
	}
	if gotPlaceholders != m.expectedRuns {
		t.Fatalf("placeholder comments=%d want %d", gotPlaceholders, m.expectedRuns)
	}

	// Worktree cleanup must have run once for every completed review.
	m.cleaner.mu.Lock()
	gotCleaned := len(m.cleaner.cleaned)
	m.cleaner.mu.Unlock()
	if gotCleaned != m.expectedRuns {
		t.Fatalf("worktrees cleaned=%d want %d", gotCleaned, m.expectedRuns)
	}

	if m.prOpened {
		sess, err := m.st.GetPRSession(m.ctx, m.ticketURI)
		if err != nil {
			t.Fatalf("GetPRSession failed: %v", err)
		}
		if sess.Paused != m.paused {
			t.Fatalf("SQLite PRSession.Paused=%v want %v", sess.Paused, m.paused)
		}
		if sess.LastReviewedHeadOID != m.lastReviewedOID {
			t.Fatalf("SQLite LastReviewedHeadOID=%q want %q", sess.LastReviewedHeadOID, m.lastReviewedOID)
		}
	}
}

func TestDaemonHandleEventStateMachine(t *testing.T) {
	dataDir := t.TempDir()
	val, err := lex.NewValidator()
	if err != nil {
		t.Fatalf("lex.NewValidator: %v", err)
	}
	st, err := store.Open(context.Background(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	iter := 0
	rapid.Check(t, func(rt *rapid.T) {
		iter++
		sm := newDaemonEventSM(rt, st, dataDir, val, iter)
		rt.Repeat(rapid.StateMachineActions(sm))
	})
}

// TestHealthEndpointsAndGracefulDrainProperty verifies /healthz, /readyz,
// /metrics state transitions and two-phase drainInFlight behavior.
func TestHealthEndpointsAndGracefulDrainProperty(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = st.Close() }()
	val, err := lex.NewValidator()
	if err != nil {
		t.Fatalf("lex.NewValidator: %v", err)
	}

	rapid.Check(t, func(rt *rapid.T) {
		cfg := config.DefaultConfig()
		cfg.Daemon.Concurrency = 2
		cfg.Daemon.ReviewTimeout = 5 * time.Second
		mode := rapid.SampledFrom([]string{"zero_timeout", "completes_in_time", "exceeds_timeout"}).Draw(rt, "drain_mode")
		switch mode {
		case "zero_timeout":
			cfg.Daemon.ShutdownTimeout = 0
		case "completes_in_time":
			cfg.Daemon.ShutdownTimeout = 200 * time.Millisecond
		case "exceeds_timeout":
			cfg.Daemon.ShutdownTimeout = 5 * time.Millisecond
		}

		d, err := New(ctx, Dependencies{
			Config:    cfg,
			Store:     st,
			Tangled:   &stubTangledAPI{},
			Workspace: &stubWorkspace{},
			Runner: &funcRunner{fn: func(context.Context, agent.ReviewRequest) (agent.ReviewResult, error) {
				return agent.ReviewResult{}, nil
			}},
			Validator:        val,
			Logger:           slog.New(slog.NewTextHandler(io.Discard, nil)),
			Metrics:          metrics.New("test"),
			SkipScopeResolve: true,
		})
		if err != nil {
			rt.Fatalf("daemon.New: %v", err)
		}
		h := d.HealthHandler()

		// Verify /healthz, /readyz, and /metrics transitions across generated ready flips.
		flips := rapid.SliceOfN(rapid.Bool(), 1, 6).Draw(rt, "ready_flips")
		for _, wantReady := range flips {
			d.setReady(wantReady)

			hz := httptest.NewRecorder()
			h.ServeHTTP(hz, httptest.NewRequestWithContext(ctx, http.MethodGet, "/healthz", http.NoBody))
			if hz.Code != http.StatusOK || !strings.Contains(hz.Body.String(), `"ok"`) {
				rt.Fatalf("/healthz unexpected: code=%d body=%q", hz.Code, hz.Body.String())
			}

			rz := httptest.NewRecorder()
			h.ServeHTTP(rz, httptest.NewRequestWithContext(ctx, http.MethodGet, "/readyz", http.NoBody))
			if wantReady && rz.Code != http.StatusOK {
				rt.Fatalf("/readyz ready=true got %d", rz.Code)
			}
			if !wantReady && rz.Code != http.StatusServiceUnavailable {
				rt.Fatalf("/readyz ready=false got %d", rz.Code)
			}

			mz := httptest.NewRecorder()
			h.ServeHTTP(mz, httptest.NewRequestWithContext(ctx, http.MethodGet, "/metrics", http.NoBody))
			if mz.Code != http.StatusOK {
				rt.Fatalf("/metrics got %d", mz.Code)
			}
			wantGauge := "thimble_jetstream_connected 0"
			if wantReady {
				wantGauge = "thimble_jetstream_connected 1"
			}
			if !strings.Contains(mz.Body.String(), wantGauge) {
				rt.Fatalf("/metrics missing %q", wantGauge)
			}
		}

		// Verify drainInFlight two-phase behavior.
		jobCtx, cancelJobs := context.WithCancel(ctx)
		defer cancelJobs()

		var jobSawCancel bool
		d.sched.wg.Go(func() {
			switch mode {
			case "completes_in_time":
				select {
				case <-time.After(1 * time.Millisecond):
					jobSawCancel = false
				case <-jobCtx.Done():
					jobSawCancel = true
				}
			default:
				<-jobCtx.Done()
				jobSawCancel = true
			}
		})

		d.drainInFlight(cancelJobs)
		if !d.draining.Load() {
			rt.Fatalf("expected draining flag to be true after drainInFlight")
		}
		if mode == "completes_in_time" && jobSawCancel {
			rt.Fatalf("expected in-flight job to complete without cancellation during graceful drain")
		}
		if mode != "completes_in_time" && !jobSawCancel {
			rt.Fatalf("expected job context to be cancelled for drain mode %q", mode)
		}
	})
}

// TestTicketTitleRevertWhilePausedDoesNotRetriggerCommand is a deterministic
// regression test reduced from TestDaemonHandleEventStateMachine:
// OpenNewPR -> PauseViaTicketEdit (rev1, CID2) -> TitleEditWhilePaused (rev2, CID3)
// -> title revert back to original content (rev3, CID2) MUST NOT re-execute pause,
// whereas an identical (rev1, CID2) replay after transient failure still retries
// and an explicit resume -> re-pause with identical CID2 and new rev4 still runs.
func TestTicketTitleRevertWhilePausedDoesNotRetriggerCommand(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	val, err := lex.NewValidator()
	if err != nil {
		t.Fatalf("lex.NewValidator: %v", err)
	}
	api := &stubTangledAPI{
		ticketViews:  make(map[string]*tangled.TrackDefs_TicketViewDetailed),
		patches:      make(map[string]*tangledclient.PatchList),
		comments:     make(map[string][]tangledclient.CommentInfo),
		commentByURI: make(map[string]*tangledclient.CommentInfo),
		editors:      make(map[string]editorInfo),
		collab:       map[string]bool{testRepoDID + ":" + testOwnerDID: true},
	}

	cfg := config.DefaultConfig()
	cfg.Daemon.DataDir = t.TempDir()
	cfg.Daemon.StateDB = ":memory:"
	cfg.Daemon.Concurrency = 1
	cfg.Daemon.ReviewTimeout = 5 * time.Second
	cfg.Scope.Owners = []string{testOwnerDID}
	cfg.Triggers.OnNewPR = true
	cfg.Mentions.Accounts = []string{testBotDID}
	cfg.Mentions.Scope = config.MentionScopeConfigured

	d, err := New(ctx, Dependencies{
		Config:    cfg,
		Store:     st,
		Tangled:   api,
		Workspace: &stubWorkspace{baseOID: testBaseOID, headOID: testHeadOID1},
		Runner: &funcRunner{fn: func(_ context.Context, _ agent.ReviewRequest) (agent.ReviewResult, error) {
			return agent.ReviewResult{SessionID: "sess-1"}, nil
		}},
		Validator: val,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics:   metrics.New("test"),
	})
	if err != nil {
		t.Fatalf("daemon.New: %v", err)
	}

	ticketRkey := "3lf4reg00001"
	ticketURI := fmt.Sprintf("at://%s/%s/%s", testRepoDID, lex.CollectionTicket, ticketRkey)
	tb := "main"
	stOpen := "open"
	setTicket := func(title, body, cid string) {
		api.mu.Lock()
		api.ticketViews[ticketURI] = &tangled.TrackDefs_TicketViewDetailed{
			Uri:          ticketURI,
			Cid:          cid,
			TargetBranch: &tb,
			State:        &stOpen,
			Title:        &tangled.TrackDefs_TicketViewDetailed_Title{MarkupMarkdown_Inline: &tangled.MarkupMarkdown_Inline{Text: title}},
			Body:         &tangled.TrackDefs_TicketViewDetailed_Body{MarkupMarkdown: &tangled.MarkupMarkdown{Text: body}},
			Repo: &tangled.RepoDefs_RepoViewBasic{
				Did:   testRepoDID,
				Slug:  "demo",
				Owner: &tangled.ActorDefs_ProfileViewBasic{Did: testOwnerDID, Handle: "alice.test"},
			},
			Author: &tangled.ActorDefs_ProfileViewBasic{Did: testOwnerDID, Handle: "alice.test"},
		}
		api.editors[ticketURI] = editorInfo{did: testOwnerDID, cid: cid}
		api.mu.Unlock()
	}

	// 1. Pause PR at rev1, testValidCID2.
	rev1 := syntax.NewTID(1735689600_001000, 1).String()
	setTicket("Initial PR", "@bot.test pause", testValidCID2)
	d.HandleEvent(ctx, makeTicketCommitEvent(ticketRkey, "update", rev1, testValidCID2, "Initial PR", "@bot.test pause"))
	d.Wait()
	if got := len(api.posted); got != 1 {
		t.Fatalf("after initial pause: posted=%d want 1", got)
	}

	// 2. Edit title while paused -> new CID3, rev2 -> must be ignored.
	rev2 := syntax.NewTID(1735689600_002000, 1).String()
	setTicket("Edited title", "@bot.test pause", testValidCID3)
	d.HandleEvent(ctx, makeTicketCommitEvent(ticketRkey, "update", rev2, testValidCID3, "Edited title", "@bot.test pause"))
	d.Wait()
	if got := len(api.posted); got != 1 {
		t.Fatalf("after title edit while paused: posted=%d want 1", got)
	}

	// 3. Revert title back to "Initial PR" -> same content CID2, new rev3 -> MUST be ignored!
	rev3 := syntax.NewTID(1735689600_003000, 1).String()
	setTicket("Initial PR", "@bot.test pause", testValidCID2)
	d.HandleEvent(ctx, makeTicketCommitEvent(ticketRkey, "update", rev3, testValidCID2, "Initial PR", "@bot.test pause"))
	d.Wait()
	if got := len(api.posted); got != 1 {
		t.Fatalf("after title revert back to original CID while paused: posted=%d want 1", got)
	}

	// 4. Resume PR -> rev4, CID1 -> must execute.
	rev4 := syntax.NewTID(1735689600_004000, 1).String()
	setTicket("Initial PR", "@bot.test resume", testValidCID1)
	d.HandleEvent(ctx, makeTicketCommitEvent(ticketRkey, "update", rev4, testValidCID1, "Initial PR", "@bot.test resume"))
	d.Wait()
	if got := len(api.posted); got != 2 {
		t.Fatalf("after resume: posted=%d want 2", got)
	}

	// 5. Re-pause with identical original CID2 and new rev5, injecting a transient
	// GetTicketView error inside the worker (2nd call) so FailEvent marks it failed
	// after SetTicketBodyCommand has already recorded (pause, rev5:CID2).
	rev5 := syntax.NewTID(1735689600_005000, 1).String()
	setTicket("Initial PR", "@bot.test pause", testValidCID2)
	api.mu.Lock()
	api.failTicketViewOnCall = 2
	api.mu.Unlock()
	d.HandleEvent(ctx, makeTicketCommitEvent(ticketRkey, "update", rev5, testValidCID2, "Initial PR", "@bot.test pause"))
	d.Wait()
	if got := len(api.posted); got != 2 {
		t.Fatalf("after failed re-pause attempt: posted=%d want 2", got)
	}

	// 6. Replay the exact same (rev5, CID2) commit once healthy -> MUST retry and succeed!
	d.HandleEvent(ctx, makeTicketCommitEvent(ticketRkey, "update", rev5, testValidCID2, "Initial PR", "@bot.test pause"))
	d.Wait()
	if got := len(api.posted); got != 3 {
		t.Fatalf("after transient-failure stream replay of identical (rev, CID): posted=%d want 3", got)
	}

	// 7. Replaying (rev5, CID2) a second time after it already succeeded MUST be deduped!
	d.HandleEvent(ctx, makeTicketCommitEvent(ticketRkey, "update", rev5, testValidCID2, "Initial PR", "@bot.test pause"))
	d.Wait()
	if got := len(api.posted); got != 3 {
		t.Fatalf("after duplicate replay of already-succeeded (rev, CID): posted=%d want 3", got)
	}
}
