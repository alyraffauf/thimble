package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluesky-social/jetstream"

	"github.com/alyraffauf/thimble/internal/agent"
	"github.com/alyraffauf/thimble/internal/atpref"
	"github.com/alyraffauf/thimble/internal/checks"
	"github.com/alyraffauf/thimble/internal/config"
	"github.com/alyraffauf/thimble/internal/lex"
	"github.com/alyraffauf/thimble/internal/lex/tangled"
	"github.com/alyraffauf/thimble/internal/metrics"
	"github.com/alyraffauf/thimble/internal/scope"
	"github.com/alyraffauf/thimble/internal/spindle"
	"github.com/alyraffauf/thimble/internal/store"
	"github.com/alyraffauf/thimble/internal/tangledclient"
	"github.com/alyraffauf/thimble/internal/workspace"
)

const (
	streamKeyTime              = "jetstream-v2-time"
	streamKeySeqPrefix         = "jetstream-v2-seq:"
	defaultMaintenanceInterval = 1 * time.Hour
)

// TangledAPI captures the Tangled and ATProto operations needed by the daemon.
type TangledAPI interface {
	ResolveAccount(ctx context.Context, raw string) (did, handle string, err error)
	GetRepoByName(ctx context.Context, ownerDID, name string) (tangledclient.RepoMeta, error)
	GetRepoManifest(ctx context.Context, repoDID string) (tangledclient.RepoMeta, error)
	GetTicketView(ctx context.Context, ticketURI string) (*tangled.TrackDefs_TicketViewDetailed, error)
	ViewTicket(ctx context.Context, repoRef, rkey string) (*tangledclient.TicketDetailView, error)
	GetPatch(ctx context.Context, patchURI string) (*tangled.ReviewPatch, error)
	ListPatches(ctx context.Context, ticketURI string, limit int64) (*tangledclient.PatchList, error)
	ListComments(ctx context.Context, ticketURI string, limit int64) ([]tangledclient.CommentInfo, error)
	GetCommentByURI(ctx context.Context, commentURI string) (*tangledclient.CommentInfo, error)
	GetRecordEditor(ctx context.Context, recordURI string, oldest bool) (editorDID, cid string, err error)
	IsCollaborator(ctx context.Context, repoDID, actorDID string) (bool, error)
	ListPipelinesForCommit(ctx context.Context, repoRef, commit string) (*tangledclient.PipelineListView, error)
	CollectPipelineLogs(ctx context.Context, repoRef, pipelineID string, opts spindle.LogCollectionOptions) (*spindle.LogCollectionResult, error)
	CommentOnPullRequest(ctx context.Context, repoRef, rkey, body string, opts tangledclient.CommentOptions) (*tangledclient.CreatedRecordResult, error)
}

// SpindleOpener optionally opens an operation-local Spindle client bound to
// one repository so CI enrichment avoids repeated DID/repo resolution.
type SpindleOpener interface {
	OpenRepoSpindle(ctx context.Context, repoRef string) (*tangledclient.RepoSpindle, error)
}

// AttestationRetrier optionally replays durably queued write attestations on
// daemon startup.
type AttestationRetrier interface {
	RetryPendingAttestations(ctx context.Context) (retried, remaining int, warnings []string, err error)
}

// WorkspacePreparer checks out a PR's commits into a local directory.
// StaticAnalyzer runs thimble's fixed analyzer set on a prepared workspace.
type StaticAnalyzer interface {
	Run(ctx context.Context, req checks.Request) checks.Report
}

type WorkspacePreparer interface {
	Prepare(ctx context.Context, req workspace.Request) (workspace.Prepared, error)
}

// WorktreeCleaner removes a PR's checked-out worktree once a review finishes
// so checked-out source trees do not accumulate on disk at rest.
type WorktreeCleaner interface {
	RemoveWorktree(ctx context.Context, repoDID, ticketRkey string) error
}

