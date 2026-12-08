package tangledclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluesky-social/indigo/atproto/atclient"
	"github.com/bluesky-social/indigo/atproto/identity"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/ipfs/go-cid"
	"pgregory.net/rapid"

	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/alyraffauf/thimble/internal/knot"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/xrpcclient"
)

// --- Independent generators ---

func makeValidCID(seed []byte) string {
	pref := cid.Prefix{
		Version:  1,
		Codec:    cid.DagCBOR,
		MhType:   0x12,
		MhLength: -1,
	}
	c, err := pref.Sum(seed)
	if err != nil {
		panic(err)
	}
	return c.String()
}

const (
	plcChars     = "abcdefghijklmnopqrstuvwxyz234567"
	tidChars     = "234567abcdefghijklmnopqrstuvwxyz"
	tidHeadChars = "234567abcdefghij"
)

func genPLCDID(t *rapid.T, label string) string {
	var b strings.Builder
	b.WriteString("did:plc:")
	for range 24 {
		b.WriteByte(plcChars[rapid.IntRange(0, len(plcChars)-1).Draw(t, label+"_c")])
	}
	return b.String()
}

func genTIDStr(t *rapid.T, label string) string {
	var b strings.Builder
	b.WriteByte(tidHeadChars[rapid.IntRange(0, len(tidHeadChars)-1).Draw(t, label+"_h")])
	for range 12 {
		b.WriteByte(tidChars[rapid.IntRange(0, len(tidChars)-1).Draw(t, label+"_c")])
	}
	return b.String()
}

// --- Fault-injecting RecordPutter for AttestationQueue state machine ---

// errCommitThenFail makes faultPutter store the record (the PDS committed it)
// and then report failure (the acknowledgement was lost).
var errCommitThenFail = errors.New("PDS committed record but acknowledgement was lost")

type faultPutter struct {
	mu            sync.Mutex
	failNext      func(callIdx int, in atpauth.PutRecordInput) error
	calls         []atpauth.PutRecordInput
	successCounts map[string]int            // actorDID + "/" + rkey -> acknowledged successful puts
	store         map[string]map[string]any // actorDID + "/" + rkey -> stored record (JSON-normalized)
}

func newFaultPutter() *faultPutter {
	return &faultPutter{
		successCounts: make(map[string]int),
		store:         make(map[string]map[string]any),
	}
}

func normalizeJSON(v any) map[string]any {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		panic(err)
	}
	return out
}

func (p *faultPutter) PutRecord(ctx context.Context, input atpauth.PutRecordInput) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	idx := len(p.calls)
	p.calls = append(p.calls, input)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	key := input.Repo + "/" + input.Rkey
	if p.failNext != nil {
		if err := p.failNext(idx, input); err != nil {
			if errors.Is(err, errCommitThenFail) {
				p.store[key] = normalizeJSON(input.Record)
			}
			return err
		}
	}
	p.store[key] = normalizeJSON(input.Record)
	p.successCounts[key]++
	return nil
}

// refAttestationRecord is the independently written wire payload for entry.
func refAttestationRecord(entry AttestationEntry) map[string]any {
	rec := map[string]any{
		"$type":     "org.tangled.graph.attestation",
		"subject":   map[string]any{"uri": entry.Subject.URI, "cid": entry.Subject.CID},
		"createdAt": entry.CreatedAt,
	}
	if entry.Change != "" {
		rec["change"] = entry.Change
	}
	return rec
}

// refQueueable reports whether an entry fits the queue's documented limits:
// a change of at most 16 KiB and an encoded file of at most 64 KiB.
func refQueueable(entry AttestationEntry) bool {
	if len(entry.Change) > 16<<10 {
		return false
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return false
	}
	return len(raw) <= 64<<10
}

// --- Rapid StateMachine for AttestationQueue ---

type attestationQueueSM struct {
	baseDir   string
	actors    []string
	clock     time.Time
	queue     *AttestationQueue
	putter    *faultPutter
	corruptID int

	// Independent reference model per actorDID
	pending   map[string]map[string]AttestationEntry
	submitted map[string]map[string]AttestationEntry
	corrupted map[string]map[string]struct{}
	known     map[string]AttestationEntry // actor + "/" + rkey -> every entry ever generated
	cursor    map[string]string           // last file name processed by a retry batch
}

func (m *attestationQueueSM) init(baseDir string) {
	m.baseDir = baseDir
	m.actors = []string{
		"did:plc:actoraaaaaaaaaaaaaaaaaaa",
		"did:plc:actorbbbbbbbbbbbbbbbbbbb",
	}
	m.clock = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	m.putter = newFaultPutter()
	m.queue = NewAttestationQueue(m.baseDir, func() time.Time { return m.clock })
	m.pending = make(map[string]map[string]AttestationEntry)
	m.submitted = make(map[string]map[string]AttestationEntry)
	m.corrupted = make(map[string]map[string]struct{})
	m.known = make(map[string]AttestationEntry)
	m.cursor = make(map[string]string)
	for _, a := range m.actors {
		m.pending[a] = make(map[string]AttestationEntry)
		m.submitted[a] = make(map[string]AttestationEntry)
		m.corrupted[a] = make(map[string]struct{})
	}
}

func (m *attestationQueueSM) pickActor(t *rapid.T) string {
	return rapid.SampledFrom(m.actors).Draw(t, "actor")
}

func (m *attestationQueueSM) sortedPending(actor string) []AttestationEntry {
	out := make([]AttestationEntry, 0, len(m.pending[actor]))
	for _, e := range m.pending[actor] {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b AttestationEntry) int { return strings.Compare(a.Rkey, b.Rkey) })
	return out
}

func genChange(t *rapid.T) string {
	if rapid.IntRange(0, 3).Draw(t, "change_big") != 0 {
		return rapid.SampledFrom([]string{"", "chg-1", "chg-2"}).Draw(t, "change")
	}
	// Straddle the 16 KiB change cap and (with escape-heavy bytes) the 64 KiB file cap.
	n := rapid.SampledFrom([]int{16<<10 - 1, 16 << 10, 16<<10 + 1, 10850, 10950}).Draw(t, "change_len")
	ch := rapid.SampledFrom([]string{"a", "\x01", `"`}).Draw(t, "change_char")
	return strings.Repeat(ch, n)
}

