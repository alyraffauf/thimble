package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const headSchemaVersion = 6

func schemaVersion(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	var v int64
	if err := db.QueryRowContext(t.Context(), `SELECT MAX(version_id) FROM goose_db_version WHERE is_applied`).Scan(&v); err != nil {
		t.Fatalf("read schema version: %v", err)
	}
	return v
}

// migrateRawTo opens path without Store and applies migrations up to version.
func migrateRawTo(t *testing.T, path string, version int64) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	provider, err := newMigrationProvider(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.UpTo(context.Background(), version); err != nil {
		t.Fatalf("migrate to v%d: %v", version, err)
	}
	if got := schemaVersion(t, db); got != version {
		t.Fatalf("schema version = %d, want %d", got, version)
	}
	return db
}

func mustExec(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func rawColumn(t *testing.T, db *sql.DB, table, column, keyCol, key string) string {
	t.Helper()
	var v string
	q := fmt.Sprintf(`SELECT %s FROM %s WHERE %s = ?`, column, table, keyCol) //nolint:gosec // test helper formats fixed table and column names
	if err := db.QueryRowContext(t.Context(), q, key).Scan(&v); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return v
}

func mustParseRFC3339(t *testing.T, raw string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

// Legacy timestamps as written by earlier releases (time.RFC3339Nano trims
// trailing zeros) plus offsets and an unparseable value.
const (
	legacyWhole    = "2025-01-02T03:04:05Z"
	legacyTenth    = "2025-01-02T03:04:05.1Z"
	legacyHalf     = "2025-01-02T03:04:05.5Z"
	legacyOffset   = "2025-01-02T05:04:05.123456789+02:00" // 03:04:05.123456789Z
	legacyGarbage  = "garbage-ts"
	legacyLaterRaw = "2025-01-02T03:04:05.2Z"
)

// populateLegacy inserts rows valid at schema version from (1 or 3).
func populateLegacy(t *testing.T, db *sql.DB, from int64) {
	t.Helper()
	mustExec(t, db, `INSERT INTO cursors (stream_key, seq, witnessed_at_us, updated_at) VALUES ('js', 42, 777, ?)`, legacyWhole)
	mustExec(t, db, `INSERT INTO processed_events (event_key, event_type, ticket_uri, status, error, created_at, updated_at)
		VALUES ('ev-pending', 'mention', 'at://t/1', 'pending', '', ?, ?)`, legacyHalf, legacyHalf)
	mustExec(t, db, `INSERT INTO processed_events (event_key, event_type, ticket_uri, status, error, created_at, updated_at)
		VALUES ('ev-done', 'new_patch', 'at://t/1', 'completed', '', ?, ?)`, legacyWhole, legacyOffset)
	mustExec(t, db, `INSERT INTO processed_events (event_key, event_type, ticket_uri, status, error, created_at, updated_at)
		VALUES ('ev-garbage', 'new_patch', 'at://t/2', 'failed', 'boom', ?, ?)`, legacyGarbage, legacyGarbage)
	mustExec(t, db, `INSERT INTO pr_sessions (ticket_uri, repo_did, ticket_rkey, acp_session_id, workspace_path, harness_command, last_patch_cid, updated_at)
		VALUES ('at://t/1', 'did:plc:repo1', 'rk1', 'sess-1', '/ws/1', 'native', 'oid-1', ?)`, legacyTenth)
	mustExec(t, db, `INSERT INTO repo_cache (repo_did, owner_did, slug, name, knot_host, visibility, updated_at)
		VALUES ('did:plc:repo1', 'did:plc:owner', 'repo', 'Repo', 'knot.example', 'public', ?)`, legacyWhole)
	if from >= 2 {
		mustExec(t, db, `INSERT INTO agent_conversations (session_id, ticket_uri, provider, model, messages_json, updated_at)
			VALUES ('sess-keep', 'at://t/9', 'openai', 'm', '[]', ?)`, legacyLaterRaw)
	}
	if from >= 3 {
		mustExec(t, db, `INSERT INTO pr_sessions (ticket_uri, repo_did, ticket_rkey, acp_session_id, workspace_path, harness_command, last_patch_cid, summary_comment_rkey, summary_comment_uri, paused, updated_at)
			VALUES ('at://t/3', 'did:plc:repo3', 'rk3', '', '', 'native', '', 'sum-rk', 'at://bot/comment/1', 1, ?)`, legacyWhole)
	}
}

func TestMigrationUpgradePreservesLegacyData(t *testing.T) {
	for _, from := range []int64{1, 3} {
		t.Run(fmt.Sprintf("from_v%d", from), func(t *testing.T) {
			ctx := context.Background()
			path := filepath.Join(t.TempDir(), "thimble.db")
			raw := migrateRawTo(t, path, from)
			populateLegacy(t, raw, from)
			if err := raw.Close(); err != nil {
				t.Fatal(err)
			}

			s, err := Open(ctx, path)
			if err != nil {
				t.Fatalf("Open upgraded store: %v", err)
			}
			defer func() { _ = s.Close() }()
			if got := schemaVersion(t, s.db); got != headSchemaVersion {
				t.Fatalf("schema version after Open = %d, want %d", got, headSchemaVersion)
			}

			// Preserved values with normalized timestamps.
			cur, err := s.GetCursor(ctx, "js")
			if err != nil || cur.Seq != 42 || cur.WitnessedAtUS != 777 || !cur.UpdatedAt.Equal(mustParseRFC3339(t, legacyWhole)) {
				t.Fatalf("cursor = %+v, %v", cur, err)
			}
			for _, tc := range []struct{ table, column, keyCol, key, legacy string }{
				{"cursors", "updated_at", "stream_key", "js", legacyWhole},
				{"processed_events", "created_at", "event_key", "ev-pending", legacyHalf},
				{"processed_events", "updated_at", "event_key", "ev-done", legacyOffset},
				{"pr_sessions", "updated_at", "ticket_uri", "at://t/1", legacyTenth},
				{"repo_cache", "updated_at", "repo_did", "did:plc:repo1", legacyWhole},
			} {
				got := rawColumn(t, s.db, tc.table, tc.column, tc.keyCol, tc.key)
				want := formatTimestamp(mustParseRFC3339(t, tc.legacy))
				if got != want {
					t.Errorf("%s.%s[%s] = %q, want normalized %q", tc.table, tc.column, tc.key, got, want)
				}
			}
			if got := rawColumn(t, s.db, "processed_events", "updated_at", "event_key", "ev-garbage"); got != legacyGarbage {
				t.Errorf("unparseable timestamp rewritten to %q", got)
			}

			// New column defaults on rows written before migration 3.
			sess, err := s.GetPRSession(ctx, "at://t/1")
			if err != nil {
				t.Fatal(err)
			}
			if sess.Paused || sess.SummaryCommentRkey != "" || sess.SummaryCommentURI != "" ||
				sess.SessionID != "sess-1" || sess.LastReviewedHeadOID != "oid-1" {
				t.Fatalf("upgraded session = %+v", sess)
			}
			if from >= 3 {
				paused, getErr := s.GetPRSession(ctx, "at://t/3")
				if getErr != nil || !paused.Paused || paused.SummaryCommentRkey != "sum-rk" {
					t.Fatalf("v3 paused session = %+v, %v", paused, getErr)
				}
			}

			// New tables work.
			if err = s.SetTicketBodyCommand(ctx, "at://t/1", "cmd", "cid"); err != nil {
				t.Fatalf("SetTicketBodyCommand on upgraded store: %v", err)
			}
			if err = s.UpsertAgentConversation(ctx, AgentConversation{SessionID: "sess-new", Provider: "p", Model: "m", MessagesJSON: "[]"}); err != nil {
				t.Fatalf("UpsertAgentConversation on upgraded store: %v", err)
			}

			// New columns on processed_events default to empty and survive fail+reclaim.
			if rk, uri, gerr := s.GetEventPlaceholder(ctx, "ev-pending"); gerr != nil || rk != "" || uri != "" {
				t.Fatalf("upgraded ev-pending placeholder = (%q, %q, %v), want empty", rk, uri, gerr)
			}
			if err = s.SetEventPlaceholder(ctx, "ev-pending", "3lf4ph001", "at://did:plc:repo1/org.tangled.feed.comment/3lf4ph001"); err != nil {
				t.Fatalf("SetEventPlaceholder on upgraded store: %v", err)
			}

			// Maintenance operations on legacy rows.
			if n, reqErr := s.RequeuePendingEvents(ctx); reqErr != nil || n != 1 {
				t.Fatalf("RequeuePendingEvents = (%d, %v), want (1, nil)", n, reqErr)
			}
			if rk, uri, gerr := s.GetEventPlaceholder(ctx, "ev-pending"); gerr != nil || rk != "3lf4ph001" || uri != "at://did:plc:repo1/org.tangled.feed.comment/3lf4ph001" {
				t.Fatalf("placeholder lost after RequeuePendingEvents = (%q, %q, %v)", rk, uri, gerr)
			}
			cutoff := mustParseRFC3339(t, legacyOffset).Add(time.Nanosecond)
			stats, err := s.PruneRetention(ctx, cutoff)
			if err != nil {
				t.Fatalf("PruneRetention: %v", err)
			}
			// ev-done (1ns before cutoff), the unpaused session, and its repo.
			want := PruneStats{Events: 1, Sessions: 1, Repos: 1}
			if stats != want {
				t.Fatalf("PruneRetention stats = %+v, want %+v", stats, want)
			}
		})
	}
}

// A row stamped 100ns past a second must be kept by a cutoff at the same
// instant and pruned by a cutoff 1ns later, in every pruned table.
func TestPruneRetentionNanosecondBoundary(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	rowTime := time.Date(2026, 3, 4, 5, 6, 7, 100, time.UTC)
	s.now = func() time.Time { return rowTime }

	if _, err = s.ClaimEvent(ctx, "ev", "mention", "at://t/1"); err != nil {
		t.Fatal(err)
	}
	if err = s.FailEvent(ctx, "ev", errors.New("x")); err != nil {
		t.Fatal(err)
	}
	if err = s.UpsertPRSession(ctx, PRSession{TicketURI: "at://t/1", RepoDID: "did:plc:r", TicketRkey: "rk", SessionID: "sess"}); err != nil {
		t.Fatal(err)
	}
	if err = s.UpsertAgentConversation(ctx, AgentConversation{SessionID: "sess", Provider: "p", Model: "m", MessagesJSON: "[]"}); err != nil {
		t.Fatal(err)
	}
	if err = s.SetTicketBodyCommand(ctx, "at://t/1", "cmd", "cid"); err != nil {
		t.Fatal(err)
	}
	if err = s.UpsertRepo(ctx, RepoRecord{RepoDID: "did:plc:r", OwnerDID: "did:plc:o", Name: "n"}); err != nil {
		t.Fatal(err)
	}
	if got := rawColumn(t, s.db, "processed_events", "updated_at", "event_key", "ev"); got != "2026-03-04T05:06:07.000000100Z" {
		t.Fatalf("stored timestamp = %q", got)
	}

	stats, err := s.PruneRetention(ctx, rowTime)
	if err != nil {
		t.Fatal(err)
	}
	if stats != (PruneStats{}) {
		t.Fatalf("cutoff equal to row time pruned %+v", stats)
	}
	stats, err = s.PruneRetention(ctx, rowTime.Add(time.Nanosecond))
	if err != nil {
		t.Fatal(err)
	}
	if want := (PruneStats{Events: 1, Sessions: 1, Conversations: 1, Commands: 1, Repos: 1}); stats != want {
		t.Fatalf("cutoff 1ns after row pruned %+v, want %+v", stats, want)
	}
}

func TestPruneRetentionQueriesUseUpdatedAtIndexes(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	for _, step := range retentionPruneSteps {
		rows, err := s.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+step.query, formatTimestamp(time.Now()))
		if err != nil {
			t.Fatalf("explain %s: %v", step.table, err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, notUsed int
			var detail string
			if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		_ = rows.Close()
		joined := strings.Join(plan, "\n")
		if !strings.Contains(joined, "SEARCH "+step.table) || !strings.Contains(joined, step.index) {
			t.Errorf("prune %s does not search %s:\n%s", step.table, step.index, joined)
		}
	}
}

func openConcurrently(t *testing.T, path string, n int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	stores := make([]*Store, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range n {
		wg.Go(func() {
			<-start
			stores[i], errs[i] = Open(ctx, path)
		})
	}
	close(start)
	wg.Wait()
	for i := range n {
		if errs[i] != nil {
			t.Errorf("concurrent Open #%d: %v", i, errs[i])
			continue
		}
		if got := schemaVersion(t, stores[i].db); got != headSchemaVersion {
			t.Errorf("Open #%d schema version = %d, want %d", i, got, headSchemaVersion)
		}
		_ = stores[i].Close()
	}
}

func TestOpenConcurrentFirstOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "thimble.db")
	openConcurrently(t, path, 32)
}

func TestOpenConcurrentUpgradeFromV3(t *testing.T) {
	path := filepath.Join(t.TempDir(), "thimble.db")
	raw := migrateRawTo(t, path, 3)
	populateLegacy(t, raw, 3)
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}
	openConcurrently(t, path, 32)

	s, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if got := rawColumn(t, s.db, "pr_sessions", "updated_at", "ticket_uri", "at://t/1"); got != formatTimestamp(mustParseRFC3339(t, legacyTenth)) {
		t.Fatalf("timestamp not normalized exactly once: %q", got)
	}
}

func TestSQLiteFilePath(t *testing.T) {
	for _, tc := range []struct {
		dsn      string
		file     string
		inMemory bool
	}{
		{":memory:", "", true},
		{"file::memory:?cache=shared", "", true},
		{"file:test.db?mode=memory&cache=shared", "", true},
		{"file:/var/lib/thimble.db?_pragma=x", "/var/lib/thimble.db", false},
		{"/var/lib/thimble.db", "/var/lib/thimble.db", false},
	} {
		file, inMemory := sqliteFilePath(tc.dsn)
		if file != tc.file || inMemory != tc.inMemory {
			t.Errorf("sqliteFilePath(%q) = (%q, %v), want (%q, %v)", tc.dsn, file, inMemory, tc.file, tc.inMemory)
		}
	}
}
