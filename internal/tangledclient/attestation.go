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

	"github.com/alyraffauf/thimble/internal/atomicfile"
	"github.com/alyraffauf/thimble/internal/atpauth"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// AttestationCollection is the ATProto collection storing Tangled write
// attestations on the author's PDS.
const AttestationCollection = "org.tangled.graph.attestation"

const maxAttestationFileBytes = 64 << 10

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

// QueueAndSubmit persists a pending attestation (when baseDir is configured),
// submits it to the actor's PDS, and removes the pending file on success.
func (q *AttestationQueue) QueueAndSubmit(ctx context.Context, putter RecordPutter, actorDID, uri, cid, change string) error {
	if _, err := syntax.ParseDID(strings.TrimSpace(actorDID)); err != nil {
		return fmt.Errorf("invalid attestation actor DID %q: %w", actorDID, err)
	}
	if _, err := syntax.ParseATURI(uri); err != nil {
		return fmt.Errorf("invalid attestation subject uri %q: %w", uri, err)
	}
	if _, err := syntax.ParseCID(cid); err != nil {
		return fmt.Errorf("invalid attestation subject cid %q: %w", cid, err)
	}

	ts := q.now().UTC()
	rkey, err := newTIDAt(ts)
	if err != nil {
		return fmt.Errorf("generate attestation TID: %w", err)
	}
	entry := AttestationEntry{
		Rkey:      rkey,
		Subject:   AttestationSubject{URI: uri, CID: cid},
		Change:    change,
		CreatedAt: ts.Format(time.RFC3339),
	}

	var pendingPath string
	if q.baseDir != "" {
		if pendingPath, err = q.persistPending(actorDID, entry); err != nil {
			return err
		}
	}
	return submitAttestation(ctx, putter, actorDID, entry, pendingPath)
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
func (q *AttestationQueue) RetryPending(ctx context.Context, putter RecordPutter, actorDID string) (retried int, remaining int, warnings []string, err error) {
	return q.RetryPendingBatch(ctx, putter, actorDID, 0)
}

// RetryPendingBatch submits up to maxItems queued attestations for actorDID
// (unlimited when maxItems <= 0), stopping early if ctx is canceled.
func (q *AttestationQueue) RetryPendingBatch(ctx context.Context, putter RecordPutter, actorDID string, maxItems int) (retried int, remaining int, warnings []string, err error) {
	items, warnings, err := q.Pending(actorDID)
	if err != nil {
		return 0, 0, warnings, err
	}
	remaining = len(items) + len(warnings)
	attempted := 0
	for _, entry := range items {
		if maxItems > 0 && attempted >= maxItems {
			break
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return retried, remaining, warnings, ctxErr
		}
		attempted++
		if submitErr := submitAttestation(ctx, putter, actorDID, entry, q.pendingPath(actorDID, entry.Rkey)); submitErr != nil {
			warnings = append(warnings, fmt.Sprintf("%s: %v", entry.Subject.URI, submitErr))
			continue
		}
		retried++
		remaining--
	}
	return retried, remaining, warnings, nil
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
	dir := q.actorDir(actorDID)
	if err := atomicfile.MkdirAllSync(dir, 0o700); err != nil {
		return "", fmt.Errorf("create attestation directory: %w", err)
	}
	encoded, err := json.Marshal(entry)
	if err != nil {
		return "", fmt.Errorf("marshal attestation entry: %w", err)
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
	f, err := os.Open(path)
	if err != nil {
		return entry, err
	}
	defer f.Close()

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
