package tangledclient_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"pgregory.net/rapid"
)

const validTestCID = "bafyreihdwdcefgh4dqkjv67uzcmw7ojee6xedzdetojuzjevtenxquvyku"

type expectedAttestation struct {
	actor  string
	uri    string
	cid    string
	change string
	rkey   string
}

type faultPutter struct {
	mu       sync.Mutex
	failNext bool
	calls    []atpauth.PutRecordInput
}

func (p *faultPutter) PutRecord(_ context.Context, input atpauth.PutRecordInput) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failNext {
		return errors.New("pds temporarily unavailable")
	}
	p.calls = append(p.calls, input)
	return nil
}

type attestationStateMachine struct {
	ctx     context.Context
	baseDir string
	queue   *tangledclient.AttestationQueue
	putter  *faultPutter
	clock   int64
	seq     int

	actors        []string
	pendingModel  map[string]map[string]expectedAttestation // actor -> subjectURI -> entry
	submitted     map[string]expectedAttestation            // subjectURI -> entry
	corruptByDir  map[string]int                            // actor -> corrupt file count
	corruptSeq    int
	verifiedCalls int
}

func (m *attestationStateMachine) init(baseDir string) {
	m.ctx = context.Background()
	m.baseDir = baseDir
	m.clock = 1700000000
	m.actors = []string{"did:plc:bot111111111111111111111", "did:plc:bot222222222222222222222"}
	m.pendingModel = make(map[string]map[string]expectedAttestation)
	m.submitted = make(map[string]expectedAttestation)
	m.corruptByDir = make(map[string]int)
	m.putter = &faultPutter{}
	m.queue = tangledclient.NewAttestationQueue(baseDir, func() time.Time {
		m.clock++
		return time.Unix(m.clock, 0).UTC()
	})
}

func (m *attestationStateMachine) QueueAndSubmit(t *rapid.T) {
	actor := rapid.SampledFrom(m.actors).Draw(t, "actor")
	failPDS := rapid.Bool().Draw(t, "failPDS")
	change := rapid.SampledFrom([]string{"", "rev-1", "rev-2"}).Draw(t, "change")

	m.seq++
	uri := fmt.Sprintf("at://did:plc:repo11111111111111111111/org.tangled.feed.comment/r%06d", m.seq)

	m.putter.failNext = failPDS
	err := m.queue.QueueAndSubmit(m.ctx, m.putter, actor, uri, validTestCID, change)
	entry := expectedAttestation{actor: actor, uri: uri, cid: validTestCID, change: change}
	if failPDS {
		if err == nil {
			t.Fatal("expected error when PDS PutRecord fails")
		}
		// Capture the persisted rkey so retry must reuse the exact same rkey.
		pending, _, perr := m.queue.Pending(actor)
		if perr != nil {
			t.Fatalf("Pending after failed submit: %v", perr)
		}
		for _, p := range pending {
			if p.Subject.URI == uri {
				entry.rkey = p.Rkey
				break
			}
		}
		if entry.rkey == "" {
			t.Fatalf("queued attestation %q not found on disk", uri)
		}
		if m.pendingModel[actor] == nil {
			m.pendingModel[actor] = make(map[string]expectedAttestation)
		}
		m.pendingModel[actor][uri] = entry
		return
	}
	if err != nil {
		t.Fatalf("QueueAndSubmit unexpectedly failed: %v", err)
	}
	m.submitted[uri] = entry
}

func (m *attestationStateMachine) RetryPending(t *rapid.T) {
	actor := rapid.SampledFrom(m.actors).Draw(t, "actor")
	failPDS := rapid.Bool().Draw(t, "failPDS")
	m.putter.failNext = failPDS

	retried, remaining, warnings, err := m.queue.RetryPending(m.ctx, m.putter, actor)
	if err != nil {
		t.Fatalf("RetryPending error: %v", err)
	}
	pendingCount := len(m.pendingModel[actor])
	corruptCount := m.corruptByDir[actor]

	if failPDS {
		if retried != 0 {
			t.Fatalf("expected 0 retried while PDS failing, got %d", retried)
		}
		if remaining != pendingCount+corruptCount || len(warnings) != pendingCount+corruptCount {
			t.Fatalf("expected remaining=%d warnings=%d while failing, got remaining=%d warnings=%v",
				pendingCount+corruptCount, pendingCount+corruptCount, remaining, warnings)
		}
		return
	}
	if retried != pendingCount || remaining != corruptCount {
		t.Fatalf("RetryPending retried=%d remaining=%d, want (%d, %d) warnings=%v", retried, remaining, pendingCount, corruptCount, warnings)
	}
	if len(warnings) != corruptCount {
		t.Fatalf("expected %d corrupt-file warnings, got %v", corruptCount, warnings)
	}
	for uri, entry := range m.pendingModel[actor] {
		m.submitted[uri] = entry
	}
	delete(m.pendingModel, actor)
}