// WorkspacePruner optionally prunes orphaned PR worktrees and idle bare mirrors
// during periodic maintenance.
type WorkspacePruner interface {
	PruneWorkspaces(ctx context.Context, opts workspace.PruneOptions) (workspace.PruneStats, error)
}

// ReviewRunner runs a PR review session against a prepared workspace.
type ReviewRunner interface {
	RunReview(ctx context.Context, req agent.ReviewRequest) (agent.ReviewResult, error)
}

// reviewJob describes a single deduplicated PR review work item.
type reviewJob struct {
	EventKey          string
	Trigger           scope.TriggerKind
	TicketURI         string
	TicketRkey        string
	TriggerTicketCID  string
	PatchURI          string
	Patch             *tangled.ReviewPatch
	TriggerCommentURI string
	TriggerCommentCID string
	TriggerActor      string
	MentionCommand    scope.MentionCommand
	CreateRkey        string
	Manual            bool
}

// Dependencies wires external boundaries into the Daemon.
type Dependencies struct {
	Config          config.Config
	Store           *store.Store
	Tangled         TangledAPI
	SpindleOpener   SpindleOpener
	Attestations    AttestationRetrier
	Workspace       WorkspacePreparer
	WorktreeCleaner WorktreeCleaner
	WorkspacePruner WorkspacePruner
	Runner          ReviewRunner
	// Checks runs static analyzers before full reviews; nil disables them.
	Checks           StaticAnalyzer
	Validator        *lex.Validator
	Logger           *slog.Logger
	Metrics          *metrics.Metrics
	Version          string
	SkipScopeResolve bool
}

// Daemon watches Jetstream v2 for Tangled events, validates records against
// upstream lexicons, matches scope and @mention rules, and dispatches bounded
// per-PR review jobs.
type Daemon struct {
	cfg             config.Config
	store           *store.Store
	tangled         TangledAPI
	spindleOpener   SpindleOpener
	attestations    AttestationRetrier
	workspace       WorkspacePreparer
	worktreeCleaner WorktreeCleaner
	workspacePruner WorkspacePruner
	runner          ReviewRunner
	checks          StaticAnalyzer
	validator       *lex.Validator
	logger          *slog.Logger
	metrics         *metrics.Metrics

	matcher             *scope.Matcher
	sched               *scheduler
	ready               atomic.Bool
	draining            atomic.Bool
	jsConns             *jetstreamConnTracker
	maintenanceInterval time.Duration
	now                 func() time.Time

	// Retry policy for retryable events while their batch is held. Unexported
	// so tests can shorten intervals.
	eventRetryMin      time.Duration
	eventRetryMax      time.Duration
	eventRetryAttempts int
	eventRetryDeadline time.Duration
	queueFullRecheck   time.Duration

	// Bounded shutdown: postCancelGrace follows cancelJobs; cleanupBase is
	// cancelled at the shared shutdown deadline.
	postCancelGrace  time.Duration
	cleanupMu        sync.Mutex
	cleanupBase      context.Context
	cancelCleanup    context.CancelFunc
	shutdownDeadline time.Time
}