func (m *attestationQueueSM) QueueAndSubmit(t *rapid.T) {
	actor := m.pickActor(t)
	// Advance clock by 1ms each submit so generated TIDs are strictly unique & monotonic.
	m.clock = m.clock.Add(time.Millisecond)
	uri := fmt.Sprintf("at://%s/org.tangled.feed.comment/%s", "did:plc:repoaaaaaaaaaaaaaaaaaaaa", genTIDStr(t, "subj_rk"))
	cidStr := makeValidCID(rapid.SliceOfN(rapid.Byte(), 1, 24).Draw(t, "cid_b"))
	change := genChange(t)
	failMode := rapid.IntRange(0, 2).Draw(t, "put_fail_mode") // 0 ok, 1 fail, 2 committed but ack lost

	startCalls := len(m.putter.calls)
	switch failMode {
	case 0:
		m.putter.failNext = nil
	case 1:
		m.putter.failNext = func(int, atpauth.PutRecordInput) error { return errors.New("transient PDS 503") }
	case 2:
		m.putter.failNext = func(int, atpauth.PutRecordInput) error { return errCommitThenFail }
	}

	err := m.queue.QueueAndSubmit(context.Background(), m.putter, actor, uri, cidStr, change)
	if len(m.putter.calls) != startCalls+1 {
		t.Fatalf("expected exactly 1 PutRecord call (direct submit is always attempted), got %d", len(m.putter.calls)-startCalls)
	}
	call := m.putter.calls[startCalls]
	if call.Repo != actor || call.Collection != AttestationCollection {
		t.Fatalf("unexpected PutRecord target: repo=%q col=%q", call.Repo, call.Collection)
	}
	if _, perr := syntax.ParseTID(call.Rkey); perr != nil {
		t.Fatalf("QueueAndSubmit generated invalid TID %q: %v", call.Rkey, perr)
	}

	entry := AttestationEntry{
		Rkey:      call.Rkey,
		Subject:   AttestationSubject{URI: uri, CID: cidStr},
		Change:    change,
		CreatedAt: m.clock.UTC().Format(time.RFC3339),
	}
	m.known[actor+"/"+entry.Rkey] = entry
	if got, want := normalizeJSON(call.Record), refAttestationRecord(entry); !reflect.DeepEqual(got, want) {
		t.Fatalf("QueueAndSubmit record payload mismatch:\n got: %v\nwant: %v", got, want)
	}

	if failMode == 0 {
		if err != nil {
			t.Fatalf("QueueAndSubmit unexpected error: %v", err)
		}
		m.submitted[actor][entry.Rkey] = entry
		return
	}
	if refQueueable(entry) {
		if !errors.Is(err, ErrAttestationQueued) || errors.Is(err, ErrAttestationNotQueued) {
			t.Fatalf("queueable entry failed submit: want ErrAttestationQueued, got %v", err)
		}
		m.pending[actor][entry.Rkey] = entry
		return
	}
	if !errors.Is(err, ErrAttestationNotQueued) || errors.Is(err, ErrAttestationQueued) {
		t.Fatalf("oversized entry (change %d bytes) failed submit: want ErrAttestationNotQueued, got %v", len(change), err)
	}
}

func (m *attestationQueueSM) ListPending(t *rapid.T) {
	actor := m.pickActor(t)
	got, warnings, err := m.queue.Pending(actor)
	if err != nil {
		t.Fatalf("Pending(%s) error: %v", actor, err)
	}
	want := m.sortedPending(actor)
	if (len(got) != 0 || len(want) != 0) && !reflect.DeepEqual(got, want) {
		t.Fatalf("Pending(%s) mismatch:\n got: %+v\nwant: %+v", actor, got, want)
	}
	if len(warnings) != len(m.corrupted[actor]) {
		t.Fatalf("Pending(%s) warnings=%d want %d (%v)", actor, len(warnings), len(m.corrupted[actor]), warnings)
	}
}

func (m *attestationQueueSM) RetryPending(t *rapid.T) {
	m.runRetry(t, 0, true)
}

func (m *attestationQueueSM) RetryPendingBatch(t *rapid.T) {
	maxItems := rapid.SampledFrom([]int{-1, 0, 1, 2, 3, 5}).Draw(t, "max_items")
	m.runRetry(t, maxItems, false)
}

