package atpauth

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/alyraffauf/thimble/internal/atomicfile"
	"github.com/bluesky-social/indigo/atproto/syntax"
)

// AttestationCollection is the ATProto collection storing Tangled write
// attestations on the author's PDS.
const AttestationCollection = "org.tangled.graph.attestation"

// RecordPutter writes records to an actor's PDS.
type RecordPutter interface {
	PutRecord(ctx context.Context, input PutRecordInput) error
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
	if _, err := syntax.ParseATURI(uri); err != nil {
		return fmt.Errorf("invalid attestation subject uri %q: %w", uri, err)
	}
	if _, err := syntax.ParseCID(cid); err != nil {
		return fmt.Errorf("invalid attestation subject cid %q: %w", cid, err)
	}

	// A random 10-bit TID clock ID keeps concurrent writers from colliding.
	var clock [2]byte
	if _, err := rand.Read(clock[:]); err != nil {
		return fmt.Errorf("generate attestation clock: %w", err)
	}
	entry := AttestationEntry{
		Rkey:      string(syntax.NewTIDNow(uint(clock[0])<<2 | uint(clock[1]&3))),
		Subject:   AttestationSubject{URI: uri, CID: cid},
		Change:    change,
		CreatedAt: q.now().UTC().Format(time.RFC3339),
	}

	var pendingPath string
	if q.baseDir != "" {
		var err error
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
	items, warnings, err := q.Pending(actorDID)
	if err != nil {
		return 0, 0, warnings, err
	}
	remaining = len(items) + len(warnings)
	for _, entry := range items {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return retried, remaining, warnings, ctxErr
		}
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
	return filepath.Join(q.baseDir, hashedName(actorDID))
}

func (q *AttestationQueue) pendingPath(actorDID, rkey string) string {
	return filepath.Join(q.actorDir(actorDID), pendingFileName(rkey))
}

func pendingFileName(rkey string) string {
	return rkey + ".json"
}

// persistPending durably writes entry before submission using os.Link so a
// rare TID collision fails with EEXIST instead of silently overwriting an
// existing pending attestation (matching tg).
func (q *AttestationQueue) persistPending(actorDID string, entry AttestationEntry) (string, error) {
	dir := q.actorDir(actorDID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create attestation directory: %w", err)
	}
	encoded, err := json.Marshal(entry)
	if err != nil {
		return "", fmt.Errorf("marshal attestation entry: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".pending-*")
	if err != nil {
		return "", fmt.Errorf("create temporary attestation file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("secure temporary attestation file: %w", err)
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("write temporary attestation file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("sync temporary attestation file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("close temporary attestation file: %w", err)
	}
	path := q.pendingPath(actorDID, entry.Rkey)
	if err := os.Link(tmpPath, path); err != nil {
		return "", fmt.Errorf("persist pending attestation: %w", err)
	}
	if err := atomicfile.SyncDir(dir); err != nil {
		return "", fmt.Errorf("sync attestation directory: %w", err)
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
	err := putter.PutRecord(ctx, PutRecordInput{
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
	raw, err := os.ReadFile(path)
	if err != nil {
		return entry, err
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
