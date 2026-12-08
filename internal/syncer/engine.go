package syncer

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"portexa/internal/accounts"
	"portexa/internal/storage"
	"portexa/mt4"
	"portexa/mt5"
)

const (
	defaultSnapshotTimeout   = 20 * time.Second
	defaultHistoryTimeout    = 40 * time.Second
	defaultDialTimeout       = 3500 * time.Millisecond
	defaultStorageFatalLimit = 5
	liveScheduleTick         = 200 * time.Millisecond
)

type Fetcher func(context.Context, mt4.Config, mt4.Options) (mt4.Result, error)

type Options struct {
	Interval                time.Duration // Optional process override; zero uses persisted collection settings.
	Timeout                 time.Duration
	DialTimeout             time.Duration // Independent TCP dial timeout for fast dead-endpoint failover (default 3.5s).
	HistoryTimeout          time.Duration // Independent timeout budget for history/daily/clock tasks (default 40s).
	LiveInterval            time.Duration // High-frequency live watch cadence when subscribers are active (default 2.5s).
	HedgeDelay              time.Duration // Delay before launching a hedged request to the next healthy endpoint (default 2.5s).
	Workers                 int
	Logger                  *slog.Logger
	HistoryInterval         time.Duration
	FetchMT5                func(context.Context, mt5.Config) (mt5.Result, error)
	FetchMT5WithOptions     func(context.Context, mt5.Config, mt5.SnapshotOptions) (mt5.Result, error)
	FetchMT5History         func(context.Context, mt5.Config, mt5.HistoryRange) (mt5.HistoryResult, error)
	FetchMT5HistoryWithOpts func(context.Context, mt5.Config, mt5.HistoryRange, mt5.HistoryOptions) (mt5.HistoryResult, error)
	FetchMT4WithMeta        MT4FetchAdapter
	FetchMT5WithMeta        MT5FetchAdapter
	PhaseObserver           PhaseObserver
	StorageErrors           *StorageErrorClassifier
	NetErrorClassifier      func(error) string
	CircuitFailureThreshold int
	CircuitCooldowns        []time.Duration
	StorageFatalThreshold   int
	MetricsInterval         time.Duration
	WALBytesProvider        func() int64
	HealthNow               func() time.Time
	OpenMT4Session          MT4SessionOpener
	OpenMT5Session          MT5SessionOpener
	StreamReconcileInterval time.Duration
	StreamGracePeriod       time.Duration
	StreamTickThrottle      time.Duration
	StreamCooldowns         []time.Duration
	StreamWatchCheckPeriod  time.Duration
}

type Engine struct {
	accounts           *accounts.Service
	fetch              Fetcher
	fetchMT5           func(context.Context, mt5.Config) (mt5.Result, error)
	fetchMT5WithOpts   func(context.Context, mt5.Config, mt5.SnapshotOptions) (mt5.Result, error)
	fetchMT5History    func(context.Context, mt5.Config, mt5.HistoryRange, mt5.HistoryOptions) (mt5.HistoryResult, error)
	fetchMT4Meta       MT4FetchAdapter
	fetchMT5Meta       MT5FetchAdapter
	caches             *protocolCacheStore
	phaseObserver      PhaseObserver
	storageErrors      StorageErrorClassifier
	netErrClassifier   func(error) string
	interval           time.Duration
	timeout            time.Duration
	dialTimeout        time.Duration
	historyTimeout     time.Duration
	liveInterval       time.Duration
	hedgeDelay         time.Duration
	metricsInterval    time.Duration
	walBytesFn         func() int64
	storageFatalLimit  int
	sem                chan struct{}
	liveSem            chan struct{}
	historySem         chan struct{}
	wake               chan struct{}
	mu                 sync.Mutex
	snapshotActive     map[string]context.CancelFunc
	liveActive         map[string]context.CancelFunc
	historyActive      map[string]context.CancelFunc
	historyKind        map[string]string
	historyRunID       map[string]string
	historyProtocol    map[string]string
	historyYielded     map[string]bool
	liveWatch          map[string]*liveWatchStatus
	storageFailures    int
	storageBackoffAt   time.Time
	wg                 sync.WaitGroup
	fatal              chan error
	logger             *slog.Logger
	historyInterval    time.Duration
	nextTimeRefresh    time.Time
	nextLearningReview time.Time
	learningActive     bool
	health             *EndpointHealthTracker
	metrics            *collectorMetrics
	streams            *streamManager
}