// refQueueFileNames lists the model's queued *.json files (pending entries
// plus corrupted files) in ascending order.
func (m *attestationQueueSM) refQueueFileNames(actor string) []string {
	var names []string
	for rkey := range m.pending[actor] {
		names = append(names, rkey+".json")
	}
	for name := range m.corrupted[actor] {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (m *attestationQueueSM) runRetry(t *rapid.T, maxItems int, useUnboundedMethod bool) {
	actor := m.pickActor(t)
	failMode := rapid.IntRange(0, 4).Draw(t, "retry_fail_mode")
	// 0: all succeed, 1: all fail, 2: fail odd calls, 3: cancel context after 1st call, 4: committed but ack lost
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	callBase := len(m.putter.calls)
	m.putter.failNext = func(absIdx int, in atpauth.PutRecordInput) error {
		rel := absIdx - callBase
		switch failMode {
		case 1:
			return errors.New("pds down")
		case 2:
			if rel%2 == 1 {
				return errors.New("intermittent error")
			}
		case 3:
			if rel == 0 {
				cancel()
			}
		case 4:
			return errCommitThenFail
		}
		return nil
	}

	var (
		retried   int
		remaining int
		warnings  []string
		err       error
	)
	if useUnboundedMethod {
		retried, remaining, warnings, err = m.queue.RetryPending(ctx, m.putter, actor)
	} else {
		retried, remaining, warnings, err = m.queue.RetryPendingBatch(ctx, m.putter, actor, maxItems)
	}

	// Simulate the exact model outcome: files are visited in name order
	// starting after the persisted cursor (wrapping around); every visited
	// file, readable or not, counts toward maxItems.
	names := m.refQueueFileNames(actor)
	start := 0
	if cur := m.cursor[actor]; cur != "" {
		for start < len(names) && names[start] <= cur {
			start++
		}
	}
	order := append(slices.Clone(names[start:]), names[:start]...)
	wantRemaining := len(names)
	wantRetried, wantWarnings, calls, processed := 0, 0, 0, 0
	var wantErr error
	var attemptedEntries []AttestationEntry
	canceled := false
	for _, name := range order {
		if !useUnboundedMethod && maxItems > 0 && processed >= maxItems {
			break
		}
		if canceled {
			wantErr = context.Canceled
			break
		}
		processed++
		m.cursor[actor] = name
		if _, bad := m.corrupted[actor][name]; bad {
			wantWarnings++
			continue
		}
		entry := m.pending[actor][strings.TrimSuffix(name, ".json")]
		attemptedEntries = append(attemptedEntries, entry)
		var failed bool
		switch failMode {
		case 1, 4:
			failed = true
		case 2:
			failed = calls%2 == 1
		case 3:
			canceled = calls == 0
		}
		calls++
		if failed {
			wantWarnings++
			continue
		}
		delete(m.pending[actor], entry.Rkey)
		m.submitted[actor][entry.Rkey] = entry
		wantRetried++
		wantRemaining--
	}

	if !errors.Is(err, wantErr) {
		t.Fatalf("retry err=%v want %v (failMode=%d maxItems=%d)", err, wantErr, failMode, maxItems)
	}
	if retried != wantRetried {
		t.Fatalf("retried=%d want %d", retried, wantRetried)
	}
	if remaining != wantRemaining {
		t.Fatalf("remaining=%d want %d", remaining, wantRemaining)
	}
	if len(warnings) != wantWarnings {
		t.Fatalf("warnings=%d want %d (%v)", len(warnings), wantWarnings, warnings)
	}
	if len(m.putter.calls)-callBase != len(attemptedEntries) {
		t.Fatalf("putter calls=%d want %d", len(m.putter.calls)-callBase, len(attemptedEntries))
	}
	// Every replayed call carries the original rkey and exact original payload.
	for i, orig := range attemptedEntries {
		gotCall := m.putter.calls[callBase+i]
		if gotCall.Rkey != orig.Rkey || gotCall.Repo != actor || gotCall.Collection != AttestationCollection {
			t.Fatalf("retry call %d mismatched original entry: call=%+v orig=%+v", i, gotCall, orig)
		}
		if got, want := normalizeJSON(gotCall.Record), refAttestationRecord(orig); !reflect.DeepEqual(got, want) {
			t.Fatalf("retry call %d payload mismatch:\n got: %v\nwant: %v", i, got, want)
		}
	}
}

func (m *attestationQueueSM) Reopen(t *rapid.T) {
	// Simulate process restart / crash recovery by creating a brand new AttestationQueue on baseDir.
	m.queue = NewAttestationQueue(m.baseDir, func() time.Time { return m.clock })
}

func (m *attestationQueueSM) InjectCorruptedFile(t *rapid.T) {
	actor := m.pickActor(t)
	dir := m.queue.actorDir(actor)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir actorDir: %v", err)
	}
	m.corruptID++
	kind := rapid.IntRange(0, 7).Draw(t, "corrupt_kind")
	validTID := genTIDStr(t, "corrupt_tid")
	validURI := "at://did:plc:repoaaaaaaaaaaaaaaaaaaaa/org.tangled.feed.comment/" + validTID
	validCID := makeValidCID([]byte("corrupt-seed"))

	switch kind {
	case 0: // malformed JSON
		name := fmt.Sprintf("bad-json-%d.json", m.corruptID)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{not-json"), 0o600); err != nil {
			t.Fatal(err)
		}
		m.corrupted[actor][name] = struct{}{}
	case 1: // oversized > 64KiB
		name := fmt.Sprintf("oversized-%d.json", m.corruptID)
		big := make([]byte, maxAttestationFileBytes+1)
		for i := range big {
			big[i] = ' '
		}
		if err := os.WriteFile(filepath.Join(dir, name), big, 0o600); err != nil {
			t.Fatal(err)
		}
		m.corrupted[actor][name] = struct{}{}
	case 2: // filename does not match entry.Rkey
		name := fmt.Sprintf("mismatch-%d.json", m.corruptID)
		raw, err := json.Marshal(AttestationEntry{
			Rkey:      validTID,
			Subject:   AttestationSubject{URI: validURI, CID: validCID},
			CreatedAt: "2026-06-01T12:00:00Z",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		m.corrupted[actor][name] = struct{}{}
	case 3: // invalid TID (even matching filename)
		badKey := fmt.Sprintf("not-a-tid-%d", m.corruptID)
		name := badKey + ".json"
		raw, err := json.Marshal(AttestationEntry{
			Rkey:      badKey,
			Subject:   AttestationSubject{URI: validURI, CID: validCID},
			CreatedAt: "2026-06-01T12:00:00Z",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		m.corrupted[actor][name] = struct{}{}
	case 4: // invalid subject URI
		name := validTID + ".json"
		if _, exists := m.pending[actor][validTID]; exists {
			return
		}
		raw, err := json.Marshal(AttestationEntry{
			Rkey:      validTID,
			Subject:   AttestationSubject{URI: "https://not-an-aturi", CID: validCID},
			CreatedAt: "2026-06-01T12:00:00Z",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		m.corrupted[actor][name] = struct{}{}
	case 5: // invalid subject CID
		name := validTID + ".json"
		if _, exists := m.pending[actor][validTID]; exists {
			return
		}
		raw, err := json.Marshal(AttestationEntry{
			Rkey:      validTID,
			Subject:   AttestationSubject{URI: validURI, CID: "bad!cid"},
			CreatedAt: "2026-06-01T12:00:00Z",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		m.corrupted[actor][name] = struct{}{}
	case 6: // non-.json file -> must be ignored without warning
		name := fmt.Sprintf("scratch-%d.tmp", m.corruptID)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("temp"), 0o600); err != nil {
			t.Fatal(err)
		}
	case 7: // subdirectory named *.json -> must be ignored without warning
		name := fmt.Sprintf("subdir-%d.json", m.corruptID)
		if err := os.MkdirAll(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

func (m *attestationQueueSM) Check(t *rapid.T) {
	m.putter.mu.Lock()
	// 1. No attestation is ever acknowledged twice, and the PDS holds exactly
	// one logical record per (repo, rkey) whose payload equals the original
	// entry, even after ack-lost replays.
	for key, cnt := range m.putter.successCounts {
		if cnt > 1 {
			m.putter.mu.Unlock()
			t.Fatalf("duplicate successful submission for %s (count=%d)", key, cnt)
		}
	}
	for key, rec := range m.putter.store {
		entry, ok := m.known[key]
		if !ok {
			m.putter.mu.Unlock()
			t.Fatalf("PDS holds record %s that the model never generated", key)
		}
		if want := refAttestationRecord(entry); !reflect.DeepEqual(rec, want) {
			m.putter.mu.Unlock()
			t.Fatalf("PDS record %s payload drifted:\n got: %v\nwant: %v", key, rec, want)
		}
	}
	for actor, entries := range m.submitted {
		for rkey := range entries {
			if _, ok := m.putter.store[actor+"/"+rkey]; !ok {
				m.putter.mu.Unlock()
				t.Fatalf("submitted attestation %s/%s missing from PDS", actor, rkey)
			}
		}
	}
	m.putter.mu.Unlock()

	// 2. Model equivalence invariant for every actor.
	for _, actor := range m.actors {
		got, warnings, err := m.queue.Pending(actor)
		if err != nil {
			t.Fatalf("Check Pending(%s) error: %v", actor, err)
		}
		want := m.sortedPending(actor)
		if len(got) != len(want) {
			t.Fatalf("Check Pending(%s) len=%d want %d", actor, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("Check Pending(%s)[%d] = %+v want %+v", actor, i, got[i], want[i])
			}
		}
		if len(warnings) != len(m.corrupted[actor]) {
			t.Fatalf("Check Pending(%s) warnings=%d want %d", actor, len(warnings), len(m.corrupted[actor]))
		}
		dir := m.queue.actorDir(actor)
		// 3. Corrupted files remain untouched on disk (never silently deleted).
		for name := range m.corrupted[actor] {
			if _, statErr := os.Stat(filepath.Join(dir, name)); statErr != nil {
				t.Fatalf("corrupted file %s was unexpectedly removed or inaccessible: %v", name, statErr)
			}
		}
		// 4. Every file the queue itself persisted can be read back.
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			if _, bad := m.corrupted[actor][f.Name()]; bad {
				continue
			}
			if _, rerr := readPendingAttestation(filepath.Join(dir, f.Name())); rerr != nil {
				t.Fatalf("queue persisted unreadable file %s: %v", f.Name(), rerr)
			}
		}
	}
}

func TestStateMachineAttestationQueue(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(rt *rapid.T) {
		dir := t.TempDir()

		sm := &attestationQueueSM{}
		sm.init(dir)
		rt.Repeat(rapid.StateMachineActions(sm))
	})
}

func TestPropAttestationQueueInputValidationAndMemoryMode(t *testing.T) {
	t.Parallel()
	rapid.Check(t, func(t *rapid.T) {
		q := NewAttestationQueue("", nil) // empty baseDir -> direct submit without disk persistence
		putter := newFaultPutter()
		validDID := genPLCDID(t, "v_did")
		validURI := fmt.Sprintf("at://%s/org.tangled.feed.comment/%s", validDID, genTIDStr(t, "v_rk"))
		validCID := makeValidCID([]byte("mem-mode"))

		if err := q.QueueAndSubmit(context.Background(), putter, validDID, validURI, validCID, "c1"); err != nil {
			t.Fatalf("memory mode QueueAndSubmit failed: %v", err)
		}
		items, warns, err := q.Pending(validDID)
		if err != nil || len(items) != 0 || len(warns) != 0 {
			t.Fatalf("memory mode Pending expected empty, got (%v, %v, %v)", items, warns, err)
		}

		// Invalid actor DID, invalid URI, or invalid CID must be rejected before calling putter.
		before := len(putter.calls)
		if err := q.QueueAndSubmit(context.Background(), putter, "not-a-did", validURI, validCID, ""); err == nil {
			t.Fatalf("expected error on invalid actor DID")
		}
		if err := q.QueueAndSubmit(context.Background(), putter, validDID, "https://bad", validCID, ""); err == nil {
			t.Fatalf("expected error on invalid subject URI")
		}
		if err := q.QueueAndSubmit(context.Background(), putter, validDID, validURI, "bad!cid", ""); err == nil {
			t.Fatalf("expected error on invalid subject CID")
		}
		if len(putter.calls) != before {
			t.Fatalf("invalid inputs should never invoke RecordPutter")
		}
	})
}

func FuzzParseAttestationQueueFile(f *testing.F) {
	validTID := "3k2yihcrp6f2c"
	validCID := makeValidCID([]byte("fuzz-seed"))
	validJSON, err := json.Marshal(AttestationEntry{
		Rkey:      validTID,
		Subject:   AttestationSubject{URI: "at://did:plc:abcdefghijklmnopqrstuvwx/org.tangled.feed.comment/" + validTID, CID: validCID},
		Change:    "chg",
		CreatedAt: "2026-06-01T12:00:00Z",
	})
	if err != nil {
		f.Fatal(err)
	}
	f.Add(validTID+".json", validJSON)
	f.Add("wrong.json", validJSON)
	f.Add(validTID+".json", []byte("{invalid"))
	f.Add(validTID+".json", []byte("{}"))
	f.Add("bad.json", make([]byte, maxAttestationFileBytes+1))
	// Entries straddling the file cap: exactly at, and one byte past, the limit.
	for _, size := range []int{maxAttestationFileBytes - 1, maxAttestationFileBytes, maxAttestationFileBytes + 1} {
		entry := AttestationEntry{Rkey: validTID, Subject: AttestationSubject{URI: "at://did:plc:abcdefghijklmnopqrstuvwx/org.tangled.feed.comment/" + validTID, CID: validCID}, CreatedAt: "2026-06-01T12:00:00Z"}
		base, baseErr := json.Marshal(entry)
		if baseErr != nil {
			f.Fatal(baseErr)
		}
		entry.Change = strings.Repeat("c", size-len(base)-len(`,"change":""`))
		raw, rawErr := json.Marshal(entry)
		if rawErr != nil {
			f.Fatal(rawErr)
		}
		f.Add(validTID+".json", raw)
	}

	dir := f.TempDir()
	var seq atomic.Uint64

	f.Fuzz(func(t *testing.T, rawName string, content []byte) {
		// Sanitize filename to a single path component inside dir so we test parsing, not path traversal.
		base := filepath.Base(strings.ReplaceAll(rawName, "\x00", ""))
		if base == "" || base == "." || base == ".." || strings.ContainsAny(base, `/\`) {
			base = "fuzz.json"
		}
		sub := filepath.Join(dir, fmt.Sprintf("case-%d", seq.Add(1)))
		if err := os.MkdirAll(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.RemoveAll(sub) }()
		path := filepath.Join(sub, base)
		if err := os.WriteFile(path, content, 0o600); err != nil {
			// Skip names rejected by the host OS filesystem (e.g. >255 bytes).
			return
		}

		entry, err := readPendingAttestation(path)
		if err != nil {
			return
		}
		// Post-conditions that MUST hold whenever readPendingAttestation accepts a file.
		if len(content) > maxAttestationFileBytes {
			t.Fatalf("accepted oversized file (%d bytes)", len(content))
		}
		if pendingFileName(entry.Rkey) != filepath.Base(path) {
			t.Fatalf("accepted mismatched rkey %q for file %q", entry.Rkey, filepath.Base(path))
		}
		if _, err := syntax.ParseTID(entry.Rkey); err != nil {
			t.Fatalf("accepted invalid TID %q: %v", entry.Rkey, err)
		}
		if _, err := syntax.ParseATURI(entry.Subject.URI); err != nil {
			t.Fatalf("accepted invalid AT-URI %q: %v", entry.Subject.URI, err)
		}
		if _, err := syntax.ParseCID(entry.Subject.CID); err != nil {
			t.Fatalf("accepted invalid CID %q: %v", entry.Subject.CID, err)
		}
	})
}

// --- Differential properties for queryWithKnotFallback, GetTicketView, GetPatch ---

type xrpcOutcome int32

const (
	outcomeOK xrpcOutcome = iota
	outcome404NotFound
	outcome400RecordNotFound
	outcome400BadRequest
	outcome400XRPCNotSupported
	outcome401Unauthorized
	outcome500ServerError
	outcomeInvalidJSON
)

func serveXRPCOutcome(w http.ResponseWriter, oc xrpcOutcome, okPayload []byte) {
	w.Header().Set("Content-Type", "application/json")
	switch oc {
	case outcomeOK:
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(okPayload)
	case outcome404NotFound:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"NotFound","message":"missing"}`))
	case outcome400RecordNotFound:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"RecordNotFound","message":"gone"}`))
	case outcome400BadRequest:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"InvalidRequest","message":"bad input"}`))
	case outcome400XRPCNotSupported:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"XRPCNotSupported","message":"unsupported"}`))
	case outcome401Unauthorized:
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"AuthMissing","message":"no auth"}`))
	case outcome500ServerError:
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"InternalServerError","message":"boom"}`))
	case outcomeInvalidJSON:
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{broken json`))
	}
}

