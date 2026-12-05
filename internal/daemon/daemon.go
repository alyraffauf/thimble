package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/alyraffauf/thimble/internal/workspace"
	"github.com/bluesky-social/indigo/atproto/syntax"
	"github.com/bluesky-social/jetstream"
)

const (
	streamKeyTime      = "jetstream-v2-time"
	streamKeySeqPrefix = "jetstream-v2-seq:"
)

// TangledAPI captures the Tangled and ATProto operations needed by the daemon.
type TangledAPI interface {
	ResolveAccount(ctx context.Context, raw string) (did string, handle string, err error)
	GetRepoByName(ctx context.Context, ownerDID, name string) (tangledclient.RepoMeta, error)
	GetRepoManifest(ctx context.Context, repoDID string) (tangledclient.RepoMeta, error)
	GetTicketView(ctx context.Context, ticketURI string) (*tangled.TrackDefs_TicketViewDetailed, error)
	ViewIssue(ctx context.Context, repoRef, rkey string) (*tangledclient.TicketDetailView, error)
	GetPatch(ctx context.Context, patchURI string) (*tangled.ReviewPatch, error)
	ListPatches(ctx context.Context, ticketURI string, limit int64) ([]tangledclient.PatchInfo, error)
	ListComments(ctx context.Context, ticketURI string, limit int64) ([]tangledclient.CommentInfo, error)
	GetRecordEditor(ctx context.Context, recordURI string, oldest bool) (string, error)
	ListCollaborators(ctx context.Context, repoDID string) (map[string]struct{}, error)
	ListPipelines(ctx context.Context, repoRef string) (*tangledclient.PipelineListView, error)
	CollectPipelineLogs(ctx context.Context, repoRef, pipelineID string, opts spindle.LogCollectionOptions) (*spindle.LogCollectionResult, error)
	CommentOnPullRequest(ctx context.Context, repoRef, rkey, body string, opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error)
}

// WorkspacePreparer checks out a PR's commits into a local directory.
type WorkspacePreparer interface {
	Prepare(ctx context.Context, req workspace.Request) (workspace.Prepared, error)
}

// ReviewRunner runs a PR review session against a prepared workspace.
type ReviewRunner interface {
	RunReview(ctx context.Context, req agent.ReviewRequest) (agent.ReviewResult, error)
}

// ReviewJob describes a single deduplicated PR review work item.
type ReviewJob struct {
	EventKey          string
	Trigger           scope.TriggerKind
	TicketURI         string
	RepoDID           string
	TicketRkey        string
	PatchURI          string
	Patch             *tangled.ReviewPatch
	TriggerCommentURI string
	TriggerCommentCID string
	TriggerActor      string
	MentionCommand    scope.MentionCommand
	Manual            bool
}

type queuedJob struct {
	ctx        context.Context
	job        ReviewJob
	batchEntry *cursorBatch
}

type prQueue struct {
	items   []queuedJob
	running bool
}

type cursorBatch struct {
	cursor    uint64
	witnessed int64
	pending   int
	aborted   bool
}

// Dependencies wires external boundaries into the Daemon.
type Dependencies struct {
	Config    config.Config
	Store     *store.Store
	Tangled   TangledAPI
	Workspace WorkspacePreparer
	Runner    ReviewRunner
	Validator *lex.Validator
	Logger    *slog.Logger
}

// Daemon watches Jetstream v2 for Tangled events, validates records against
// upstream lexicons, matches scope and @mention rules, and dispatches bounded
// per-PR review jobs.
type Daemon struct {
	cfg       config.Config
	store     *store.Store
	tangled   TangledAPI
	workspace WorkspacePreparer
	runner    ReviewRunner
	validator *lex.Validator
	logger    *slog.Logger

	matcher *scope.Matcher
	sem     chan struct{}

	prQueueMu sync.Mutex
	prQueues  map[string]*prQueue
	wg        sync.WaitGroup

	cursorMu        sync.Mutex
	cursorStreamKey string
	activeBatch     *cursorBatch
	cursorQueue     []*cursorBatch
}

// New constructs a Daemon and resolves configured handles and repositories into
// canonical DIDs.
func New(ctx context.Context, deps Dependencies) (*Daemon, error) {
	if deps.Store == nil {
		return nil, errors.New("daemon requires store")
	}
	if deps.Tangled == nil {
		return nil, errors.New("daemon requires tangled client")
	}
	if deps.Workspace == nil {
		return nil, errors.New("daemon requires workspace manager")
	}
	if deps.Runner == nil {
		return nil, errors.New("daemon requires review runner")
	}
	val := deps.Validator
	if val == nil {
		var err error
		val, err = lex.NewValidator()
		if err != nil {
			return nil, fmt.Errorf("init lexicon validator: %w", err)
		}
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}

	resolved, err := ResolveScope(ctx, deps.Config, deps.Tangled, deps.Store, logger)
	if err != nil {
		return nil, err
	}

	conc := deps.Config.Daemon.Concurrency
	if conc < 1 {
		conc = 1
	}

	return &Daemon{
		cfg:       deps.Config,
		store:     deps.Store,
		tangled:   deps.Tangled,
		workspace: deps.Workspace,
		runner:    deps.Runner,
		validator: val,
		logger:    logger,
		matcher:   scope.NewMatcher(resolved),
		sem:       make(chan struct{}, conc),
		prQueues:  make(map[string]*prQueue),
	}, nil
}