func (m *attestationStateMachine) InjectCorruptFile(t *rapid.T) {
	actor := rapid.SampledFrom(m.actors).Draw(t, "actor")
	pending, _, _ := m.queue.Pending(actor)
	if len(pending) == 0 {
		return
	}
	entries, err := os.ReadDir(m.baseDir)
	if err != nil {
		return
	}
	targetFile := pending[0].Rkey + ".json"
	var actorDir string
	for _, sub := range entries {
		if !sub.IsDir() {
			continue
		}
		candidate := filepath.Join(m.baseDir, sub.Name())
		if _, err := os.Stat(filepath.Join(candidate, targetFile)); err == nil {
			actorDir = candidate
			break
		}
	}
	if actorDir == "" {
		return
	}
	m.corruptSeq++
	corruptPath := filepath.Join(actorDir, fmt.Sprintf("zzz-corrupt-%d.json", m.corruptSeq))
	if err := os.WriteFile(corruptPath, []byte("{not valid json"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	m.corruptByDir[actor]++
}

func (m *attestationStateMachine) Check(t *rapid.T) {
	for ; m.verifiedCalls < len(m.putter.calls); m.verifiedCalls++ {
		call := m.putter.calls[m.verifiedCalls]
		if call.Collection != tangledclient.AttestationCollection {
			t.Fatalf("unexpected collection %q", call.Collection)
		}
		subj, ok := call.Record["subject"].(tangledclient.AttestationSubject)
		if !ok {
			t.Fatalf("unexpected subject type %T", call.Record["subject"])
		}
		uri := subj.URI
		cid := subj.CID
		change, _ := call.Record["change"].(string)

		want, ok := m.submitted[uri]
		if !ok {
			t.Fatalf("unexpected submitted attestation for %q", uri)
		}
		if call.Repo != want.actor || cid != want.cid || change != want.change {
			t.Fatalf("PutRecord payload mismatch for %q: got=(repo=%q cid=%q change=%q) want=%+v",
				uri, call.Repo, cid, change, want)
		}
		if want.rkey != "" && call.Rkey != want.rkey {
			t.Fatalf("retry for %q changed rkey: got %q, want %q", uri, call.Rkey, want.rkey)
		}
	}

	for _, actor := range m.actors {
		got, warnings, err := m.queue.Pending(actor)
		if err != nil {
			t.Fatalf("Pending(%q) error = %v", actor, err)
		}
		if len(warnings) != m.corruptByDir[actor] {
			t.Fatalf("Pending(%q) corrupt warnings = %d, want %d (%v)", actor, len(warnings), m.corruptByDir[actor], warnings)
		}
		wantMap := m.pendingModel[actor]
		if len(got) != len(wantMap) {
			t.Fatalf("Pending(%q) count = %d, want %d", actor, len(got), len(wantMap))
		}
		for i, entry := range got {
			want, ok := wantMap[entry.Subject.URI]
			if !ok {
				t.Fatalf("unexpected pending entry %q for %q", entry.Subject.URI, actor)
			}
			if entry.Subject.CID != want.cid || entry.Change != want.change || entry.Rkey != want.rkey {
				t.Fatalf("pending entry mismatch: got %+v, want %+v", entry, want)
			}
			if i > 0 && got[i-1].Rkey > entry.Rkey {
				t.Fatalf("Pending entries not sorted by rkey: %q > %q", got[i-1].Rkey, entry.Rkey)
			}
		}
	}

	totalPending := 0
	for _, mActor := range m.pendingModel {
		totalPending += len(mActor)
	}
	if totalPending+len(m.submitted) != m.seq {
		t.Fatalf("attestation conservation violated: pending(%d)+submitted(%d) != total(%d)", totalPending, len(m.submitted), m.seq)
	}
	if len(m.putter.calls) != len(m.submitted) {
		t.Fatalf("PDS PutRecord call count=%d, want %d (duplicate or missing submit)", len(m.putter.calls), len(m.submitted))
	}
}

func TestAttestationQueueStateMachine(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		var sm attestationStateMachine
		sm.init(t.TempDir())
		rt.Repeat(rapid.StateMachineActions(&sm))
	})
}

func TestAttestationQueueValidationAndBatchCap(t *testing.T) {
	q := tangledclient.NewAttestationQueue(t.TempDir(), func() time.Time { return time.Unix(1700000000, 0).UTC() })
	putter := &faultPutter{failNext: true}
	const validURI = "at://did:plc:repo11111111111111111111/org.tangled.feed.comment/r1"

	if err := q.QueueAndSubmit(context.Background(), putter, "not-a-did", validURI, validTestCID, ""); err == nil {
		t.Fatal("expected invalid actor DID to be rejected")
	}
	if _, _, err := q.Pending("not-a-did"); err == nil {
		t.Fatal("expected Pending to reject invalid actor DID")
	}

	const actor = "did:plc:bot111111111111111111111"
	for i := 0; i < 3; i++ {
		uri := fmt.Sprintf("at://did:plc:repo11111111111111111111/org.tangled.feed.comment/r%d", i)
		_ = q.QueueAndSubmit(context.Background(), putter, actor, uri, validTestCID, "chg")
	}
	putter.failNext = false
	retried, remaining, warnings, err := q.RetryPendingBatch(context.Background(), putter, actor, 2)
	if err != nil {
		t.Fatalf("RetryPendingBatch error: %v", err)
	}
	if retried != 2 || remaining != 1 || len(warnings) != 0 {
		t.Fatalf("RetryPendingBatch = (retried=%d remaining=%d warnings=%v), want (2, 1, [])", retried, remaining, warnings)
	}
}