func New(service *accounts.Service, fetch Fetcher, options Options) *Engine {
	customMT4Fetch := fetch != nil || options.FetchMT4WithMeta != nil
	customMT5Fetch := options.FetchMT5 != nil || options.FetchMT5WithOptions != nil || options.FetchMT5WithMeta != nil
	if fetch == nil {
		fetch = mt4.Fetch
	}
	fetchMT5WithOpts := options.FetchMT5WithOptions
	if fetchMT5WithOpts == nil && options.FetchMT5 == nil {
		fetchMT5WithOpts = mt5.FetchWithOptions
	}
	fetchMT5History := mt5.FetchHistoryWithOptions
	if options.FetchMT5HistoryWithOpts != nil {
		fetchMT5History = options.FetchMT5HistoryWithOpts
	} else if options.FetchMT5History != nil {
		fetchMT5History = func(ctx context.Context, cfg mt5.Config, window mt5.HistoryRange, _ mt5.HistoryOptions) (mt5.HistoryResult, error) {
			return options.FetchMT5History(ctx, cfg, window)
		}
	}
	explicitTimeout := options.Timeout > 0
	if options.Timeout <= 0 {
		options.Timeout = defaultSnapshotTimeout
	}
	dialTimeout := options.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = defaultDialTimeout
	}
	historyTimeout := options.HistoryTimeout
	if historyTimeout <= 0 {
		if explicitTimeout && options.Timeout < defaultSnapshotTimeout {
			// Respect tight explicit timeouts passed by unit tests.
			historyTimeout = options.Timeout
		} else {
			historyTimeout = defaultHistoryTimeout
		}
	}
	liveInterval := options.LiveInterval
	if liveInterval <= 0 {
		liveInterval = accounts.DefaultLiveCadence
	}
	hedgeDelay := options.HedgeDelay
	if hedgeDelay <= 0 {
		hedgeDelay = defaultHedgeDelay
	}
	if options.Workers <= 0 {
		options.Workers = 10
	}
	if options.Logger == nil {
		options.Logger = slog.New(slog.DiscardHandler)
	}
	if options.HistoryInterval <= 0 {
		options.HistoryInterval = 5 * time.Minute
	}
	metricsInterval := options.MetricsInterval
	if metricsInterval <= 0 {
		metricsInterval = metricsSummaryInterval
	}
	fatalLimit := options.StorageFatalThreshold
	if fatalLimit <= 0 {
		fatalLimit = defaultStorageFatalLimit
	}
	storageClassifier := StorageErrorClassifier{
		Classify:    DefaultClassifyStorageError,
		IsTransient: DefaultIsTransientStorageError,
	}
	if options.StorageErrors != nil {
		if options.StorageErrors.Classify != nil {
			storageClassifier.Classify = options.StorageErrors.Classify
		}
		if options.StorageErrors.IsTransient != nil {
			storageClassifier.IsTransient = options.StorageErrors.IsTransient
		}
	}
	health := NewEndpointHealthTracker(EndpointHealthOptions{
		FailureThreshold: options.CircuitFailureThreshold,
		Cooldowns:        options.CircuitCooldowns,
		Now:              options.HealthNow,
	})
	if service != nil {
		service.SetEndpointHealthStore(health)
	}
	openMT4 := options.OpenMT4Session
	if openMT4 == nil && !customMT4Fetch {
		openMT4 = func(ctx context.Context, cfg mt4.Config, opts mt4.SessionOptions) (MT4StreamSession, error) {
			return mt4.OpenSession(ctx, cfg, opts)
		}
	}
	openMT5 := options.OpenMT5Session
	if openMT5 == nil && !customMT5Fetch {
		openMT5 = func(ctx context.Context, cfg mt5.Config, opts mt5.SessionOptions) (MT5StreamSession, error) {
			return mt5.OpenSession(ctx, cfg, opts)
		}
	}
	engine := &Engine{
		accounts:          service,
		fetch:             fetch,
		fetchMT5:          options.FetchMT5,
		fetchMT5WithOpts:  fetchMT5WithOpts,
		fetchMT5History:   fetchMT5History,
		fetchMT4Meta:      options.FetchMT4WithMeta,
		fetchMT5Meta:      options.FetchMT5WithMeta,
		caches:            newProtocolCacheStore(),
		phaseObserver:     options.PhaseObserver,
		storageErrors:     storageClassifier,
		netErrClassifier:  options.NetErrorClassifier,
		interval:          options.Interval,
		timeout:           options.Timeout,
		dialTimeout:       dialTimeout,
		historyTimeout:    historyTimeout,
		liveInterval:      liveInterval,
		hedgeDelay:        hedgeDelay,
		metricsInterval:   metricsInterval,
		walBytesFn:        options.WALBytesProvider,
		storageFatalLimit: fatalLimit,
		sem:               make(chan struct{}, options.Workers),
		liveSem:           make(chan struct{}, options.Workers),
		historySem:        make(chan struct{}, 2),
		wake:              make(chan struct{}, 1),
		snapshotActive:    map[string]context.CancelFunc{},
		liveActive:        map[string]context.CancelFunc{},
		historyActive:     map[string]context.CancelFunc{},
		historyKind:       map[string]string{},
		historyRunID:      map[string]string{},
		historyProtocol:   map[string]string{},
		historyYielded:    map[string]bool{},
		liveWatch:         map[string]*liveWatchStatus{},
		fatal:             make(chan error, 1),
		logger:            options.Logger.With("component", "syncer"),
		historyInterval:   options.HistoryInterval,
		health:            health,
		metrics:           newCollectorMetrics(),
	}
	engine.streams = newStreamManager(engine, streamManagerConfig{
		openMT4:           openMT4,
		openMT5:           openMT5,
		reconcileInterval: options.StreamReconcileInterval,
		gracePeriod:       options.StreamGracePeriod,
		tickThrottle:      options.StreamTickThrottle,
		watchCheckPeriod:  options.StreamWatchCheckPeriod,
		cooldowns:         options.StreamCooldowns,
		now:               options.HealthNow,
	})
	return engine
}