func (d *Daemon) jetstreamStreamKey() string {
	if len(d.cfg.Jetstream.FailoverHosts) > 0 {
		return streamKeyTime
	}
	return streamKeySeqPrefix + d.cfg.Jetstream.Host
}

// SubscribeJetstream validates and constructs the Jetstream v2 subscription
// client without opening a network connection until Events is iterated.
func (d *Daemon) SubscribeJetstream(ctx context.Context) (*jetstream.Client, string, error) {
	streamKey := d.jetstreamStreamKey()
	cursor := d.cfg.Jetstream.StartCursor
	if cursor == 0 {
		saved, err := d.store.GetCursor(ctx, streamKey)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, "", fmt.Errorf("load saved jetstream cursor %q: %w", streamKey, err)
		}
		if err == nil && saved.Seq > 0 {
			cursor = saved.Seq
			d.logger.Info("resuming jetstream v2 from saved cursor", "stream_key", streamKey, "cursor", cursor)
		}
	}

	opts := []jetstream.Option{
		jetstream.WithCollections(d.cfg.Jetstream.Collections),
		jetstream.WithKinds([]jetstream.Kind{jetstream.KindCommit}),
		jetstream.WithZstdCompression(d.cfg.Jetstream.Zstd),
		jetstream.WithLogger(d.logger),
	}
	if len(d.cfg.Jetstream.FailoverHosts) > 0 {
		// Failover across Jetstream v2 instances requires time-based cursors
		// because sequence numbers are instance-local.
		opts = append(opts,
			jetstream.WithCursorMode(jetstream.CursorTime),
			jetstream.WithFailoverHosts(d.cfg.Jetstream.FailoverHosts...),
		)
	}
	if d.cfg.Jetstream.APIKey != "" {
		opts = append(opts, jetstream.WithAPIKey(d.cfg.Jetstream.APIKey))
	}
	if cursor > 0 {
		opts = append(opts, jetstream.WithLiveCursor(cursor))
	}

	client, err := jetstream.Subscribe(d.cfg.Jetstream.Host, opts...)
	if err != nil {
		return nil, "", fmt.Errorf("subscribe jetstream %q: %w", d.cfg.Jetstream.Host, err)
	}
	return client, streamKey, nil
}

// Run subscribes to Jetstream v2 and processes matching Tangled PR events until
// ctx is cancelled, then waits for in-flight reviews to finish.
func (d *Daemon) Run(ctx context.Context) error {
	if requeued, err := d.store.RequeuePendingEvents(ctx); err != nil {
		return fmt.Errorf("requeue stale pending events: %w", err)
	} else if requeued > 0 {
		d.logger.Info("requeued stale pending events from previous run", "count", requeued)
	}
	if retrier, ok := d.tangled.(interface {
		RetryPendingAttestations(context.Context) (int, int, []string, error)
	}); ok {
		retried, pending, warnings, err := retrier.RetryPendingAttestations(ctx)
		if err != nil {
			d.logger.Warn("pending attestation retry failed", "err", err)
		} else if retried > 0 || pending > 0 {
			d.logger.Info("retried pending attestations", "retried", retried, "pending", pending)
		}
		for _, warn := range warnings {
			d.logger.Warn("pending attestation retry warning", "warning", warn)
		}
	}

	client, streamKey, err := d.SubscribeJetstream(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	d.logger.Info("watching jetstream v2",
		"host", d.cfg.Jetstream.Host,
		"failover_hosts", d.cfg.Jetstream.FailoverHosts,
		"stream_key", streamKey,
		"collections", d.cfg.Jetstream.Collections,
	)

	d.cursorMu.Lock()
	d.cursorStreamKey = streamKey
	d.activeBatch = nil
	d.cursorQueue = nil
	d.cursorMu.Unlock()

	for batch, err := range client.Events(ctx) {
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			if errors.Is(err, jetstream.ErrFatal) {
				d.wg.Wait()
				return fmt.Errorf("fatal jetstream error: %w", err)
			}
			d.logger.Warn("jetstream stream error; continuing", "err", err)
			continue
		}

		events := batch.Events()
		var lastWitnessed int64
		for i := range events {
			if events[i].WitnessedAtUS > lastWitnessed {
				lastWitnessed = events[i].WitnessedAtUS
			}
		}

		entry := d.beginBatch(batch.LastCursor(), lastWitnessed)
		for i := range events {
			d.HandleEvent(ctx, &events[i])
		}
		d.endBatchDispatch(entry)
	}

	d.logger.Info("shutting down daemon; waiting for in-flight reviews")
	d.wg.Wait()
	return nil
}

