package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pressly/goose/v3"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/alyraffauf/thimble/internal/filelock"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

var (
	// ErrNotFound is returned when a requested record does not exist.
	ErrNotFound = errors.New("not found")

	// ErrEventNotPending is returned when finalizing an event whose stored
	// status is missing or no longer pending.
	ErrEventNotPending = errors.New("event is not pending")

	// ErrEventTicketMismatch is returned when finalizing a pending event with
	// state for a different ticket than the one the event was claimed for.
	ErrEventTicketMismatch = errors.New("event belongs to a different ticket")
)

// timestampLayout is the fixed-width UTC format stored in TEXT timestamp
// columns. Every value has nine fractional digits and a literal Z, so
// lexical order equals chronological order and indexed `updated_at < ?`
// comparisons are exact to the nanosecond.
const timestampLayout = "2006-01-02T15:04:05.000000000Z"

// formatTimestamp renders t in timestampLayout.
func formatTimestamp(t time.Time) string {
	return t.UTC().Format(timestampLayout)
}

// openRetryWindow bounds how long Open keeps retrying SQLITE_BUSY during
// schema initialization when the caller's context has no earlier deadline.
const openRetryWindow = 30 * time.Second

const (
	EventStatusPending   = "pending"
	EventStatusCompleted = "completed"
	EventStatusFailed    = "failed"
)

// Cursor tracks the last persisted Jetstream v2 position for a stream.
type Cursor struct {
	StreamKey     string
	Seq           uint64
	WitnessedAtUS int64
	UpdatedAt     time.Time
}

// PRSession stores the last review session associated with a pull request so
// subsequent @mentions or patch rounds can resume it, update the summary
// comment in place, or respect per-PR pause state.
type PRSession struct {
	TicketURI           string
	RepoDID             string
	TicketRkey          string
	SessionID           string
	WorkspacePath       string
	RunnerKey           string
	LastReviewedHeadOID string
	SummaryCommentRkey  string
	SummaryCommentURI   string
	Paused              bool
	UpdatedAt           time.Time
}

// RepoRecord caches Tangled repository metadata resolved from Jetstream or Bobbin.
type RepoRecord struct {
	RepoDID    string
	OwnerDID   string
	Slug       string
	Name       string
	KnotHost   string
	Visibility string
	UpdatedAt  time.Time
}

// AgentConversation stores the serialized message history for a native review
// agent session so follow-up @mentions and patch rounds resume cleanly across
// daemon restarts.
type AgentConversation struct {
	SessionID    string
	TicketURI    string
	Provider     string
	Model        string
	MessagesJSON string
	UpdatedAt    time.Time
}

// PruneStats summarizes rows removed by PruneRetention.
type PruneStats struct {
	Events        int64
	Sessions      int64
	Conversations int64
	Commands      int64
	Repos         int64
}

// Store owns the local SQLite database and goose schema migrations.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// Open initializes a SQLite database at path (or ":memory:") and runs all pending
// embedded goose migrations.
//
// For file-backed databases, concurrent Opens (in this or other processes)
// are serialized by an advisory lock on path+".lock" while pragmas and
// migrations run, and SQLITE_BUSY during initialization is retried within
// ctx (which also covers platforms without advisory locks).
func Open(ctx context.Context, path string) (*Store, error) {
	dbFile, inMemory := sqliteFilePath(path)
	if !inMemory && !strings.HasPrefix(path, "file:") {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, fmt.Errorf("create store directory: %w", err)
		}
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}

	// Single connection serializes writers cleanly under modernc.org/sqlite.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := initializeLocked(ctx, db, dbFile, inMemory); err != nil {
		_ = db.Close()
		return nil, err
	}

	return &Store{
		db:  db,
		now: func() time.Time { return time.Now().UTC() },
	}, nil
}

// sqliteFilePath returns the on-disk database file for a sqlite DSN, or
// inMemory=true for ":memory:" and in-memory URI databases.
func sqliteFilePath(dsn string) (file string, inMemory bool) {
	if dsn == ":memory:" || dsn == "" {
		return "", true
	}
	if !strings.HasPrefix(dsn, "file:") {
		return dsn, false
	}
	rest, query, _ := strings.Cut(strings.TrimPrefix(dsn, "file:"), "?")
	if rest == "" || strings.HasPrefix(rest, ":memory:") || strings.Contains("&"+query+"&", "&mode=memory&") {
		return "", true
	}
	return rest, false
}

