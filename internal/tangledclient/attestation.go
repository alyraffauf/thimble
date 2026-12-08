package tangledclient

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bluesky-social/indigo/atproto/syntax"

	"github.com/alyraffauf/thimble/internal/atomicfile"
	"github.com/alyraffauf/thimble/internal/atpauth"
)

// AttestationCollection is the ATProto collection storing Tangled write
// attestations on the author's PDS.
const AttestationCollection = "org.tangled.graph.attestation"

const (
	// maxAttestationFileBytes bounds one persisted queue entry; Pending and
	// RetryPendingBatch refuse to read larger files.
	maxAttestationFileBytes = 64 << 10
	// maxAttestationChangeBytes bounds the knot change string a queue entry
	// may carry. Knot change identifiers are short revision strings, so
	// anything larger is not persisted (the direct submit is still tried).
	maxAttestationChangeBytes = 16 << 10
	// retryCursorFileName stores the last pending file a bounded retry batch
	// processed, so persistent failures cannot starve later entries.
	retryCursorFileName = "retry-cursor"
	maxRetryCursorBytes = 1 << 10
)

// ErrAttestationQueued indicates the attestation submit failed but the entry
// is durably queued and will be replayed by RetryPending.
var ErrAttestationQueued = errors.New("attestation submit failed; queued for retry")

// ErrAttestationNotQueued indicates the attestation was not submitted and is
// not on disk for retry (invalid input, no queue directory, an entry too large
// to persist, or a persistence failure).
var ErrAttestationNotQueued = errors.New("attestation not submitted and not queued for retry")

var errAttestationTooLarge = errors.New("attestation entry too large to queue")

// RecordPutter writes records to an actor's PDS.
type RecordPutter interface {
	PutRecord(ctx context.Context, input atpauth.PutRecordInput) error
}

// AttestationSubject identifies the knot record being attested.
type AttestationSubject struct {
	URI string `json:"uri"`
	CID string `json:"cid"`
}

// AttestationEntry represents one queued or submitted write attestation.
type AttestationEntry struct {
	Rkey      string             `json:"rkey"`
	Subject   AttestationSubject `json:"subject"`
	Change    string             `json:"change,omitempty"`
	CreatedAt string             `json:"createdAt"`
}

// AttestationQueue durably queues Tangled PDS attestations in thimble's own
// state directory before submitting them, so transient PDS failures can be
// retried without losing provenance.
type AttestationQueue struct {
	baseDir string
	now     func() time.Time
}

// NewAttestationQueue creates an AttestationQueue rooted at baseDir.
// If baseDir is empty, QueueAndSubmit submits directly without disk persistence.
func NewAttestationQueue(baseDir string, now func() time.Time) *AttestationQueue {
	if now == nil {
		now = time.Now
	}
	return &AttestationQueue{
		baseDir: strings.TrimSpace(baseDir),
		now:     now,
	}
}

// QueueAndSubmit persists a pending attestation (when baseDir is configured
// and the entry fits the queue's size limits), submits it to the actor's PDS,
// and removes the pending file on success. The submit is attempted even when
// the entry could not be queued. A failed submit returns an error wrapping
// ErrAttestationQueued when the entry is on disk for retry, and
// ErrAttestationNotQueued otherwise.
func (q *AttestationQueue) QueueAndSubmit(ctx context.Context, putter RecordPutter, actorDID, uri, cid, change string) error {
	if _, err := syntax.ParseDID(strings.TrimSpace(actorDID)); err != nil {
		return fmt.Errorf("%w: invalid attestation actor DID %q: %w", ErrAttestationNotQueued, actorDID, err)
	}
	if _, err := syntax.ParseATURI(uri); err != nil {
		return fmt.Errorf("%w: invalid attestation subject uri %q: %w", ErrAttestationNotQueued, uri, err)
	}
	if _, err := syntax.ParseCID(cid); err != nil {
		return fmt.Errorf("%w: invalid attestation subject cid %q: %w", ErrAttestationNotQueued, cid, err)
	}

	ts := q.now().UTC()
	rkey, err := newTIDAt(ts)
	if err != nil {
		return fmt.Errorf("%w: generate attestation TID: %w", ErrAttestationNotQueued, err)
	}
	entry := AttestationEntry{
		Rkey:      rkey,
		Subject:   AttestationSubject{URI: uri, CID: cid},
		Change:    change,
		CreatedAt: ts.Format(time.RFC3339),
	}

	var (
		pendingPath string
		queueErr    = errors.New("attestation queue has no state directory")
	)
	if q.baseDir != "" {
		pendingPath, queueErr = q.persistPending(actorDID, entry)
	}
	submitErr := submitAttestation(ctx, putter, actorDID, entry, pendingPath)
	switch {
	case submitErr == nil:
		return nil
	case pendingPath != "":
		return fmt.Errorf("%w: %w", ErrAttestationQueued, submitErr)
	default:
		return fmt.Errorf("%w: %w (queue: %s)", ErrAttestationNotQueued, submitErr, queueErr.Error())
	}
}