// New constructs a Daemon and resolves configured handles and repositories into
// canonical DIDs (unless Dependencies.SkipScopeResolve is set for one-shot reviews).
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
	m := deps.Metrics
	if m == nil {
		m = metrics.New(deps.Version)
	}

	var resolved scope.Resolved
	if !deps.SkipScopeResolve {
		var err error
		resolved, err = resolveScope(ctx, deps.Config, deps.Tangled)
		if err != nil {
			return nil, err
		}
	}

	d := &Daemon{
		cfg:                 deps.Config,
		store:               deps.Store,
		tangled:             deps.Tangled,
		spindleOpener:       deps.SpindleOpener,
		attestations:        deps.Attestations,
		workspace:           deps.Workspace,
		worktreeCleaner:     deps.WorktreeCleaner,
		workspacePruner:     deps.WorkspacePruner,
		runner:              deps.Runner,
		checks:              deps.Checks,
		validator:           val,
		logger:              logger,
		metrics:             m,
		matcher:             scope.NewMatcher(resolved),
		sched:               newScheduler(deps.Config.Daemon.Concurrency),
		maintenanceInterval: defaultMaintenanceInterval,
		now:                 time.Now,
		eventRetryMin:       defaultEventRetryMin,
		eventRetryMax:       defaultEventRetryMax,
		eventRetryAttempts:  defaultEventRetryAttempts,
		eventRetryDeadline:  defaultEventRetryDeadline,
		queueFullRecheck:    defaultQueueFullRecheck,
		postCancelGrace:     defaultPostCancelGrace,
	}
	d.jsConns = &jetstreamConnTracker{notify: d.setReady}
	return d, nil
}