// initializeLocked runs initialize under the cross-process open lock for
// file-backed databases, retrying SQLITE_BUSY until ctx or openRetryWindow
// expires.
func initializeLocked(ctx context.Context, db *sql.DB, dbFile string, inMemory bool) error {
	if !inMemory && dbFile != "" {
		release, err := filelock.Acquire(ctx, dbFile+".lock", 0o600)
		switch {
		case err == nil:
			defer release()
		case errors.Is(err, filelock.ErrUnsupported):
			// Fall back to SQLITE_BUSY retries alone.
		default:
			return fmt.Errorf("acquire store open lock: %w", err)
		}
	}

	deadline := time.Now().Add(openRetryWindow)
	backoff := 5 * time.Millisecond
	for {
		err := initialize(ctx, db, inMemory)
		if err == nil || !isSQLiteBusy(err) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 250*time.Millisecond)
	}
}

// isSQLiteBusy reports whether err is SQLITE_BUSY or SQLITE_LOCKED
// (including extended result codes).
func isSQLiteBusy(err error) bool {
	if sqliteErr, ok := errors.AsType[*sqlite.Error](err); ok {
		switch sqliteErr.Code() & 0xff {
		case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED:
			return true
		}
		return false
	}
	// Some wrappers flatten the driver error into text.
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "database is locked")
}

// initialize applies connection pragmas and runs embedded schema migrations.
func initialize(ctx context.Context, db *sql.DB, inMemory bool) error {
	pragmas := []string{
		"PRAGMA foreign_keys = ON;",
		"PRAGMA busy_timeout = 5000;",
	}
	if !inMemory {
		pragmas = append(pragmas, "PRAGMA journal_mode = WAL;", "PRAGMA synchronous = NORMAL;")
	}
	for _, stmt := range pragmas {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("apply sqlite pragma %q: %w", stmt, err)
		}
	}

	provider, err := newMigrationProvider(db)
	if err != nil {
		return err
	}
	if _, err := provider.Up(ctx); err != nil {
		return fmt.Errorf("apply sqlite migrations: %w", err)
	}
	return nil
}

// newMigrationProvider returns a goose provider over the embedded SQL
// migrations plus the Go migrations registered in code.
func newMigrationProvider(db *sql.DB) (*goose.Provider, error) {
	subFS, err := fs.Sub(migrationsFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("open embedded migrations: %w", err)
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, db, subFS,
		goose.WithDisableGlobalRegistry(true),
		goose.WithGoMigrations(goose.NewGoMigration(5, &goose.GoFunc{RunTx: normalizeTimestampsUp}, nil)),
	)
	if err != nil {
		return nil, fmt.Errorf("init goose provider: %w", err)
	}
	return provider, nil
}

// timestampColumns lists every TEXT timestamp column rewritten by migration 5.
var timestampColumns = []struct{ table, column string }{
	{"cursors", "updated_at"},
	{"processed_events", "created_at"},
	{"processed_events", "updated_at"},
	{"pr_sessions", "updated_at"},
	{"agent_conversations", "updated_at"},
	{"repo_cache", "updated_at"},
	{"ticket_body_commands", "updated_at"},
}