// ActiveStreamCount reports the number of currently connected persistent sessions.
func (e *Engine) ActiveStreamCount() int {
	if e.streams == nil {
		return 0
	}
	return e.streams.ActiveCount()
}

// Health exposes the endpoint health & circuit tracker for diagnostics and tests.
func (e *Engine) Health() *EndpointHealthTracker {
	return e.health
}

// MT4TableCache returns the thread-safe per-(server_id, endpoint_id) MT4 table cache.
func (e *Engine) MT4TableCache(serverID, endpointID string) *mt4.TableCache {
	return e.caches.MT4(serverID, endpointID)
}

// MT5MarketCache returns the thread-safe per-(server_id, endpoint_id) MT5 catalog cache.
func (e *Engine) MT5MarketCache(serverID, endpointID string) *mt5.MarketCache {
	return e.caches.MT5(serverID, endpointID)
}

// Run is called once; cancellation drains every active Fetch before it returns.
func (e *Engine) Run(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	defer func() {
		if e.accounts != nil {
			e.accounts.LiveHub().SetOnSubscriberChange(nil)
		}
		if e.streams != nil {
			e.streams.StopAll()
		}
		cancel()
		e.wg.Wait()
	}()
	if err := e.accounts.Recover(ctx); err != nil {
		return err
	}
	e.accounts.LiveHub().SetOnSubscriberChange(e.onLiveSubscriberChange)
	e.nextTimeRefresh = time.Now().Add(30 * time.Second)

	regularTicker := time.NewTicker(time.Second)
	defer regularTicker.Stop()
	liveTicker := time.NewTicker(liveScheduleTick)
	defer liveTicker.Stop()
	metricsTicker := time.NewTicker(e.metricsInterval)
	defer metricsTicker.Stop()

	e.schedule(ctx)
	e.scheduleLive(ctx)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-regularTicker.C:
			e.schedule(ctx)
			e.scheduleLive(ctx)
		case <-liveTicker.C:
			if e.hasWatchedAccounts() {
				e.scheduleLive(ctx)
			}
		case <-e.wake:
			e.schedule(ctx)
			e.scheduleLive(ctx)
		case now := <-metricsTicker.C:
			e.emitMetricsSummary(now)
		case err := <-e.fatal:
			return err
		}
	}
}