func refOutcomeTriggersFallback(oc xrpcOutcome) bool {
	switch oc {
	case outcome404NotFound, outcome400XRPCNotSupported, outcome500ServerError:
		return true
	case outcomeOK, outcome400RecordNotFound, outcome400BadRequest, outcome401Unauthorized, outcomeInvalidJSON:
		return false
	default:
		return false
	}
}

func refOutcomeIsNotFound(oc xrpcOutcome) bool {
	return oc == outcome404NotFound || oc == outcome400RecordNotFound
}

func TestPropQueryWithKnotFallbackAndNotFoundMapping(t *testing.T) {
	t.Parallel()

	const repoDID = "did:plc:repoproptest000000000000"
	validCID := makeValidCID([]byte("patch-rec"))
	patchURI := fmt.Sprintf("at://%s/%s/3k2yihcrp6f2c", repoDID, lex.CollectionPatch)
	ticketURI := fmt.Sprintf("at://%s/%s/3k2yihcrp6f2c", repoDID, lex.CollectionTicket)

	patchRecordJSON, err := json.Marshal(map[string]any{
		"uri": patchURI,
		"cid": validCID,
		"value": map[string]any{
			"$type":     lex.CollectionPatch,
			"ticket":    "3k2yihcrp6f2c", // lexicon format: record-key, not an AT-URI
			"base":      map[string]any{"oid": "1111111111111111111111111111111111111111"},
			"head":      map[string]any{"oid": "2222222222222222222222222222222222222222"},
			"createdAt": "2026-06-01T12:00:00Z",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ticketViewJSON, err := json.Marshal(map[string]any{
		"uri":       ticketURI,
		"cid":       validCID,
		"createdAt": "2026-06-01T12:00:00Z",
		"state":     "open",
		"title":     map[string]any{"$type": "org.tangled.markup.markdown#inline", "text": "PR title"},
	})
	if err != nil {
		t.Fatal(err)
	}

	type fallbackFixture struct {
		bobbinOutcome atomic.Int32
		knotOutcome   atomic.Int32
		knotHits      atomic.Int64
		bobbinSrv     *httptest.Server
		knotSrv       *httptest.Server
	}
	newFixture := func(tb testing.TB) *fallbackFixture {
		tb.Helper()
		fx := &fallbackFixture{}
		fx.bobbinSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			oc := xrpcOutcome(fx.bobbinOutcome.Load())
			if strings.HasSuffix(r.URL.Path, "org.tangled.track.getTicketView") {
				serveXRPCOutcome(w, oc, ticketViewJSON)
				return
			}
			serveXRPCOutcome(w, oc, patchRecordJSON)
		}))
		tb.Cleanup(fx.bobbinSrv.Close)

		fx.knotSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			fx.knotHits.Add(1)
			oc := xrpcOutcome(fx.knotOutcome.Load())
			serveXRPCOutcome(w, oc, patchRecordJSON)
		}))
		tb.Cleanup(fx.knotSrv.Close)
		return fx
	}

	val, err := lex.NewValidator()
	if err != nil {
		t.Fatalf("lex.NewValidator: %v", err)
	}

	t.Run("QueryWithKnotFallback_and_GetPatch", func(t *testing.T) {
		t.Parallel()
		fx := newFixture(t)
		rapid.Check(t, func(t *rapid.T) {
			bOc := xrpcOutcome(rapid.Int32Range(int32(outcomeOK), int32(outcomeInvalidJSON)).Draw(t, "bobbin_oc"))
			kOc := xrpcOutcome(rapid.Int32Range(int32(outcomeOK), int32(outcomeInvalidJSON)).Draw(t, "knot_oc"))
			resolveMode := rapid.IntRange(0, 2).Draw(t, "resolve_mode") // 0: tangled_knot, 1: pds fallback, 2: missing DID

			fx.bobbinOutcome.Store(int32(bOc))
			fx.knotOutcome.Store(int32(kOc))

			dir := identity.NewMockDirectory()
			switch resolveMode {
			case 0:
				dir.Insert(identity.Identity{
					DID: syntax.DID(repoDID),
					Services: map[string]identity.ServiceEndpoint{
						"tangled_knot": {Type: "TangledKnot", URL: fx.knotSrv.URL},
					},
				})
			case 1:
				dir.Insert(identity.Identity{
					DID: syntax.DID(repoDID),
					Services: map[string]identity.ServiceEndpoint{
						"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: fx.knotSrv.URL},
					},
				})
			case 2:
				// DID not registered -> resolve fails
			}

			client, err := New(Options{
				AppViewURL:            fx.bobbinSrv.URL,
				Directory:             dir,
				Validator:             val,
				AllowInsecureLoopback: true,
			})
			if err != nil {
				t.Fatalf("New client: %v", err)
			}

			beforeHits := fx.knotHits.Load()
			patch, err := client.GetPatch(context.Background(), patchURI)
			afterHits := fx.knotHits.Load()

			wantFallback := refOutcomeTriggersFallback(bOc)
			wantKnotHit := wantFallback && resolveMode != 2

			if (afterHits-beforeHits > 0) != wantKnotHit {
				t.Fatalf("knot hit=%v want %v (bOc=%d resolveMode=%d)", afterHits-beforeHits > 0, wantKnotHit, bOc, resolveMode)
			}

			// Compute expected success and ErrRecordNotFound from independent oracle.
			var wantOK bool
			var wantNotFound bool
			switch {
			case bOc == outcomeOK:
				wantOK = true
			case !wantFallback:
				wantOK = false
				wantNotFound = refOutcomeIsNotFound(bOc)
			case resolveMode == 2:
				// Bobbin 404 MUST NEVER mask DID resolution failure!
				wantOK = false
				wantNotFound = false
			case kOc == outcomeOK:
				wantOK = true
			default:
				// Bobbin 404 MUST NEVER mask knot's error (500, 400 BadRequest, invalid JSON)!
				// Only knot's own 404 / RecordNotFound maps to ErrRecordNotFound.
				wantOK = false
				wantNotFound = refOutcomeIsNotFound(kOc)
			}

			if wantOK {
				if err != nil || patch == nil {
					t.Fatalf("GetPatch expected success (bOc=%d kOc=%d resolve=%d), got err=%v", bOc, kOc, resolveMode, err)
				}
				if patch.Ticket != "3k2yihcrp6f2c" || patch.Base == nil || patch.Base.Oid != "1111111111111111111111111111111111111111" ||
					patch.Head == nil || patch.Head.Oid != "2222222222222222222222222222222222222222" {
					t.Fatalf("GetPatch decoded wrong fields: %+v", patch)
				}
			} else {
				if err == nil {
					t.Fatalf("GetPatch expected error (bOc=%d kOc=%d resolve=%d), got nil", bOc, kOc, resolveMode)
				}
				if gotNF := errors.Is(err, ErrRecordNotFound); gotNF != wantNotFound {
					t.Fatalf("GetPatch ErrRecordNotFound=%v want %v (bOc=%d kOc=%d resolve=%d, err=%v)", gotNF, wantNotFound, bOc, kOc, resolveMode, err)
				}
			}
		})
	})

	t.Run("GetTicketView_NotFoundMapping", func(t *testing.T) {
		t.Parallel()
		fx := newFixture(t)
		client, err := New(Options{
			AppViewURL:            fx.bobbinSrv.URL,
			Directory:             identity.NewMockDirectory(),
			AllowInsecureLoopback: true,
		})
		if err != nil {
			t.Fatalf("New client: %v", err)
		}

		rapid.Check(t, func(t *rapid.T) {
			bOc := xrpcOutcome(rapid.Int32Range(int32(outcomeOK), int32(outcomeInvalidJSON)).Draw(t, "tv_oc"))
			fx.bobbinOutcome.Store(int32(bOc))

			view, err := client.GetTicketView(context.Background(), ticketURI)
			if bOc == outcomeOK {
				if err != nil || view == nil || view.Uri != ticketURI {
					t.Fatalf("GetTicketView 200 failed: view=%+v err=%v", view, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("GetTicketView oc=%d expected error", bOc)
			}
			wantNF := refOutcomeIsNotFound(bOc)
			if gotNF := errors.Is(err, ErrRecordNotFound); gotNF != wantNF {
				t.Fatalf("GetTicketView oc=%d ErrRecordNotFound=%v want %v (err=%v)", bOc, gotNF, wantNF, err)
			}
		})
	})

	t.Run("DirectQueryWithKnotFallbackInvariants", func(t *testing.T) {
		t.Parallel()
		fx := newFixture(t)
		dir := identity.NewMockDirectory()
		dir.Insert(identity.Identity{
			DID: syntax.DID(repoDID),
			Services: map[string]identity.ServiceEndpoint{
				"tangled_knot": {Type: "TangledKnot", URL: fx.knotSrv.URL},
			},
		})
		client, err := New(Options{
			AppViewURL:            fx.bobbinSrv.URL,
			Directory:             dir,
			AllowInsecureLoopback: true,
		})
		if err != nil {
			t.Fatalf("New client: %v", err)
		}

		rapid.Check(t, func(t *rapid.T) {
			caseKind := rapid.IntRange(0, 4).Draw(t, "direct_case")
			var calls int
			switch caseKind {
			case 0: // empty repoDID never falls back even on Bobbin 404/500
				_, err := queryWithKnotFallback(context.Background(), client, "", func(ac *xrpcclient.Client) (string, error) {
					calls++
					return "", &atclient.APIError{StatusCode: 404, Name: "NotFound"}
				})
				if calls != 1 || !isHTTPNotFound(err) {
					t.Fatalf("empty repoDID: calls=%d err=%v", calls, err)
				}
			case 1: // ErrResponseTooLarge never falls back
				_, err := queryWithKnotFallback(context.Background(), client, repoDID, func(ac *xrpcclient.Client) (string, error) {
					calls++
					return "", ErrResponseTooLarge
				})
				if calls != 1 || !errors.Is(err, ErrResponseTooLarge) {
					t.Fatalf("ErrResponseTooLarge: calls=%d err=%v", calls, err)
				}
			case 2: // canceled ctx never falls back
				cctx, cancel := context.WithCancel(context.Background())
				cancel()
				_, err := queryWithKnotFallback(cctx, client, repoDID, func(ac *xrpcclient.Client) (string, error) {
					calls++
					return "", &atclient.APIError{StatusCode: 503, Name: "Unavailable"}
				})
				if calls != 1 || err == nil {
					t.Fatalf("canceled ctx: calls=%d err=%v", calls, err)
				}
			case 3: // Bobbin 404 + knot 500 -> error must NOT satisfy isHTTPNotFound
				knotErr := &atclient.APIError{StatusCode: 500, Name: "InternalServerError"}
				_, err := queryWithKnotFallback(context.Background(), client, repoDID, func(ac *xrpcclient.Client) (string, error) {
					calls++
					if calls == 1 {
						return "", &atclient.APIError{StatusCode: 404, Name: "NotFound"}
					}
					return "", knotErr
				})
				if calls != 2 || isHTTPNotFound(err) {
					t.Fatalf("Bobbin 404 masked knot 500: calls=%d isNotFound=%v err=%v", calls, isHTTPNotFound(err), err)
				}
				var apiErr *atclient.APIError
				if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError {
					t.Fatalf("expected unwrapped knot 500 APIError, got %v", err)
				}
			case 4: // Bobbin 404 + knot transport error -> must NOT satisfy isHTTPNotFound
				transportErr := errors.New("connection reset by peer")
				_, err := queryWithKnotFallback(context.Background(), client, repoDID, func(ac *xrpcclient.Client) (string, error) {
					calls++
					if calls == 1 {
						return "", &atclient.APIError{StatusCode: 404, Name: "NotFound"}
					}
					return "", transportErr
				})
				if calls != 2 || isHTTPNotFound(err) || !errors.Is(err, transportErr) {
					t.Fatalf("Bobbin 404 masked knot transport err: calls=%d isNotFound=%v err=%v", calls, isHTTPNotFound(err), err)
				}
			}
		})
	})
}

// --- Post-2xx ValidateReceipt failures wrap ErrWriteOutcomeAmbiguous ---

func TestPropCommentPost2xxReceiptFailureWrapsAmbiguous(t *testing.T) {
	t.Parallel()

	const (
		botDID   = "did:plc:botwriteprop000000000000"
		ownerDID = "did:plc:ownerwriteprop0000000000"
		repoDID  = "did:plc:repowriteprop00000000000"
		repoSlug = "demo"
	)

	ticketRkey := "3k2yihcrp6f2c"
	ticketURI := fmt.Sprintf("at://%s/%s/%s", repoDID, lex.CollectionTicket, ticketRkey)
	ticketCID := makeValidCID([]byte("ticket-cid"))
	existingCommentRkey := "3k2yihcrp6f2d"
	existingCommentCID := makeValidCID([]byte("existing-comment"))
	validReceiptCID := makeValidCID([]byte("new-comment-cid"))

	type knotReceiptConfig struct {
		receipt knot.Receipt
	}
	var receiptCfg atomic.Pointer[knotReceiptConfig]
	receiptCfg.Store(&knotReceiptConfig{})
	var declValue atomic.Pointer[json.RawMessage]
	initDecl := json.RawMessage(fmt.Sprintf(`{"$type":%q,"repo":%q}`, lex.CollectionRepoDeclaration, repoDID))
	declValue.Store(&initDecl)

	// Fake PDS serving bot login, service auth, and owner repo declaration verification.
	pdsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "com.atproto.server.createSession"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"did":        botDID,
				"handle":     "bot.example.com",
				"accessJwt":  "access-jwt-test",
				"refreshJwt": "refresh-jwt-test",
			})
		case strings.HasSuffix(r.URL.Path, "com.atproto.server.getServiceAuth"):
			_ = json.NewEncoder(w).Encode(map[string]any{ //nolint:gosec // synthetic test fixture token from local fake PDS
				"token": "service-auth-jwt-test",
			})
		case strings.HasSuffix(r.URL.Path, "com.atproto.repo.getRecord"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uri":   fmt.Sprintf("at://%s/%s/%s", ownerDID, lex.CollectionRepoDeclaration, repoSlug),
				"cid":   makeValidCID([]byte("decl")),
				"value": *declValue.Load(),
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer pdsSrv.Close()

	// Fake Bobbin AppView serving repo lookup and awaitRecord.
	bobbinSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "org.tangled.repo.getRepoByRepoDid"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"uri": fmt.Sprintf("at://%s/%s/self", repoDID, lex.CollectionRepoManifest),
				"cid": makeValidCID([]byte("manifest")),
				"value": map[string]any{
					"$type": lex.CollectionRepoManifest,
					"declaration": map[string]any{
						"owner": ownerDID,
						"name":  repoSlug,
					},
					"createdAt": "2026-06-01T12:00:00Z",
				},
			})
		case strings.HasSuffix(r.URL.Path, "org.tangled.bobbin.awaitRecord"):
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "indexed"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer bobbinSrv.Close()

	// Fake origin Knot serving describeKnot, getRecord (for putRecord updates), and createRecord/putRecord returning generated receipts.
	knotSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "org.tangled.knot.describeKnot"):
			_ = json.NewEncoder(w).Encode(knot.Description{
				DID:          repoDID,
				Capabilities: []string{knot.CapabilitySocialWrites},
			})
		case strings.HasSuffix(r.URL.Path, "com.atproto.repo.getRecord"):
			_ = json.NewEncoder(w).Encode(knot.RecordView{
				URI: fmt.Sprintf("at://%s/%s/%s", repoDID, lex.CollectionComment, existingCommentRkey),
				CID: existingCommentCID,
				Value: json.RawMessage(fmt.Sprintf(
					`{"$type":%q,"subject":{"uri":%q,"cid":%q},"body":{"$type":"org.tangled.markup.markdown","text":"old"},"createdAt":"2026-06-01T12:00:00Z"}`,
					lex.CollectionComment, ticketURI, ticketCID,
				)),
			})
		case strings.HasSuffix(r.URL.Path, "com.atproto.repo.createRecord"),
			strings.HasSuffix(r.URL.Path, "com.atproto.repo.putRecord"):
			cfg := receiptCfg.Load()
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(cfg.receipt)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer knotSrv.Close()

	dir := identity.NewMockDirectory()
	dir.Insert(identity.Identity{
		DID:    syntax.DID(botDID),
		Handle: syntax.Handle("bot.example.com"),
		Services: map[string]identity.ServiceEndpoint{
			"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: pdsSrv.URL},
		},
	})
	dir.Insert(identity.Identity{
		DID:    syntax.DID(ownerDID),
		Handle: syntax.Handle("owner.example.com"),
		Services: map[string]identity.ServiceEndpoint{
			"atproto_pds": {Type: "AtprotoPersonalDataServer", URL: pdsSrv.URL},
		},
	})
	dir.Insert(identity.Identity{
		DID: syntax.DID(repoDID),
		Services: map[string]identity.ServiceEndpoint{
			"tangled_knot": {Type: "TangledKnot", URL: knotSrv.URL},
		},
	})

	stateDir := t.TempDir()
	authMgr, err := atpauth.NewSessionManager(atpauth.Options{
		Account:          botDID,
		PasswordProvider: func() (string, error) { return "app-password", nil },
		StateDir:         stateDir,
		Directory:        dir,
	})
	if err != nil {
		t.Fatalf("NewSessionManager: %v", err)
	}

	client, err := New(Options{
		AppViewURL:            bobbinSrv.URL,
		Directory:             dir,
		Auth:                  authMgr,
		AllowInsecureLoopback: true,
	})
	if err != nil {
		t.Fatalf("tangledclient.New: %v", err)
	}
	// Unconfirmed reconciliation keeps polling until its deadline; keep it short.
	client.reconcileTimeout = 30 * time.Millisecond
	client.reconcilePoll = 5 * time.Millisecond

	rapid.Check(t, func(t *rapid.T) {
		isUpdate := rapid.Bool().Draw(t, "is_update")
		corruption := rapid.IntRange(0, 7).Draw(t, "receipt_corruption")

		targetRkey := existingCommentRkey
		opts := CommentOptions{
			ExpectedRepoDID: repoDID,
			TicketURI:       ticketURI,
			TicketCID:       ticketCID,
		}
		if isUpdate {
			opts.UpdateRkey = existingCommentRkey
		} else {
			targetRkey = genTIDStr(t, "create_rk")
			opts.CreateRkey = targetRkey
		}

		validURI := fmt.Sprintf("at://%s/%s/%s", repoDID, lex.CollectionComment, targetRkey)
		var rec knot.Receipt
		switch corruption {
		case 0: // valid receipt -> must succeed
			rec = knot.Receipt{URI: validURI, CID: validReceiptCID}
		case 1: // empty URI
			rec = knot.Receipt{URI: "", CID: validReceiptCID}
		case 2: // empty CID
			rec = knot.Receipt{URI: validURI, CID: ""}
		case 3: // mismatched repo DID
			rec = knot.Receipt{URI: fmt.Sprintf("at://%s/%s/%s", ownerDID, lex.CollectionComment, targetRkey), CID: validReceiptCID}
		case 4: // mismatched collection
			rec = knot.Receipt{URI: fmt.Sprintf("at://%s/%s/%s", repoDID, lex.CollectionTicket, targetRkey), CID: validReceiptCID}
		case 5: // mismatched rkey
			otherRK := genTIDStr(t, "other_rk")
			for otherRK == targetRkey {
				otherRK = genTIDStr(t, "other_rk2")
			}
			rec = knot.Receipt{URI: fmt.Sprintf("at://%s/%s/%s", repoDID, lex.CollectionComment, otherRK), CID: validReceiptCID}
		case 6: // malformed AT-URI
			rec = knot.Receipt{URI: "https://not-at-uri", CID: validReceiptCID}
		case 7: // invalid CID
			rec = knot.Receipt{URI: validURI, CID: "bad!cid"}
		}

		receiptCfg.Store(&knotReceiptConfig{receipt: rec})

		// Only the declaration's exact "repo" key may vouch for the repository;
		// a case-variant alias must neither break nor satisfy verification.
		const otherDID = "did:plc:otherwriteprop0000000000"
		claimRepo, aliasRepo := repoDID, ""
		switch rapid.IntRange(0, 2).Draw(t, "decl_alias") {
		case 1:
			aliasRepo = otherDID
		case 2:
			claimRepo, aliasRepo = otherDID, repoDID
		}
		// The alias follows "repo" so last-key-wins decoding would pick it.
		decl := fmt.Sprintf(`{"$type":%q,"repo":%q`, lex.CollectionRepoDeclaration, claimRepo)
		if aliasRepo != "" {
			decl += fmt.Sprintf(`,%q:%q`, rapid.SampledFrom([]string{"REPO", "Repo", "rePO"}).Draw(t, "alias_key"), aliasRepo)
		}
		rawDecl := json.RawMessage(decl + "}")
		declValue.Store(&rawDecl)

		res, err := client.CommentOnPullRequest(context.Background(), repoDID, ticketRkey, "review body", opts)
		if claimRepo != repoDID {
			if err == nil || !strings.Contains(err.Error(), "owner declaration points to") {
				t.Fatalf("declaration with repo=%q alias=%q passed verification: %+v, %v", claimRepo, aliasRepo, res, err)
			}
			return
		}
		if corruption == 0 {
			if err != nil {
				t.Fatalf("valid receipt failed: %v", err)
			}
			if res.URI != validURI || res.CID != validReceiptCID || res.Rkey != targetRkey || res.Updated != isUpdate {
				t.Fatalf("unexpected CreatedRecordResult: %+v", res)
			}
		} else if !errors.Is(err, ErrWriteOutcomeAmbiguous) {
			t.Fatalf("post-2xx receipt corruption=%d (isUpdate=%v rec=%+v) MUST wrap ErrWriteOutcomeAmbiguous, got: %v", corruption, isUpdate, rec, err)
		}
	})
}