// normalizeTimestampsUp is migration 5. It rewrites RFC 3339 timestamps
// written by earlier versions (variable-width fractions, optional offsets)
// into timestampLayout so retention pruning can compare strings directly
// and use the updated_at indexes. Unparseable values are left untouched. It
// also adds the missing ticket_body_commands updated_at index.
func normalizeTimestampsUp(ctx context.Context, tx *sql.Tx) error {
	for _, col := range timestampColumns {
		if err := normalizeTimestampColumn(ctx, tx, col.table, col.column); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_ticket_body_commands_updated_at ON ticket_body_commands (updated_at)`); err != nil {
		return fmt.Errorf("create ticket_body_commands updated_at index: %w", err)
	}
	return nil
}

func normalizeTimestampColumn(ctx context.Context, tx *sql.Tx, table, column string) error {
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`SELECT rowid, %s FROM %s`, column, table))
	if err != nil {
		return fmt.Errorf("read %s.%s: %w", table, column, err)
	}
	type rewrite struct {
		rowid int64
		value string
	}
	var rewrites []rewrite
	for rows.Next() {
		var (
			rowid int64
			raw   string
		)
		if err := rows.Scan(&rowid, &raw); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan %s.%s: %w", table, column, err)
		}
		parsed, perr := time.Parse(time.RFC3339Nano, raw)
		if perr != nil {
			continue
		}
		if normalized := formatTimestamp(parsed); normalized != raw {
			rewrites = append(rewrites, rewrite{rowid: rowid, value: normalized})
		}
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("read %s.%s: %w", table, column, err)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read %s.%s: %w", table, column, err)
	}
	update := fmt.Sprintf(`UPDATE %s SET %s = ? WHERE rowid = ?`, table, column) //nolint:gosec // table and column come from fixed internal schema list
	for _, rw := range rewrites {
		if _, err := tx.ExecContext(ctx, update, rw.value, rw.rowid); err != nil {
			return fmt.Errorf("normalize %s.%s: %w", table, column, err)
		}
	}
	return nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// timestamp returns the current time in the TEXT format stored in updated_at columns.
func (s *Store) timestamp() string {
	return formatTimestamp(s.now())
}

// parseTimestamp decodes an updated_at column; malformed values become the zero time.
func parseTimestamp(raw string) time.Time {
	parsed, _ := time.Parse(time.RFC3339Nano, raw)
	return parsed
}

// GetCursor returns the saved Jetstream cursor for streamKey, or ErrNotFound.
func (s *Store) GetCursor(ctx context.Context, streamKey string) (Cursor, error) {
	var (
		cursor    Cursor
		seq       int64
		updatedAt string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT stream_key, seq, witnessed_at_us, updated_at FROM cursors WHERE stream_key = ?`,
		streamKey,
	).Scan(&cursor.StreamKey, &seq, &cursor.WitnessedAtUS, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Cursor{}, ErrNotFound
	}
	if err != nil {
		return Cursor{}, fmt.Errorf("get cursor %q: %w", streamKey, err)
	}
	if seq > 0 {
		cursor.Seq = uint64(seq)
	}
	cursor.UpdatedAt = parseTimestamp(updatedAt)
	return cursor, nil
}