func (e *Engine) Wake() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

func (e *Engine) Cancel(id string) {
	if e.streams != nil {
		e.streams.Stop(id, "canceled")
	}
	e.mu.Lock()
	if cancel := e.snapshotActive[id]; cancel != nil {
		cancel()
	}
	if cancel := e.liveActive[id]; cancel != nil {
		cancel()
	}
	if cancel := e.historyActive[id]; cancel != nil {
		cancel()
	}
	e.mu.Unlock()
	if e.accounts != nil {
		e.accounts.LiveHub().ClearAccount(id)
		e.accounts.Coalescer().Clear(id)
	}
	e.Wake()
}

func (e *Engine) storageBackedOff(now time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return !e.storageBackoffAt.IsZero() && now.Before(e.storageBackoffAt)
}

func (e *Engine) schedule(ctx context.Context) {
	now := time.Now()
	if e.storageBackedOff(now) {
		return
	}
	if !now.Before(e.nextTimeRefresh) {
		if err := e.accounts.RefreshServerTimes(ctx); err != nil {
			if ctx.Err() == nil {
				e.handleStorageError("refresh_server_times", err)
			}
			return
		}
		e.recordStorageSuccess()
		e.nextTimeRefresh = time.Now().Add(30 * time.Second)
	}
	e.scheduleRestLearning(ctx)
	e.scheduleSnapshots(ctx)
	e.scheduleClock(ctx)
	e.scheduleDaily(ctx)
	e.scheduleHistory(ctx)
}

func (e *Engine) scheduleSnapshots(ctx context.Context) {
	ids, err := e.accounts.Due(ctx, time.Now().UnixMilli(), 200)
	if err != nil {
		if ctx.Err() == nil {
			e.handleStorageError("schedule_snapshots", err)
		}
		return
	}
	e.recordStorageSuccess()
	now := time.Now()
	for i, id := range ids {
		if ctx.Err() != nil {
			return
		}
		e.mu.Lock()
		if e.snapshotActive[id] != nil || e.liveActive[id] != nil {
			e.mu.Unlock()
			continue
		}
		if cancelHistory := e.historyActive[id]; cancelHistory != nil {
			alreadyYielded := e.historyYielded[id]
			e.historyYielded[id] = true
			kind := e.historyKind[id]
			runID := e.historyRunID[id]
			proto := e.historyProtocol[id]
			cancelHistory()
			e.mu.Unlock()
			if !alreadyYielded {
				e.logger.Info("history_yielded",
					"account_id", id,
					"run_id", runID,
					"kind", kind,
					"protocol", proto,
				)
			}
			continue
		}
		select {
		case e.sem <- struct{}{}:
		default:
			pending := len(ids) - i
			e.mu.Unlock()
			if e.metrics.allowSaturatedLog("snapshot", now) {
				e.logger.Warn("sync_worker_saturated", "channel", "snapshot", "capacity", cap(e.sem), "pending_count", pending)
			}
			return
		}
		jobCtx, cancel := context.WithTimeout(ctx, e.timeout)
		e.snapshotActive[id] = cancel
		e.wg.Add(1)
		e.mu.Unlock()
		go e.runOne(jobCtx, id)
	}
}