// Metrics returns the Prometheus metrics collector owned by this daemon.
func (d *Daemon) Metrics() *metrics.Metrics {
	return d.metrics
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
			d.metrics.SetJetstreamCursor(cursor)
			d.logger.Info("resuming jetstream v2 from saved cursor", "stream_key", streamKey, "cursor", cursor)
		}
	}

	collections := d.cfg.Jetstream.Collections
	if len(collections) == 0 {
		collections = lex.WatchedCollections()
	}
	opts := []jetstream.Option{
		jetstream.WithCollections(collections),
		jetstream.WithKinds([]jetstream.Kind{jetstream.KindCommit}),
		jetstream.WithZstdCompression(d.cfg.Jetstream.Zstd),
		jetstream.WithLogger(d.logger),
		jetstream.WithHTTPClient(d.jetstreamHTTPClient()),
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

// Run acquires single-daemon ownership of the state directory, starts the
// optional health/metrics HTTP server, recovers stale pending work, starts
// periodic retention/worktree maintenance, and processes matching Tangled PR
// events from Jetstream v2 until ctx is cancelled.
func (d *Daemon) Run(ctx context.Context) error {
	unlockDaemon, err := acquireDaemonLock(d.prLockDir())
	if err != nil {
		return err
	}
	defer unlockDaemon()

	cancelCleanup := d.installCleanupBase(ctx)
	defer cancelCleanup()

	if d.jsConns == nil {
		d.jsConns = &jetstreamConnTracker{notify: d.setReady}
	}
	d.draining.Store(false)
	d.setReady(false)
	defer d.setReady(false)
	defer d.jsConns.setActive(false)

	_, stopHealth, err := d.startHealthServer(ctx)
	if err != nil {
		return err
	}
	defer stopHealth()

	requeued, err := d.store.RequeuePendingEvents(ctx)
	if err != nil {
		return fmt.Errorf("requeue stale pending events: %w", err)
	}
	if requeued > 0 {
		d.logger.Info("requeued stale pending events from previous run", "count", requeued)
	}

	d.retryStartupAttestations(ctx)

	client, streamKey, err := d.SubscribeJetstream(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	maintCtx, cancelMaint := context.WithCancel(ctx)
	var maintWG sync.WaitGroup
	maintWG.Go(func() {
		d.runMaintenanceLoop(maintCtx)
	})
	defer func() {
		cancelMaint()
		maintWG.Wait()
	}()

	collections := d.cfg.Jetstream.Collections
	if len(collections) == 0 {
		collections = lex.WatchedCollections()
	}
	d.logger.Info("watching jetstream v2",
		"host", d.cfg.Jetstream.Host,
		"failover_hosts", d.cfg.Jetstream.FailoverHosts,
		"stream_key", streamKey,
		"collections", collections,
	)

	d.sched.resetStream(streamKey)

	// Decouple dispatched review workers from the stream context so SIGTERM can
	// stop reading new Jetstream events immediately while giving in-flight
	// reviews up to daemon.shutdown_timeout to finish cleanly.
	jobCtx, cancelJobs := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelJobs()

	// Readiness follows the live websocket: the tracking transport marks the
	// daemon ready once a Jetstream upgrade succeeds (not when the loop starts)
	// and not-ready when that connection drops.
	d.jsConns.setActive(true)

	if err = d.consumeJetstream(ctx, jobCtx, client); err != nil {
		d.stopStream()
		d.drainInFlight(cancelJobs)
		return err
	}

	d.stopStream()
	d.drainInFlight(cancelJobs)
	return nil
}

func (d *Daemon) retryStartupAttestations(ctx context.Context) {
	if d.attestations == nil {
		return
	}
	const startupAttestationBatchLimit = 20
	attCtx, cancelAtt := context.WithTimeout(ctx, 1*time.Minute)
	var (
		retried  int
		pending  int
		warnings []string
		attErr   error
	)
	if batcher, ok := d.attestations.(interface {
		RetryPendingAttestationsBatch(ctx context.Context, maxItems int) (int, int, []string, error)
	}); ok {
		retried, pending, warnings, attErr = batcher.RetryPendingAttestationsBatch(attCtx, startupAttestationBatchLimit)
	} else {
		retried, pending, warnings, attErr = d.attestations.RetryPendingAttestations(attCtx)
	}
	cancelAtt()
	if attErr != nil {
		d.logger.Warn("pending attestation retry failed", "err", attErr)
	} else {
		d.metrics.RecordAttestations(retried, pending)
		if retried > 0 || pending > 0 {
			d.logger.Info("retried pending attestations", "retried", retried, "pending", pending)
		}
	}
	for _, warn := range warnings {
		d.logger.Warn("pending attestation retry warning", "warning", warn)
	}
}

func (d *Daemon) consumeJetstream(ctx, jobCtx context.Context, client *jetstream.Client) error {
	nowFn := d.now
	if nowFn == nil {
		nowFn = time.Now
	}

	for batch, err := range client.Events(ctx) {
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			// Reflect the transport's view: a reconnect may already have
			// produced a fresh live connection by the time this error surfaces.
			d.setReady(d.jsConns.connected())
			if errors.Is(err, jetstream.ErrFatal) {
				d.metrics.IncJetstreamError("fatal")
				return fmt.Errorf("fatal jetstream error: %w", err)
			}
			d.metrics.IncJetstreamError("stream")
			d.logger.Warn("jetstream stream error; continuing", "err", err)
			continue
		}

		// Fallback: a delivered batch proves the stream is live.
		d.setReady(true)
		d.metrics.IncJetstreamBatch()

		events := batch.Events()
		var lastWitnessed int64
		for i := range events {
			if events[i].WitnessedAtUS > lastWitnessed {
				lastWitnessed = events[i].WitnessedAtUS
			}
		}
		if lastWitnessed > 0 {
			d.metrics.SetJetstreamLag(nowFn().Sub(time.UnixMicro(lastWitnessed)))
		}

		entry := d.sched.beginBatch(batch.LastCursor(), lastWitnessed)
		var dispatchErr error
		for i := range events {
			if dispatchErr = d.dispatchEvent(ctx, jobCtx, &events[i], entry); dispatchErr != nil {
				// Hold the cursor below this batch so a restart (or the next
				// read after shutdown) replays it from the last durable cursor.
				d.sched.abortBatch(entry)
				break
			}
		}
		d.sched.endBatchDispatch(ctx, d, entry)
		if dispatchErr != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("event dispatch failed; restart to replay from held cursor: %w", dispatchErr)
		}
	}
	return nil
}

// stopStream marks the daemon not ready and stops connection callbacks from
// flipping readiness while it shuts down.
func (d *Daemon) stopStream() {
	d.jsConns.setActive(false)
	d.setReady(false)
}