// SaveCursor persists the latest Jetstream cursor monotonically for streamKey.
func (s *Store) SaveCursor(ctx context.Context, streamKey string, seq uint64, witnessedAtUS int64) error {
	if seq > math.MaxInt64 {
		return fmt.Errorf("cursor sequence %d exceeds sqlite int64 range", seq)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO cursors (stream_key, seq, witnessed_at_us, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(stream_key) DO UPDATE SET
			seq = MAX(cursors.seq, excluded.seq),
			witnessed_at_us = MAX(cursors.witnessed_at_us, excluded.witnessed_at_us),
			updated_at = excluded.updated_at
	`, streamKey, int64(seq), witnessedAtUS, s.timestamp())
	if err != nil {
		return fmt.Errorf("save cursor %q: %w", streamKey, err)
	}
	return nil
}

// ClaimEvent atomically claims an event for processing. It returns claimed=true
// if the event was newly inserted or retried from a previous failure, and
// claimed=false if it is already pending or completed.
func (s *Store) ClaimEvent(ctx context.Context, eventKey, eventType, ticketURI string) (bool, error) {
	now := s.timestamp()
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO processed_events (event_key, event_type, ticket_uri, status, error, created_at, updated_at)
		VALUES (?, ?, ?, ?, '', ?, ?)
		ON CONFLICT(event_key) DO UPDATE SET
			status = excluded.status,
			error = '',
			updated_at = excluded.updated_at
		WHERE processed_events.status = ?
	`, eventKey, eventType, ticketURI, EventStatusPending, now, now, EventStatusFailed)
	if err != nil {
		return false, fmt.Errorf("claim event %q: %w", eventKey, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claim event rows affected: %w", err)
	}
	return rows > 0, nil
}

// FailEvent transitions a pending event to failed so it can be retried on
// replay. Returns ErrEventNotPending if eventKey is missing or not pending.
func (s *Store) FailEvent(ctx context.Context, eventKey string, cause error) error {
	message := ""
	if cause != nil {
		message = cause.Error()
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE processed_events SET status = ?, error = ?, updated_at = ?
		WHERE event_key = ? AND status = ?
	`, EventStatusFailed, message, s.timestamp(), eventKey, EventStatusPending)
	if err != nil {
		return fmt.Errorf("fail event %q: %w", eventKey, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("fail event %q rows affected: %w", eventKey, err)
	}
	if rows == 0 {
		return fmt.Errorf("fail event %q: %w", eventKey, ErrEventNotPending)
	}
	return nil
}

// GetEventPlaceholder returns the stored placeholder comment rkey and URI for
// eventKey, or ErrNotFound if no row exists. Empty strings indicate that no
// placeholder comment has been recorded for this event.
func (s *Store) GetEventPlaceholder(ctx context.Context, eventKey string) (rkey, uri string, err error) {
	err = s.db.QueryRowContext(ctx, `
		SELECT placeholder_rkey, placeholder_uri
		FROM processed_events
		WHERE event_key = ?
	`, eventKey).Scan(&rkey, &uri)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", ErrNotFound
	}
	if err != nil {
		return "", "", fmt.Errorf("get event placeholder %q: %w", eventKey, err)
	}
	return rkey, uri, nil
}

// SetEventPlaceholder records the placeholder comment rkey and URI for a
// pending event so an interrupted job can edit the same comment on replay.
func (s *Store) SetEventPlaceholder(ctx context.Context, eventKey, rkey, uri string) error {
	rkey = strings.TrimSpace(rkey)
	uri = strings.TrimSpace(uri)
	if rkey == "" {
		uri = ""
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE processed_events
		SET placeholder_rkey = ?, placeholder_uri = ?, updated_at = ?
		WHERE event_key = ? AND status = ?
	`, rkey, uri, s.timestamp(), eventKey, EventStatusPending)
	if err != nil {
		return fmt.Errorf("set event placeholder %q: %w", eventKey, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set event placeholder %q rows affected: %w", eventKey, err)
	}
	if rows == 0 {
		return fmt.Errorf("set event placeholder %q: %w", eventKey, ErrEventNotPending)
	}
	return nil
}

// RequeuePendingEvents transitions any stale pending events left behind by an
// unclean shutdown to failed so they can be reclaimed on replay.
func (s *Store) RequeuePendingEvents(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE processed_events
		SET status = ?, error = 'interrupted by daemon restart', updated_at = ?
		WHERE status = ?
	`, EventStatusFailed, s.timestamp(), EventStatusPending)
	if err != nil {
		return 0, fmt.Errorf("requeue pending events: %w", err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("requeue pending events rows affected: %w", err)
	}
	return rows, nil
}

// GetPRSession returns the stored review session for ticketURI, or ErrNotFound.
func (s *Store) GetPRSession(ctx context.Context, ticketURI string) (PRSession, error) {
	var (
		sess      PRSession
		pausedInt int
		updatedAt string
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT ticket_uri, repo_did, ticket_rkey, acp_session_id, workspace_path, harness_command, last_patch_cid, summary_comment_rkey, summary_comment_uri, paused, updated_at
		FROM pr_sessions
		WHERE ticket_uri = ?
	`, ticketURI).Scan(
		&sess.TicketURI,
		&sess.RepoDID,
		&sess.TicketRkey,
		&sess.SessionID,
		&sess.WorkspacePath,
		&sess.RunnerKey,
		&sess.LastReviewedHeadOID,
		&sess.SummaryCommentRkey,
		&sess.SummaryCommentURI,
		&pausedInt,
		&updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return PRSession{}, ErrNotFound
	}
	if err != nil {
		return PRSession{}, fmt.Errorf("get pr session %q: %w", ticketURI, err)
	}
	sess.Paused = pausedInt != 0
	sess.UpdatedAt = parseTimestamp(updatedAt)
	return sess, nil
}

// UpsertPRSession creates or updates the review session metadata for a PR.
// SummaryCommentRkey and SummaryCommentURI are updated together only when
// SummaryCommentRkey is non-empty; paused is never modified here so
// SetPRPaused remains its sole writer.
func (s *Store) UpsertPRSession(ctx context.Context, sess PRSession) error {
	return s.upsertPRSessionExec(ctx, s.db, sess)
}

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) //nolint:forbidigo // database/sql variadic query arguments
}