func (e *Engine) runOne(ctx context.Context, id string) {
	defer func() {
		e.mu.Lock()
		if cancel := e.snapshotActive[id]; cancel != nil {
			cancel()
			delete(e.snapshotActive, id)
		}
		e.mu.Unlock()
		<-e.sem
		e.wg.Done()
	}()
	job, err := e.accounts.Claim(ctx, id)
	if err != nil {
		if accounts.IsBrokenGate(err) {
			e.logger.Warn("sync_gate_unavailable", "account_id", id)
			endCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := e.accounts.DisableBrokenGate(endCtx, id, job.Account.ConfigVersion); err != nil && !errors.Is(err, storage.ErrNotFound) {
				e.handleStorageError("disable_broken_gate_snapshot", err)
			}
		} else if !errors.Is(err, accounts.ErrPaused) && !errors.Is(err, storage.ErrNotFound) && ctx.Err() == nil {
			e.handleStorageError("claim_snapshot", err)
		}
		return
	}
	e.recordStorageSuccess()
	from := time.Now()
	proto := "mt4"
	if job.MT5Config != nil {
		proto = "mt5"
	}
	logger := e.logger.With("account_id", id, "run_id", job.Run.ID, "protocol", proto)
	logger.Info("sync_started", "attempt", job.Run.Attempt, "due_at_ms", job.Run.DueAtMS,
		"schedule_delay_ms", max(int64(0), *job.Run.StartedAtMS-job.Run.DueAtMS))
	snapshot, positions, outcome, err := e.readSnapshot(ctx, &job, from)
	finished := time.Now()
	elapsed := finished.Sub(from)
	failure := classify(err)
	if job.MT5Config != nil && err != nil {
		failure = classifyMT5(err)
	}
	if err == nil {
		if e.interval > 0 {
			err = e.accounts.Publish(ctx, job, snapshot, positions, accounts.NextSnapshotAt(id, finished, e.interval).UnixMilli())
		} else {
			err = e.accounts.PublishScheduled(ctx, job, snapshot, positions)
		}
		if err != nil {
			failure = classify(err)
		}
	}
	e.metrics.recordOutcome(err == nil, elapsed, false, err == nil)
	if err != nil {
		level := slog.LevelWarn
		if failure.Canceled {
			level = slog.LevelInfo
		}
		failAttrs := append([]any{
			"code", failure.Code,
			"operation", failure.Operation,
			"permanent", failure.Permanent,
			"canceled", failure.Canceled,
			"attempt", job.Run.Attempt,
			"duration_ms", elapsed.Milliseconds(),
			"endpoint_slot", outcome.EndpointSlot,
			"endpoint_revision", outcome.EndpointRevision,
			"attempts", outcome.Attempts,
		}, outcome.logAttrs()...)
		logger.Log(ctx, level, "sync_failed", failAttrs...)
		endCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		delay := accounts.SnapshotRetryDelay(failure, job.Account.FailureCount)
		next := finished.Add(delay).UnixMilli()
		if scheduled, failErr := e.accounts.Fail(endCtx, job, failure, next); failErr != nil {
			e.handleStorageError("fail_snapshot", failErr)
		} else {
			e.recordStorageSuccess()
			if scheduled {
				logger.Info("sync_retry_scheduled", "code", failure.Code, "operation", failure.Operation,
					"failure_count", job.Account.FailureCount+1, "retry_delay_ms", delay.Milliseconds(), "next_retry_at_ms", next)
			}
		}
	} else {
		e.recordStorageSuccess()
		okAttrs := append([]any{
			"duration_ms", elapsed.Milliseconds(),
			"recovered", job.Account.FailureCount > 0,
			"previous_failure_count", job.Account.FailureCount,
			"endpoint_slot", outcome.EndpointSlot,
			"endpoint_revision", outcome.EndpointRevision,
			"attempts", outcome.Attempts,
		}, outcome.logAttrs()...)
		logger.Info("sync_completed", okAttrs...)
	}
}