func (d *Daemon) beginBatch(cursor uint64, witnessed int64) *cursorBatch {
	if cursor == 0 {
		return nil
	}
	entry := &cursorBatch{
		cursor:    cursor,
		witnessed: witnessed,
		pending:   1, // held until synchronous batch dispatch finishes
	}
	d.cursorMu.Lock()
	d.cursorQueue = append(d.cursorQueue, entry)
	d.activeBatch = entry
	d.cursorMu.Unlock()
	return entry
}

func (d *Daemon) attachBatchJob() *cursorBatch {
	d.cursorMu.Lock()
	defer d.cursorMu.Unlock()
	if d.activeBatch == nil {
		return nil
	}
	d.activeBatch.pending++
	return d.activeBatch
}

func (d *Daemon) endBatchDispatch(entry *cursorBatch) {
	if entry == nil {
		return
	}
	d.cursorMu.Lock()
	if d.activeBatch == entry {
		d.activeBatch = nil
	}
	d.cursorMu.Unlock()
	d.finishBatchUnit(entry, false)
}

func (d *Daemon) finishBatchUnit(entry *cursorBatch, aborted bool) {
	if entry == nil {
		return
	}
	d.cursorMu.Lock()
	if aborted {
		entry.aborted = true
	}
	entry.pending--

	var (
		commitCursor    uint64
		commitWitnessed int64
		streamKey       = d.cursorStreamKey
	)
	for len(d.cursorQueue) > 0 {
		head := d.cursorQueue[0]
		if head.pending > 0 || head.aborted {
			break
		}
		commitCursor = head.cursor
		commitWitnessed = head.witnessed
		d.cursorQueue = d.cursorQueue[1:]
	}
	d.cursorMu.Unlock()

	if commitCursor > 0 && streamKey != "" {
		if err := d.store.SaveCursor(context.Background(), streamKey, commitCursor, commitWitnessed); err != nil {
			d.logger.Warn("failed to save jetstream cursor", "stream_key", streamKey, "cursor", commitCursor, "err", err)
		}
	}
}

// Wait blocks until all dispatched background review jobs have completed.
func (d *Daemon) Wait() {
	d.wg.Wait()
}

// ReviewOnce runs a single PR review synchronously for the given repository
// ("owner/repo" or repo DID) and ticket record key.
func (d *Daemon) ReviewOnce(ctx context.Context, repoRef, ticketRkey string) error {
	repoDID, err := d.resolveRepoRef(ctx, repoRef)
	if err != nil {
		return err
	}
	ticketURI := fmt.Sprintf("at://%s/%s/%s", repoDID, lex.CollectionTicket, ticketRkey)

	runCtx, cancel := context.WithTimeout(ctx, d.cfg.Daemon.ReviewTimeout)
	defer cancel()

	sess, err := d.executeJob(runCtx, ReviewJob{
		EventKey:   "manual:" + ticketURI,
		Trigger:    scope.TriggerNewPR,
		TicketURI:  ticketURI,
		RepoDID:    repoDID,
		TicketRkey: ticketRkey,
		Manual:     true,
	})
	if err != nil {
		return err
	}
	if sess != nil {
		if err := d.store.UpsertPRSession(context.Background(), *sess); err != nil {
			return fmt.Errorf("persist review session: %w", err)
		}
	}
	return nil
}

func (d *Daemon) resolveRepoRef(ctx context.Context, repoRef string) (string, error) {
	raw := strings.TrimSpace(repoRef)
	if ownerPart, slug, ok := strings.Cut(raw, "/"); ok {
		if ownerPart == "" || slug == "" {
			return "", fmt.Errorf("repo %q must be owner/repo or a repo DID", repoRef)
		}
		ownerDID, _, err := d.tangled.ResolveAccount(ctx, ownerPart)
		if err != nil {
			return "", fmt.Errorf("resolve repo owner %q: %w", ownerPart, err)
		}
		meta, err := d.tangled.GetRepoByName(ctx, ownerDID, slug)
		if err != nil {
			return "", fmt.Errorf("resolve repo %q: %w", repoRef, err)
		}
		return meta.RepoDID, nil
	}
	if strings.HasPrefix(raw, "did:") {
		if _, err := syntax.ParseDID(raw); err != nil {
			return "", fmt.Errorf("invalid repo DID %q: %w", raw, err)
		}
		return raw, nil
	}
	return "", fmt.Errorf("repo %q must be owner/repo or a repo DID", repoRef)
}

func (d *Daemon) prLockDir() string {
	if dir := strings.TrimSpace(d.cfg.Daemon.DataDir); dir != "" {
		return dir
	}
	if db := strings.TrimSpace(d.cfg.Daemon.StateDB); db != "" && db != ":memory:" {
		return filepath.Dir(db)
	}
	return strings.TrimSpace(d.cfg.Daemon.WorkspacesDir)
}