func (s *Store) upsertPRSessionExec(ctx context.Context, execer sqlExecer, sess PRSession) error {
	summaryRkey := strings.TrimSpace(sess.SummaryCommentRkey)
	summaryURI := strings.TrimSpace(sess.SummaryCommentURI)
	if summaryRkey == "" {
		summaryURI = ""
	}
	_, err := execer.ExecContext(ctx, `
		INSERT INTO pr_sessions (ticket_uri, repo_did, ticket_rkey, acp_session_id, workspace_path, harness_command, last_patch_cid, summary_comment_rkey, summary_comment_uri, paused, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?)
		ON CONFLICT(ticket_uri) DO UPDATE SET
			acp_session_id = excluded.acp_session_id,
			workspace_path = excluded.workspace_path,
			harness_command = excluded.harness_command,
			last_patch_cid = excluded.last_patch_cid,
			summary_comment_rkey = CASE WHEN excluded.summary_comment_rkey != '' THEN excluded.summary_comment_rkey ELSE pr_sessions.summary_comment_rkey END,
			summary_comment_uri = CASE WHEN excluded.summary_comment_rkey != '' THEN excluded.summary_comment_uri ELSE pr_sessions.summary_comment_uri END,
			updated_at = excluded.updated_at
	`, sess.TicketURI, sess.RepoDID, sess.TicketRkey, sess.SessionID, sess.WorkspacePath, sess.RunnerKey, sess.LastReviewedHeadOID, summaryRkey, summaryURI, s.timestamp())
	if err != nil {
		return fmt.Errorf("upsert pr session %q: %w", sess.TicketURI, err)
	}
	return nil
}

func (s *Store) setPRPausedExec(ctx context.Context, execer sqlExecer, ticketURI, repoDID, ticketRkey string, paused bool) error {
	pausedInt := 0
	if paused {
		pausedInt = 1
	}
	_, err := execer.ExecContext(ctx, `
		INSERT INTO pr_sessions (ticket_uri, repo_did, ticket_rkey, acp_session_id, workspace_path, harness_command, last_patch_cid, summary_comment_rkey, summary_comment_uri, paused, updated_at)
		VALUES (?, ?, ?, '', '', '', '', '', '', ?, ?)
		ON CONFLICT(ticket_uri) DO UPDATE SET
			paused = excluded.paused,
			updated_at = excluded.updated_at
	`, ticketURI, repoDID, ticketRkey, pausedInt, s.timestamp())
	if err != nil {
		return fmt.Errorf("set pr paused %q: %w", ticketURI, err)
	}
	return nil
}

type sqlQueryExecer interface {
	sqlExecer
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row //nolint:forbidigo // database/sql variadic query arguments
}

// completePendingEventExec marks a pending event completed. When ticketURI is
// non-empty, the event must also have been claimed for that ticket; otherwise
// ErrEventTicketMismatch is returned so the caller rolls back any state it
// wrote for ticketURI in the same transaction.
func (s *Store) completePendingEventExec(ctx context.Context, execer sqlQueryExecer, eventKey, ticketURI string) error {
	res, err := execer.ExecContext(ctx, `
		UPDATE processed_events SET status = ?, error = '', updated_at = ?
		WHERE event_key = ? AND status = ? AND (? = '' OR ticket_uri = ?)
	`, EventStatusCompleted, s.timestamp(), eventKey, EventStatusPending, ticketURI, ticketURI)
	if err != nil {
		return fmt.Errorf("complete event %q: %w", eventKey, err)
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("complete event %q rows affected: %w", eventKey, err)
	}
	if rows > 0 {
		return nil
	}
	if ticketURI != "" {
		var claimedTicket string
		err := execer.QueryRowContext(ctx,
			`SELECT ticket_uri FROM processed_events WHERE event_key = ? AND status = ?`,
			eventKey, EventStatusPending,
		).Scan(&claimedTicket)
		if err == nil && claimedTicket != ticketURI {
			return fmt.Errorf("complete event %q for ticket %q (claimed for %q): %w", eventKey, ticketURI, claimedTicket, ErrEventTicketMismatch)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("complete event %q: %w", eventKey, err)
		}
	}
	return fmt.Errorf("complete event %q: %w", eventKey, ErrEventNotPending)
}

// CompleteEventWithSession atomically persists an optional PR session update
// and transitions a pending eventKey to completed in a single SQLite
// transaction. If eventKey is not pending, the transaction is rolled back and
// ErrEventNotPending is returned. If sess is for a different ticket than the
// event was claimed for, the transaction is rolled back and
// ErrEventTicketMismatch is returned.
func (s *Store) CompleteEventWithSession(ctx context.Context, eventKey string, sess *PRSession) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin complete event transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	ticketURI := ""
	if sess != nil {
		ticketURI = sess.TicketURI
		if err := s.upsertPRSessionExec(ctx, tx, *sess); err != nil {
			return err
		}
	}
	if err := s.completePendingEventExec(ctx, tx, eventKey, ticketURI); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit complete event %q: %w", eventKey, err)
	}
	return nil
}