// Pending returns valid queued attestations for actorDID plus warnings for any
// corrupted files left untouched on disk.
func (q *AttestationQueue) Pending(actorDID string) ([]AttestationEntry, []string, error) {
	if q.baseDir == "" {
		return nil, nil, nil
	}
	if _, err := syntax.ParseDID(strings.TrimSpace(actorDID)); err != nil {
		return nil, nil, fmt.Errorf("invalid attestation actor DID %q: %w", actorDID, err)
	}
	dir := q.actorDir(actorDID)
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}

	items := make([]AttestationEntry, 0, len(files))
	var warnings []string
	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, file.Name())
		entry, err := readPendingAttestation(path)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("skipped unreadable pending attestation %s: %v", path, err))
			continue
		}
		items = append(items, entry)
	}
	slices.SortFunc(items, func(a, b AttestationEntry) int { return strings.Compare(a.Rkey, b.Rkey) })
	return items, warnings, nil
}

// RetryPending attempts to submit every valid queued attestation for actorDID.
func (q *AttestationQueue) RetryPending(ctx context.Context, putter RecordPutter, actorDID string) (retried, remaining int, warnings []string, err error) {
	return q.RetryPendingBatch(ctx, putter, actorDID, 0)
}

// RetryPendingBatch processes up to maxItems queued files for actorDID
// (unlimited when maxItems <= 0), stopping early if ctx is canceled. Files are
// listed cheaply and decoded one at a time. Each batch resumes after the last
// file the previous batch processed (wrapping around), so entries that fail
// persistently cannot starve the rest of the queue. Unreadable files count
// toward maxItems and are reported in warnings. remaining counts queued files
// still on disk.
func (q *AttestationQueue) RetryPendingBatch(ctx context.Context, putter RecordPutter, actorDID string, maxItems int) (retried, remaining int, warnings []string, err error) {
	if q.baseDir == "" {
		return 0, 0, nil, nil
	}
	if _, parseErr := syntax.ParseDID(strings.TrimSpace(actorDID)); parseErr != nil {
		return 0, 0, nil, fmt.Errorf("invalid attestation actor DID %q: %w", actorDID, parseErr)
	}
	dir := q.actorDir(actorDID)
	names, err := pendingFileNames(dir)
	if err != nil {
		return 0, 0, nil, err
	}
	remaining = len(names)
	if remaining == 0 {
		return 0, 0, nil, nil
	}

	lastProcessed := ""
	defer func() {
		if lastProcessed == "" {
			return
		}
		if werr := atomicfile.Write(filepath.Join(dir, retryCursorFileName), []byte(lastProcessed), 0o600); werr != nil {
			warnings = append(warnings, fmt.Sprintf("save attestation retry cursor: %v", werr))
		}
	}()

	processed := 0
	for _, name := range rotateAfter(names, readRetryCursor(dir)) {
		if maxItems > 0 && processed >= maxItems {
			break
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return retried, remaining, warnings, ctxErr
		}
		processed++
		lastProcessed = name
		path := filepath.Join(dir, name)
		entry, readErr := readPendingAttestation(path)
		if readErr != nil {
			if errors.Is(readErr, os.ErrNotExist) {
				remaining--
				continue
			}
			warnings = append(warnings, fmt.Sprintf("skipped unreadable pending attestation %s: %v", path, readErr))
			continue
		}
		if submitErr := submitAttestation(ctx, putter, actorDID, entry, path); submitErr != nil {
			warnings = append(warnings, fmt.Sprintf("%s: %v", entry.Subject.URI, submitErr))
			continue
		}
		retried++
		remaining--
	}
	return retried, remaining, warnings, nil
}

// pendingFileNames lists queued *.json file names in dir in ascending order
// without opening them.
func pendingFileNames(dir string) ([]string, error) {
	files, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(files))
	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		names = append(names, file.Name())
	}
	slices.Sort(names)
	return names, nil
}

// readRetryCursor returns the last file name a retry batch processed, or ""
// when no valid cursor is stored.
func readRetryCursor(dir string) string {
	f, err := os.Open(filepath.Join(dir, retryCursorFileName)) //nolint:gosec // dir is derived from AttestationQueue.baseDir and a SHA-256 hashed DID
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	raw, err := io.ReadAll(io.LimitReader(f, maxRetryCursorBytes+1))
	if err != nil || len(raw) > maxRetryCursorBytes {
		return ""
	}
	return string(raw)
}