func (e *Engine) callMT4Fetch(ctx context.Context, account storage.Account, ep endpointAttempt, opts mt4.Options) (mt4.Result, error) {
	cache := e.caches.MT4(account.ServerID, ep.ID)
	if opts.TableCache == nil {
		opts.TableCache = cache
	}
	if opts.DialTimeout <= 0 {
		opts.DialTimeout = e.dialTimeout
	}
	origOnPhase := opts.OnPhase
	opts.OnPhase = func(ev mt4.PhaseEvent) {
		if origOnPhase != nil {
			origOnPhase(ev)
		}
		if ep.telemetry != nil {
			ep.telemetry.recordMT4Phase(ev)
		}
		if e.phaseObserver != nil {
			e.phaseObserver(PhaseEvent{
				Protocol:     "mt4",
				AccountID:    account.ID,
				EndpointSlot: ep.slot,
				Phase:        string(ev.Phase),
				Duration:     ev.Duration,
				CacheHit:     ev.CacheHit,
				PayloadBytes: ev.PayloadBytes,
				NetErrClass:  string(ev.NetErrClass),
			})
		}
	}
	var res mt4.Result
	var err error
	if e.fetchMT4Meta != nil {
		res, err = e.fetchMT4Meta(ctx, ep.MT4, opts, MT4FetchContext{
			AccountID:    account.ID,
			ServerID:     account.ServerID,
			EndpointID:   ep.ID,
			EndpointSlot: ep.slot,
			TableCache:   opts.TableCache,
			OnPhase:      e.phaseObserver,
		})
	} else {
		res, err = e.fetch(ctx, ep.MT4, opts)
	}
	ep.telemetry.recordMT4Outcome(res, err, e.netErrClassForProtocol("mt4", err))
	return res, err
}

func (e *Engine) callMT5Fetch(ctx context.Context, account storage.Account, ep endpointAttempt) (mt5.Result, error) {
	cache := e.caches.MT5(account.ServerID, ep.ID)
	snapOpts := mt5.SnapshotOptions{
		Cache:       cache,
		DialTimeout: e.dialTimeout,
		OnPhase: func(ev mt5.SnapshotPhaseEvent) {
			if ep.telemetry != nil {
				ep.telemetry.recordMT5SnapshotPhase(ev)
			}
			if e.phaseObserver != nil {
				e.phaseObserver(PhaseEvent{
					Protocol:       "mt5",
					AccountID:      account.ID,
					EndpointSlot:   ep.slot,
					Phase:          string(ev.Phase),
					Duration:       ev.Duration,
					CacheHit:       ev.CatalogMode == mt5.CatalogModeCached,
					CatalogMode:    string(ev.CatalogMode),
					PayloadBytes:   ev.PayloadBytes,
					PositionsCount: ev.PositionsCount,
					NetErrClass:    string(ev.NetErrClass),
					Detail:         ev.Detail,
				})
			}
		},
	}
	var res mt5.Result
	var err error
	if e.fetchMT5Meta != nil {
		res, err = e.fetchMT5Meta(ctx, *ep.MT5, MT5FetchContext{
			AccountID:    account.ID,
			ServerID:     account.ServerID,
			EndpointID:   ep.ID,
			EndpointSlot: ep.slot,
			MarketCache:  cache,
			OnPhase:      e.phaseObserver,
		})
	} else if e.fetchMT5WithOpts != nil {
		res, err = e.fetchMT5WithOpts(ctx, *ep.MT5, snapOpts)
	} else {
		res, err = e.fetchMT5(ctx, *ep.MT5)
	}
	ep.telemetry.recordMT5Outcome(res, err, e.netErrClassForProtocol("mt5", err), mt5.ErrorDetail(err))
	return res, err
}

func (e *Engine) readSnapshot(ctx context.Context, job *accounts.Job, from time.Time) (storage.Snapshot, []storage.Position, collectOutcome, error) {
	target := accounts.CollectionTarget{ID: job.Run.EndpointID, Revision: job.EndpointRevision, MT4: job.Config, MT5: job.MT5Config}
	sample, outcome := collectHedged[liveSample](e, ctx, job.Account, &storage.SyncRun{}, job.Run.ID, "snapshot", target, job.Backups,
		func(attempt context.Context, ep endpointAttempt) (liveSample, error) {
			started := time.Now()
			res := liveSample{started: started}
			var err error
			if ep.MT5 != nil {
				res.mt5, err = e.callMT5Fetch(attempt, job.Account, ep)
			} else {
				res.mt4, err = e.callMT4Fetch(attempt, job.Account, ep, mt4.Options{})
			}
			return res, err
		})
	clearTargetSecrets(&target)
	job.Run.EndpointID = outcome.EndpointID
	job.EndpointRevision = outcome.EndpointRevision
	job.Config.Password = ""
	if job.MT5Config != nil {
		job.MT5Config.Password = ""
	}
	if outcome.Err != nil {
		return storage.Snapshot{}, nil, outcome, outcome.Err
	}
	started := sample.started
	if started.IsZero() {
		started = from
	}
	var snap storage.Snapshot
	var pos []storage.Position
	var convErr error
	if job.MT5Config != nil {
		snap, pos, convErr = convertMT5(*job, sample.mt5, started.UnixMilli(), time.Now().UnixMilli())
	} else {
		snap, pos, convErr = Convert(*job, sample.mt4, started.UnixMilli(), time.Now().UnixMilli())
	}
	return snap, pos, outcome, convErr
}