// CompleteEventWithPause atomically persists a PR pause/resume transition and
// marks its pending event completed in one SQLite transaction. The event must
// have been claimed for ticketURI; otherwise nothing is written and
// ErrEventTicketMismatch is returned.
func (s *Store) CompleteEventWithPause(ctx context.Context, eventKey, ticketURI, repoDID, ticketRkey string, paused bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin complete pause transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := s.setPRPausedExec(ctx, tx, ticketURI, repoDID, ticketRkey, paused); err != nil {
		return err
	}
	if err := s.completePendingEventExec(ctx, tx, eventKey, ticketURI); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit complete pause %q: %w", eventKey, err)
	}
	return nil
}

// SetPRPaused sets or clears the automatic-review pause flag for ticketURI
// without disturbing existing session or summary comment fields.
func (s *Store) SetPRPaused(ctx context.Context, ticketURI, repoDID, ticketRkey string, paused bool) error {
	return s.setPRPausedExec(ctx, s.db, ticketURI, repoDID, ticketRkey, paused)
}

// GetTicketBodyCommand returns the last observed normalized command signature
// and ticket CID seen in ticketURI's PR body, or ("", "") if none has been
// recorded.
func (s *Store) GetTicketBodyCommand(ctx context.Context, ticketURI string) (commandSig, lastCID string, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT last_command, last_cid FROM ticket_body_commands WHERE ticket_uri = ?`,
		ticketURI,
	).Scan(&commandSig, &lastCID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("get ticket body command %q: %w", ticketURI, err)
	}
	return commandSig, lastCID, nil
}

// SetTicketBodyCommand records the latest normalized command signature and
// ticket CID seen in ticketURI's PR body for adjacent-version deduplication.
func (s *Store) SetTicketBodyCommand(ctx context.Context, ticketURI, commandSig, cid string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO ticket_body_commands (ticket_uri, last_command, last_cid, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(ticket_uri) DO UPDATE SET
			last_command = excluded.last_command,
			last_cid = excluded.last_cid,
			updated_at = excluded.updated_at
	`, ticketURI, commandSig, cid, s.timestamp())
	if err != nil {
		return fmt.Errorf("set ticket body command %q: %w", ticketURI, err)
	}
	return nil
}

// normalizeSlug is the canonical lookup form for repo_cache.slug.
func normalizeSlug(slug string) string {
	return strings.ToLower(strings.TrimSpace(slug))
}