// rotateAfter returns sorted names reordered to start at the first name
// strictly after cursor, wrapping around to the beginning.
func rotateAfter(names []string, cursor string) []string {
	if cursor == "" {
		return names
	}
	idx, found := slices.BinarySearch(names, cursor)
	if found {
		idx++
	}
	return append(slices.Clone(names[idx:]), names[:idx]...)
}

func (q *AttestationQueue) actorDir(actorDID string) string {
	return filepath.Join(q.baseDir, hashDID(actorDID))
}

func (q *AttestationQueue) pendingPath(actorDID, rkey string) string {
	return filepath.Join(q.actorDir(actorDID), pendingFileName(rkey))
}

func pendingFileName(rkey string) string {
	return rkey + ".json"
}

func hashDID(did string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(did)))
	return hex.EncodeToString(sum[:16])
}

func newTIDAt(ts time.Time) (string, error) {
	var clock [2]byte
	if _, err := rand.Read(clock[:]); err != nil {
		return "", err
	}
	clockID := uint(clock[0])<<2 | uint(clock[1]&3)
	return string(syntax.NewTID(ts.UnixMicro(), clockID)), nil
}

// NewRecordKey generates a fresh ATProto TID record key suitable for
// caller-assigned idempotent createRecord calls.
func NewRecordKey(now func() time.Time) (string, error) {
	if now == nil {
		now = time.Now
	}
	return newTIDAt(now().UTC())
}

func (q *AttestationQueue) persistPending(actorDID string, entry AttestationEntry) (string, error) {
	if len(entry.Change) > maxAttestationChangeBytes {
		return "", fmt.Errorf("%w: change is %d bytes (limit %d)", errAttestationTooLarge, len(entry.Change), maxAttestationChangeBytes)
	}
	encoded, err := json.Marshal(entry)
	if err != nil {
		return "", fmt.Errorf("marshal attestation entry: %w", err)
	}
	// Never persist an entry Pending/RetryPending would refuse to read back.
	if len(encoded) > maxAttestationFileBytes {
		return "", fmt.Errorf("%w: encoded entry is %d bytes (limit %d)", errAttestationTooLarge, len(encoded), maxAttestationFileBytes)
	}
	dir := q.actorDir(actorDID)
	if err := atomicfile.MkdirAllSync(dir, 0o700); err != nil {
		return "", fmt.Errorf("create attestation directory: %w", err)
	}
	path := q.pendingPath(actorDID, entry.Rkey)
	if err := atomicfile.CreateExclusive(path, encoded, 0o600); err != nil {
		return "", fmt.Errorf("persist pending attestation: %w", err)
	}
	return path, nil
}

func submitAttestation(ctx context.Context, putter RecordPutter, actorDID string, entry AttestationEntry, pendingPath string) error {
	record := map[string]any{
		"$type":     AttestationCollection,
		"subject":   entry.Subject,
		"createdAt": entry.CreatedAt,
	}
	if entry.Change != "" {
		record["change"] = entry.Change
	}
	err := putter.PutRecord(ctx, atpauth.PutRecordInput{
		Repo:       actorDID,
		Collection: AttestationCollection,
		Rkey:       entry.Rkey,
		Record:     record,
	})
	if err != nil {
		return err
	}
	if pendingPath != "" {
		if rmErr := os.Remove(pendingPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return rmErr
		}
	}
	return nil
}

func readPendingAttestation(path string) (AttestationEntry, error) {
	var entry AttestationEntry
	f, err := os.Open(path) //nolint:gosec // path is a pending attestation file within AttestationQueue's actor directory
	if err != nil {
		return entry, err
	}
	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(io.LimitReader(f, maxAttestationFileBytes+1))
	if err != nil {
		return entry, err
	}
	if len(raw) > maxAttestationFileBytes {
		return entry, fmt.Errorf("attestation file exceeds %d bytes", maxAttestationFileBytes)
	}
	if err := json.Unmarshal(raw, &entry); err != nil {
		return entry, err
	}
	if pendingFileName(entry.Rkey) != filepath.Base(path) {
		return entry, fmt.Errorf("record key %q does not match filename", entry.Rkey)
	}
	if _, err := syntax.ParseTID(entry.Rkey); err != nil {
		return entry, err
	}
	if _, err := syntax.ParseATURI(entry.Subject.URI); err != nil {
		return entry, err
	}
	if _, err := syntax.ParseCID(entry.Subject.CID); err != nil {
		return entry, err
	}
	return entry, nil
}