func (e *Engine) recordStorageSuccess() {
	e.mu.Lock()
	e.storageFailures = 0
	e.storageBackoffAt = time.Time{}
	e.mu.Unlock()
}

func (e *Engine) handleStorageError(caller string, err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	errClass := e.storageErrors.Classify(err)
	if errClass == "" {
		errClass = "other"
	}
	if errClass == "canceled" {
		return
	}
	if !e.storageErrors.IsTransient(err) {
		e.stopForStorageFailure(caller, errClass)
		return
	}
	e.mu.Lock()
	e.storageFailures++
	consecutive := e.storageFailures
	backoff := storageTransientBackoff(consecutive)
	e.storageBackoffAt = time.Now().Add(backoff)
	e.mu.Unlock()

	e.logger.Warn("sync_storage_transient",
		"caller", caller,
		"err_class", errClass,
		"consecutive_failures", consecutive,
		"backoff_ms", backoff.Milliseconds(),
	)
	if consecutive >= e.storageFatalLimit {
		e.stopForStorageFailure(caller, errClass)
	}
}

func storageTransientBackoff(consecutive int) time.Duration {
	switch consecutive {
	case 1:
		return 200 * time.Millisecond
	case 2:
		return 500 * time.Millisecond
	case 3:
		return time.Second
	case 4:
		return 2 * time.Second
	default:
		return 5 * time.Second
	}
}

func (e *Engine) stopForStorageFailure(caller, errClass string) {
	// Do not leave an apparently running account stuck behind its durable lock.
	// The supervisor restarts the service; Recover marks unfinished runs interrupted.
	select {
	case e.fatal <- errors.New("快照调度无法持久化状态，已停止；请检查数据库并重启服务"):
		e.logger.Error("sync_storage_failed", "caller", caller, "err_class", errClass)
	default:
	}
}

func classify(err error) accounts.Failure {
	failure := accounts.Failure{Code: "snapshot_invalid", Operation: "snapshot"}
	var protocol *mt4.Error
	if errors.As(err, &protocol) {
		failure.Code, failure.Operation = string(protocol.Code), protocol.Operation
		if protocol.Code == mt4.ServerRejected {
			status := int(protocol.Status)
			failure.Status = &status
		}
		switch protocol.Code {
		case mt4.InvalidConfig, mt4.ReadOnlyRequired, mt4.UnsupportedBuild, mt4.UnsupportedProtocol, mt4.ServerRejected, mt4.ResourceLimit:
			failure.Permanent = true
		}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, storage.ErrConflict) || errors.Is(err, accounts.ErrEndpoint) {
		failure.Canceled = true
		failure.Code = "configuration_changed"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		failure.Code = "timeout"
	}
	return failure
}

func (e *Engine) scheduleRestLearning(ctx context.Context) {
	e.mu.Lock()
	if e.learningActive || time.Now().Before(e.nextLearningReview) {
		e.mu.Unlock()
		return
	}
	e.learningActive = true
	e.nextLearningReview = time.Now().Add(time.Minute)
	e.wg.Add(1)
	e.mu.Unlock()
	go func() {
		defer func() { e.mu.Lock(); e.learningActive = false; e.mu.Unlock(); e.wg.Done() }()
		reviewCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := e.accounts.ReviewRestLearning(reviewCtx); err != nil && ctx.Err() == nil {
			e.logger.Warn("market_learning_review_deferred")
		}
	}()
}