// UpsertRepo inserts or updates cached metadata for a Tangled repository DID.
func (s *Store) UpsertRepo(ctx context.Context, repo RepoRecord) error {
	slug := normalizeSlug(repo.Slug)
	if slug == "" {
		slug = normalizeSlug(repo.Name)
	}
	visibility := repo.Visibility
	if visibility == "" {
		visibility = "public"
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO repo_cache (repo_did, owner_did, slug, name, knot_host, visibility, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(repo_did) DO UPDATE SET
			owner_did = excluded.owner_did,
			slug = excluded.slug,
			name = excluded.name,
			knot_host = CASE WHEN excluded.knot_host != '' THEN excluded.knot_host ELSE repo_cache.knot_host END,
			visibility = excluded.visibility,
			updated_at = excluded.updated_at
	`, repo.RepoDID, repo.OwnerDID, slug, repo.Name, repo.KnotHost, visibility, s.timestamp())
	if err != nil {
		return fmt.Errorf("upsert repo %q: %w", repo.RepoDID, err)
	}
	return nil
}

// GetRepo looks up cached metadata for repoDID, or returns ErrNotFound.
func (s *Store) GetRepo(ctx context.Context, repoDID string) (RepoRecord, error) {
	var (
		rec       RepoRecord
		updatedAt string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT repo_did, owner_did, slug, name, knot_host, visibility, updated_at FROM repo_cache WHERE repo_did = ?`,
		repoDID,
	).Scan(&rec.RepoDID, &rec.OwnerDID, &rec.Slug, &rec.Name, &rec.KnotHost, &rec.Visibility, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return RepoRecord{}, ErrNotFound
	}
	if err != nil {
		return RepoRecord{}, fmt.Errorf("get repo %q: %w", repoDID, err)
	}
	rec.UpdatedAt = parseTimestamp(updatedAt)
	return rec, nil
}

// GetAgentConversation returns the saved native agent conversation for
// sessionID, or ErrNotFound.
func (s *Store) GetAgentConversation(ctx context.Context, sessionID string) (AgentConversation, error) {
	var (
		conv      AgentConversation
		updatedAt string
	)
	err := s.db.QueryRowContext(ctx, `
		SELECT session_id, ticket_uri, provider, model, messages_json, updated_at
		FROM agent_conversations
		WHERE session_id = ?
	`, sessionID).Scan(
		&conv.SessionID,
		&conv.TicketURI,
		&conv.Provider,
		&conv.Model,
		&conv.MessagesJSON,
		&updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return AgentConversation{}, ErrNotFound
	}
	if err != nil {
		return AgentConversation{}, fmt.Errorf("get agent conversation %q: %w", sessionID, err)
	}
	conv.UpdatedAt = parseTimestamp(updatedAt)
	return conv, nil
}

// UpsertAgentConversation creates or updates the persisted message history for
// a native agent review session.
func (s *Store) UpsertAgentConversation(ctx context.Context, conv AgentConversation) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO agent_conversations (session_id, ticket_uri, provider, model, messages_json, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(session_id) DO UPDATE SET
			ticket_uri = excluded.ticket_uri,
			provider = excluded.provider,
			model = excluded.model,
			messages_json = excluded.messages_json,
			updated_at = excluded.updated_at
	`, conv.SessionID, conv.TicketURI, conv.Provider, conv.Model, conv.MessagesJSON, s.timestamp())
	if err != nil {
		return fmt.Errorf("upsert agent conversation %q: %w", conv.SessionID, err)
	}
	return nil
}

// retentionPruneSteps are PruneRetention's DELETE statements in execution
// order (matching PruneStats fields). Each takes the formatted cutoff as its
// only argument and compares updated_at directly so SQLite can use the
// updated_at indexes; later steps rely on earlier deletions.
var retentionPruneSteps = []struct{ table, index, query string }{
	{"processed_events", "idx_processed_events_status_updated", `
		DELETE FROM processed_events
		WHERE status IN ('completed', 'failed') AND updated_at < ?`},
	{"pr_sessions", "idx_pr_sessions_updated_at", `
		DELETE FROM pr_sessions
		WHERE paused = 0
		  AND updated_at < ?
		  AND ticket_uri NOT IN (SELECT ticket_uri FROM processed_events WHERE status = 'pending')`},
	{"agent_conversations", "idx_agent_conversations_updated_at", `
		DELETE FROM agent_conversations
		WHERE updated_at < ?
		  AND session_id NOT IN (SELECT acp_session_id FROM pr_sessions WHERE acp_session_id != '')`},
	{"ticket_body_commands", "idx_ticket_body_commands_updated_at", `
		DELETE FROM ticket_body_commands
		WHERE updated_at < ?
		  AND ticket_uri NOT IN (SELECT ticket_uri FROM pr_sessions)`},
	{"repo_cache", "idx_repo_cache_updated_at", `
		DELETE FROM repo_cache
		WHERE updated_at < ?
		  AND repo_did NOT IN (SELECT repo_did FROM pr_sessions)`},
}

// PruneRetention deletes expired state older than cutoff while preserving all
// pending events and any conversations or repository cache entries still
// referenced by surviving PR sessions.
//
// Timestamps are stored in fixed-width timestampLayout, so `updated_at < ?`
// is an exact, index-backed comparison.
func (s *Store) PruneRetention(ctx context.Context, cutoff time.Time) (PruneStats, error) {
	cutoffStr := formatTimestamp(cutoff)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PruneStats{}, fmt.Errorf("begin retention prune: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var stats PruneStats
	execCount := func(query, arg string) (int64, error) {
		res, execErr := tx.ExecContext(ctx, query, arg)
		if execErr != nil {
			return 0, execErr
		}
		return res.RowsAffected()
	}

	counts := []*int64{&stats.Events, &stats.Sessions, &stats.Conversations, &stats.Commands, &stats.Repos}
	for i, step := range retentionPruneSteps {
		if *counts[i], err = execCount(step.query, cutoffStr); err != nil {
			return PruneStats{}, fmt.Errorf("prune %s: %w", step.table, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return PruneStats{}, fmt.Errorf("commit retention prune: %w", err)
	}
	if stats.Events+stats.Sessions+stats.Conversations+stats.Commands+stats.Repos > 0 {
		_, _ = s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	return stats, nil
}