func (d *Daemon) runMaintenanceLoop(ctx context.Context) {
	d.runMaintenance(ctx)
	interval := d.maintenanceInterval
	if interval <= 0 {
		interval = defaultMaintenanceInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.runMaintenance(ctx)
		}
	}
}

// runMaintenance prunes expired SQLite state and evicts stale PR worktrees.
func (d *Daemon) runMaintenance(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	now := time.Now
	if d.now != nil {
		now = d.now
	}

	if d.cfg.Daemon.RetentionDays > 0 && d.store != nil {
		cutoff := now().UTC().AddDate(0, 0, -d.cfg.Daemon.RetentionDays)
		stats, err := d.store.PruneRetention(ctx, cutoff)
		if err != nil {
			if ctx.Err() == nil {
				d.logger.Warn("state retention pruning failed", "err", err)
			}
		} else {
			d.metrics.RecordRetentionPrune(stats.Events, stats.Sessions, stats.Conversations, stats.Repos, stats.Commands)
			if stats.Events > 0 || stats.Sessions > 0 || stats.Conversations > 0 || stats.Repos > 0 || stats.Commands > 0 {
				d.logger.Info("pruned expired state",
					"retention_days", d.cfg.Daemon.RetentionDays,
					"events_deleted", stats.Events,
					"sessions_deleted", stats.Sessions,
					"conversations_deleted", stats.Conversations,
					"repos_deleted", stats.Repos,
					"body_commands_deleted", stats.Commands,
				)
			}
		}
	}

	if d.workspacePruner != nil && (d.cfg.Daemon.WorktreeTTL > 0 || d.cfg.Daemon.MirrorTTL > 0 || d.cfg.Daemon.MaxWorkspaceMB > 0) {
		stats, err := d.workspacePruner.PruneWorkspaces(ctx, workspace.PruneOptions{
			WorktreeTTL:       d.cfg.Daemon.WorktreeTTL,
			MirrorTTL:         d.cfg.Daemon.MirrorTTL,
			MaxWorkspaceBytes: d.cfg.Daemon.MaxWorkspaceBytes(),
			ActiveDirs:        d.sched.activeDirSnapshot(),
		})
		if err != nil {
			if ctx.Err() == nil {
				d.logger.Warn("workspace pruning failed", "err", err)
			}
		} else {
			d.metrics.RecordWorkspacePrune(stats.WorktreesEvicted, stats.MirrorsEvicted, stats.BytesReclaimed)
			if stats.WorktreesEvicted > 0 || stats.MirrorsEvicted > 0 {
				d.logger.Info("pruned stale workspaces",
					"worktrees_evicted", stats.WorktreesEvicted,
					"mirrors_evicted", stats.MirrorsEvicted,
					"bytes_reclaimed", stats.BytesReclaimed,
				)
			}
		}
	}
}

// Wait blocks until all dispatched background review jobs have completed.
func (d *Daemon) Wait() {
	d.sched.wait()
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

	job := reviewJob{
		EventKey:   "manual:" + ticketURI,
		Trigger:    scope.TriggerNewPR,
		TicketURI:  ticketURI,
		TicketRkey: ticketRkey,
		Manual:     true,
	}
	_, err = d.runLockedJob(runCtx, job, false)
	return err
}

func (d *Daemon) resolveRepoRef(ctx context.Context, repoRef string) (string, error) {
	parsed, err := atpref.ParseRepoRef(repoRef)
	if err != nil {
		return "", err
	}
	if parsed.IsDID() {
		return parsed.DID, nil
	}
	ownerDID, _, err := d.tangled.ResolveAccount(ctx, parsed.Owner)
	if err != nil {
		return "", fmt.Errorf("resolve repo owner %q: %w", parsed.Owner, err)
	}
	meta, err := d.tangled.GetRepoByName(ctx, ownerDID, parsed.Slug)
	if err != nil {
		return "", fmt.Errorf("resolve repo %q: %w", repoRef, err)
	}
	return meta.RepoDID, nil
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
