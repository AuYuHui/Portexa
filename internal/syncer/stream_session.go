package syncer

import (
	"context"
	"errors"
	"time"

	"portexa/internal/accounts"
	"portexa/internal/storage"
	"portexa/mt4"
	"portexa/mt5"
)

type openedStream struct {
	protocol   string
	endpointID string
	endpointRv int64
	slot       string
	openedAt   time.Time
	mt4Sess    MT4StreamSession
	mt5Sess    MT5StreamSession
}

func (s *openedStream) close() {
	if s.mt4Sess != nil {
		_ = s.mt4Sess.Close()
	}
	if s.mt5Sess != nil {
		_ = s.mt5Sess.Close()
	}
}

func (s *openedStream) err() error {
	if s.mt4Sess != nil {
		return s.mt4Sess.Err()
	}
	if s.mt5Sess != nil {
		return s.mt5Sess.Err()
	}
	return nil
}

func (s *openedStream) snapshot(spec accounts.LiveJobSpec, now time.Time) (storage.Snapshot, []storage.Position, []string, error) {
	runID := storage.NewID()
	fakeJob := accounts.Job{
		Account: spec.Account,
		Run:     storage.SyncRun{ID: runID, AccountID: spec.Account.ID, EndpointID: s.endpointID},
		EndpointRevision: s.endpointRv,
	}
	if s.protocol == "mt5" {
		fakeJob.MT5Config = &mt5.Config{}
		res := s.mt5Sess.Snapshot()
		snap, pos, err := convertMT5(fakeJob, res, now.UnixMilli(), now.UnixMilli())
		if err != nil {
			return storage.Snapshot{}, nil, nil, err
		}
		return snap, pos, positionSymbols(pos), nil
	}
	res := s.mt4Sess.Snapshot()
	snap, pos, err := Convert(fakeJob, res, now.UnixMilli(), now.UnixMilli())
	if err != nil {
		return storage.Snapshot{}, nil, nil, err
	}
	return snap, pos, positionSymbols(pos), nil
}

func (s *openedStream) subscribeSymbols(ctx context.Context, rawSymbols []string) ([]string, error) {
	symbols := uniqueSortedSymbols(rawSymbols)
	if len(symbols) == 0 {
		return nil, nil
	}
	if s.protocol == "mt4" {
		expanded := uniqueSortedSymbols(s.mt4Sess.ConversionSymbols(symbols))
		if len(expanded) > 0 {
			symbols = expanded
		}
		if err := s.mt4Sess.Subscribe(ctx, symbols); err != nil {
			return nil, err
		}
		return symbols, nil
	}
	if err := s.mt5Sess.Subscribe(ctx, symbols); err != nil {
		return nil, err
	}
	return symbols, nil
}

func (e *Engine) runStream(ctx context.Context, accountID string, ms *managedStream) {
	spec, err := e.accounts.LiveJob(ctx, accountID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			e.accounts.LiveHub().CloseAccount(accountID, "account_removed", "账户已删除")
			e.streams.scheduleDeferCooldown(accountID, 30*time.Second)
			return
		}
		if accounts.IsBrokenGate(err) {
			e.transitionLiveMode(accountID, accounts.StreamModePaused, false, "paused", false, 0, "gate_unavailable")
			e.streams.scheduleDeferCooldown(accountID, 30*time.Second)
			return
		}
		if ctx.Err() == nil {
			e.handleStorageError("stream_live_job", err)
			e.streams.scheduleDeferCooldown(accountID, 5*time.Second)
		}
		return
	}
	e.recordStorageSuccess()
	e.streams.clearPermanentIfChanged(accountID, spec.Account.ConfigVersion)

	if !e.streams.openerFor(spec.Protocol) {
		clearLiveSpecSecrets(&spec)
		e.streams.markUnsupported(accountID)
		ms.setExitAction(true, false)
		return
	}

	cadence := accounts.LiveCadence(spec.SyncEnabled, spec.MarketRest, e.liveInterval)
	if cadence == 0 {
		clearLiveSpecSecrets(&spec)
		mode := accounts.DeriveStreamMode(spec.SyncEnabled, spec.MarketRest, false)
		reason := "paused"
		syncState := "paused"
		if spec.MarketRest {
			reason = "market_rest"
			syncState = "succeeded"
		}
		e.transitionLiveMode(accountID, mode, spec.SyncEnabled, syncState, spec.MarketRest, 0, reason)
		e.streams.scheduleDeferCooldown(accountID, min(15*time.Second, e.streams.watchCheckPeriod*3))
		return
	}

	opened, openErr, permanentFailure := e.openStreamForSpec(ctx, spec)
	clearLiveSpecSecrets(&spec)
	if openErr != nil {
		if ctx.Err() != nil || ms.getStopReason() != "" {
			return
		}
		if permanentFailure {
			return
		}
		e.metrics.recordStreamDisconnect()
		cooldown := e.streams.scheduleCooldown(accountID)
		netClass := e.netErrClassForProtocol(spec.Protocol, openErr)
		e.logger.Warn("stream_session_disconnected",
			"account_id", accountID,
			"protocol", spec.Protocol,
			"endpoint_slot", accounts.EndpointSlot(spec.Account, spec.EndpointID),
			"uptime_ms", int64(0),
			"ticks_received", uint64(0),
			"trade_updates", uint64(0),
			"net_err_class", netClass,
			"fallback_to_polling", true,
			"cooldown_ms", cooldown.Milliseconds(),
		)
		ms.setExitAction(true, false)
		return
	}

	ms.markConnected(opened.protocol, opened.endpointID, opened.mt5Sess)
	e.streams.resetCooldown(accountID)
	defer func() {
		ms.clearConnected()
		opened.close()
	}()

	// If subscribers dropped to zero while we were connecting, start grace timer now.
	if e.accounts.LiveHub().SubscriberCount(accountID) == 0 {
		e.streams.OnSubscribersZero(accountID)
	}

	e.serveOpenedStream(ctx, accountID, &spec, opened, ms)
}

func (e *Engine) openStreamForSpec(ctx context.Context, spec accounts.LiveJobSpec) (*openedStream, error, bool) {
	isMT5 := spec.Protocol == "mt5"
	initial := accounts.CollectionTarget{
		ID:       spec.EndpointID,
		Revision: spec.EndpointRevision,
		MT4:      spec.Config,
		MT5:      spec.MT5Config,
	}
	defer clearTargetSecrets(&initial)

	candidateIDs := make([]string, 0, 1+len(spec.Backups))
	candidateIDs = append(candidateIDs, initial.ID)
	candidateIDs = append(candidateIDs, spec.Backups...)
	ranked := e.health.RankCandidates(spec.Account.ID, candidateIDs)

	var lastErr error
	for _, cand := range ranked {
		if ctx.Err() != nil {
			return nil, ctx.Err(), false
		}
		halfOpen := cand.State == circuitStateHalfOpen
		if halfOpen && !e.health.AcquireHalfOpen(spec.Account.ID, cand.EndpointID) {
			continue
		}
		var target accounts.CollectionTarget
		var err error
		if cand.EndpointID == initial.ID {
			target = cloneCollectionTarget(initial)
		} else {
			target, err = e.accounts.PrepareCollectionTarget(ctx, spec.Account, cand.EndpointID)
		}
		if err != nil {
			if halfOpen {
				e.health.ReleaseHalfOpen(spec.Account.ID, cand.EndpointID)
			}
			if errors.Is(err, accounts.ErrEndpoint) || errors.Is(err, accounts.ErrTarget) || errors.Is(err, storage.ErrNotFound) {
				continue
			}
			return nil, err, false
		}
		slot := accounts.EndpointSlot(spec.Account, target.ID)
		openCtx, cancel := context.WithTimeout(ctx, e.timeout)
		started := time.Now()
		var mt4Sess MT4StreamSession
		var mt5Sess MT5StreamSession
		if isMT5 {
			cache := e.caches.MT5(spec.Account.ServerID, target.ID)
			mt5Sess, err = e.streams.openMT5(openCtx, *target.MT5, mt5.SessionOptions{
				Cache:       cache,
				DialTimeout: e.dialTimeout,
				OnPhase: func(ev mt5.SnapshotPhaseEvent) {
					if e.phaseObserver != nil {
						e.phaseObserver(PhaseEvent{
							Protocol:       "mt5",
							AccountID:      spec.Account.ID,
							EndpointSlot:   slot,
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
			})
		} else {
			cache := e.caches.MT4(spec.Account.ServerID, target.ID)
			mt4Sess, err = e.streams.openMT4(openCtx, target.MT4, mt4.SessionOptions{
				TableCache:     cache,
				ConnectTimeout: e.timeout,
				DialTimeout:    e.dialTimeout,
				OnPhase: func(ev mt4.PhaseEvent) {
					if e.phaseObserver != nil {
						e.phaseObserver(PhaseEvent{
							Protocol:     "mt4",
							AccountID:    spec.Account.ID,
							EndpointSlot: slot,
							Phase:        string(ev.Phase),
							Duration:     ev.Duration,
							CacheHit:     ev.CacheHit,
							PayloadBytes: ev.PayloadBytes,
							NetErrClass:  string(ev.NetErrClass),
						})
					}
				},
			})
		}
		cancel()
		clearTargetSecrets(&target)
		elapsed := time.Since(started)

		if err == nil {
			tr := e.health.RecordSuccess(spec.Account.ID, target.ID, elapsed)
			e.logCircuitTransition(spec.Account, spec.Protocol, target, tr, accounts.Failure{}, "")
			opened := &openedStream{
				protocol:   spec.Protocol,
				endpointID: target.ID,
				endpointRv: target.Revision,
				slot:       slot,
				openedAt:   time.Now(),
				mt4Sess:    mt4Sess,
				mt5Sess:    mt5Sess,
			}
			e.logger.Info("stream_session_opened",
				"account_id", spec.Account.ID,
				"protocol", spec.Protocol,
				"endpoint_slot", slot,
				"endpoint_revision", target.Revision,
				"connect_ms", elapsed.Milliseconds(),
			)
			return opened, nil, false
		}

		lastErr = err
		failure := e.classifyForProtocol(isMT5, err)
		netClass := e.netErrClassForProtocol(spec.Protocol, err)
		if failure.Canceled || ctx.Err() != nil {
			if halfOpen {
				e.health.ReleaseHalfOpen(spec.Account.ID, target.ID)
			}
			return nil, err, false
		}
		connFail := collectionConnectionFailure(err)
		if connFail {
			tr := e.health.RecordFailureWithClass(spec.Account.ID, target.ID, elapsed, netClass)
			e.metrics.recordNetErr(netClass)
			e.logCircuitTransition(spec.Account, spec.Protocol, target, tr, failure, netClass)
			continue
		}
		e.metrics.recordNetErr(netClass)
		if halfOpen {
			e.health.ReleaseHalfOpen(spec.Account.ID, target.ID)
		}
		if isAccountPermanentStreamOpenError(isMT5, err, failure) {
			e.handleStreamPermanentFailure(spec, target.ID, slot, failure, netClass, 0, 0, 0)
			return nil, err, true
		}
		return nil, err, false
	}
	if lastErr == nil {
		lastErr = accounts.ErrEndpoint
	}
	return nil, lastErr, false
}

func (e *Engine) serveOpenedStream(ctx context.Context, accountID string, spec *accounts.LiveJobSpec, opened *openedStream, ms *managedStream) {
	var ticksReceived uint64
	var tradeUpdates uint64
	var subscribed []string
	var lastPublishAt time.Time
	var lastReconcileAt time.Time
	tickDirty := false

	var throttleTimer *time.Timer
	var throttleC <-chan time.Time
	stopThrottle := func() {
		if throttleTimer != nil {
			throttleTimer.Stop()
			throttleTimer = nil
		}
		throttleC = nil
		tickDirty = false
	}
	defer stopThrottle()

	ensureSubscriptions := func(symbols []string) error {
		needed := uniqueSortedSymbols(symbols)
		if len(needed) == 0 || subsetOfSorted(needed, subscribed) {
			return nil
		}
		// Always subscribe the union of current open position symbols so MT4's replace
		// semantics keep every active position quoted while MT5 remains idempotent.
		subCtx, cancel := context.WithTimeout(ctx, min(e.timeout, 10*time.Second))
		defer cancel()
		applied, err := opened.subscribeSymbols(subCtx, needed)
		if err != nil {
			return err
		}
		subscribed = uniqueSortedSymbols(applied)
		e.logger.Info("stream_session_subscribed",
			"account_id", accountID,
			"protocol", opened.protocol,
			"endpoint_slot", opened.slot,
			"symbol_count", len(subscribed),
		)
		return nil
	}

	publishCurrent := func() (stopReason string, err error) {
		now := time.Now()
		snap, pos, symbols, convErr := opened.snapshot(*spec, now)
		if convErr != nil {
			return "", convErr
		}
		stopReason, pubErr := e.publishStreamSnapshot(ctx, spec, opened, snap, pos, now)
		if pubErr != nil || stopReason != "" {
			return stopReason, pubErr
		}
		lastPublishAt = now
		if subErr := ensureSubscriptions(symbols); subErr != nil {
			return "", subErr
		}
		return "", nil
	}

	// Immediately publish the initial synchronized snapshot and subscribe open symbols.
	if stopReason, err := publishCurrent(); stopReason != "" {
		e.closeStreamGracefully(accountID, opened, ms, stopReason, ticksReceived, tradeUpdates)
		return
	} else if err != nil {
		e.handleStreamUnexpectedDrop(accountID, *spec, opened, ms, err, ticksReceived, tradeUpdates)
		return
	}

	watchTicker := time.NewTicker(e.streams.watchCheckPeriod)
	defer watchTicker.Stop()
	reconcileTicker := time.NewTicker(e.streams.reconcileInterval)
	defer reconcileTicker.Stop()

	var mt4Events <-chan mt4.StreamEvent
	var mt5Events <-chan mt5.StreamEvent
	if opened.mt4Sess != nil {
		mt4Events = opened.mt4Sess.Events()
	}
	if opened.mt5Sess != nil {
		mt5Events = opened.mt5Sess.Events()
	}

	minResyncGap := min(e.streams.reconcileInterval/2, 10*time.Second)
	if minResyncGap < 10*time.Millisecond {
		minResyncGap = 10 * time.Millisecond
	}

	triggerReconcile := func(trigger string, forceRebuild bool) (shouldExit bool) {
		now := time.Now()
		if trigger != "periodic" && !lastReconcileAt.IsZero() && now.Sub(lastReconcileAt) < minResyncGap {
			return false
		}
		lastReconcileAt = now
		stopReason, symbols, rebuild := e.reconcileStream(ctx, accountID, spec, opened, trigger, forceRebuild)
		if stopReason != "" {
			if stopReason == "config_changed" {
				ms.setExitAction(false, true)
			}
			e.closeStreamGracefully(accountID, opened, ms, stopReason, ticksReceived, tradeUpdates)
			return true
		}
		if rebuild {
			ms.setExitAction(false, true)
			e.closeStreamGracefully(accountID, opened, ms, "reconcile_rebuild", ticksReceived, tradeUpdates)
			return true
		}
		if len(symbols) > 0 {
			if err := ensureSubscriptions(symbols); err != nil {
				e.handleStreamUnexpectedDrop(accountID, *spec, opened, ms, err, ticksReceived, tradeUpdates)
				return true
			}
		}
		return false
	}

	scheduleTickFlush := func() (shouldExit bool) {
		elapsed := time.Since(lastPublishAt)
		if elapsed >= e.streams.tickThrottle {
			stopThrottle()
			if stopReason, err := publishCurrent(); stopReason != "" {
				e.closeStreamGracefully(accountID, opened, ms, stopReason, ticksReceived, tradeUpdates)
				return true
			} else if err != nil {
				e.handleStreamUnexpectedDrop(accountID, *spec, opened, ms, err, ticksReceived, tradeUpdates)
				return true
			}
			return false
		}
		tickDirty = true
		if throttleC == nil {
			wait := e.streams.tickThrottle - elapsed
			if wait < time.Millisecond {
				wait = time.Millisecond
			}
			throttleTimer = time.NewTimer(wait)
			throttleC = throttleTimer.C
		}
		return false
	}

	for {
		select {
		case <-ctx.Done():
			reason := ms.getStopReason()
			if reason == "" {
				reason = "canceled"
			}
			e.closeStreamGracefully(accountID, opened, ms, reason, ticksReceived, tradeUpdates)
			return

		case <-throttleC:
			throttleC = nil
			throttleTimer = nil
			if !tickDirty {
				continue
			}
			tickDirty = false
			if stopReason, err := publishCurrent(); stopReason != "" {
				e.closeStreamGracefully(accountID, opened, ms, stopReason, ticksReceived, tradeUpdates)
				return
			} else if err != nil {
				e.handleStreamUnexpectedDrop(accountID, *spec, opened, ms, err, ticksReceived, tradeUpdates)
				return
			}

		case ev, ok := <-mt4Events:
			if !ok {
				e.handleStreamUnexpectedDrop(accountID, *spec, opened, ms, opened.err(), ticksReceived, tradeUpdates)
				return
			}
			switch ev.Type {
			case mt4.EventTick:
				n := uint64(max(1, len(ev.Ticks)))
				ticksReceived += n
				e.metrics.recordStreamTicks(int64(n))
				if scheduleTickFlush() {
					return
				}
			case mt4.EventTrade, mt4.EventAccount:
				n := uint64(max(1, len(ev.TradeUpdates)))
				tradeUpdates += n
				e.metrics.recordStreamTradeUpdates(int64(n))
				stopThrottle()
				if stopReason, err := publishCurrent(); stopReason != "" {
					e.closeStreamGracefully(accountID, opened, ms, stopReason, ticksReceived, tradeUpdates)
					return
				} else if err != nil {
					e.handleStreamUnexpectedDrop(accountID, *spec, opened, ms, err, ticksReceived, tradeUpdates)
					return
				}
			case mt4.EventDisconnected:
				discErr := ev.Err
				if discErr == nil {
					discErr = opened.err()
				}
				e.handleStreamUnexpectedDrop(accountID, *spec, opened, ms, discErr, ticksReceived, tradeUpdates)
				return
			}

		case ev, ok := <-mt5Events:
			if !ok {
				e.handleStreamUnexpectedDrop(accountID, *spec, opened, ms, opened.err(), ticksReceived, tradeUpdates)
				return
			}
			switch ev.Type {
			case mt5.EventTick:
				n := uint64(max(1, len(ev.Ticks)))
				ticksReceived += n
				e.metrics.recordStreamTicks(int64(n))
				if ev.NeedsResync {
					if triggerReconcile("needs_resync", true) {
						return
					}
					continue
				}
				if scheduleTickFlush() {
					return
				}
			case mt5.EventPosition, mt5.EventOrder, mt5.EventAccount:
				tradeUpdates++
				e.metrics.recordStreamTradeUpdates(1)
				stopThrottle()
				if stopReason, err := publishCurrent(); stopReason != "" {
					e.closeStreamGracefully(accountID, opened, ms, stopReason, ticksReceived, tradeUpdates)
					return
				} else if err != nil {
					e.handleStreamUnexpectedDrop(accountID, *spec, opened, ms, err, ticksReceived, tradeUpdates)
					return
				}
				if ev.NeedsResync {
					if triggerReconcile("needs_resync", true) {
						return
					}
				}
			case mt5.EventConfigInvalid:
				if triggerReconcile("config_invalid", true) {
					return
				}
			case mt5.EventDisconnected:
				discErr := ev.Err
				if discErr == nil {
					discErr = opened.err()
				}
				e.handleStreamUnexpectedDrop(accountID, *spec, opened, ms, discErr, ticksReceived, tradeUpdates)
				return
			}

		case <-watchTicker.C:
			if reason := e.checkStreamEligibility(ctx, accountID, *spec); reason != "" {
				if reason == "config_changed" {
					ms.setExitAction(false, true)
				}
				e.closeStreamGracefully(accountID, opened, ms, reason, ticksReceived, tradeUpdates)
				return
			}

		case <-reconcileTicker.C:
			if triggerReconcile("periodic", false) {
				return
			}
		}
	}
}

func (e *Engine) publishStreamSnapshot(
	ctx context.Context,
	spec *accounts.LiveJobSpec,
	opened *openedStream,
	snapshot storage.Snapshot,
	positions []storage.Position,
	now time.Time,
) (string, error) {
	persistInterval := spec.PersistInterval
	if e.interval > 0 {
		persistInterval = e.interval
	}
	shouldPersist, _ := e.accounts.Coalescer().ShouldPersist(accounts.CoalesceInput{
		Account:         spec.Account,
		EndpointID:      opened.endpointID,
		Snapshot:        snapshot,
		Positions:       positions,
		IsMT5:           opened.protocol == "mt5",
		PersistInterval: persistInterval,
		Now:             now,
	})

	persisted := false
	marketRest := spec.MarketRest
	if shouldPersist {
		persistSpec := *spec
		clearLiveSpecSecrets(&persistSpec)
		restFlag, persistErr := e.accounts.PersistLiveSnapshot(ctx, persistSpec, opened.endpointID, snapshot, positions, e.interval)
		if persistErr != nil {
			if errors.Is(persistErr, storage.ErrConflict) || errors.Is(persistErr, storage.ErrNotFound) {
				e.accounts.LiveHub().ClearAccount(spec.Account.ID)
				e.accounts.Coalescer().Clear(spec.Account.ID)
				return "config_changed", nil
			}
			if ctx.Err() == nil {
				e.handleStorageError("persist_stream", persistErr)
			}
		} else {
			e.recordStorageSuccess()
			persisted = true
			marketRest = restFlag
			snapID := snapshot.ID
			spec.Account.CurrentSnapshotID = &snapID
			spec.Account.FailureCount = 0
		}
	}

	e.metrics.recordOutcome(true, 0, true, persisted)

	cadenceMS := e.streams.tickThrottle.Milliseconds()
	if marketRest {
		cadenceMS = 0
	}
	state := accounts.BuildLiveState(spec.Account, opened.protocol, opened.endpointID, opened.endpointRv,
		snapshot, positions, marketRest, spec.StaleAfter, cadenceMS, persisted)
	e.accounts.LiveHub().Publish(state)
	e.recordLiveRecovery(spec.Account.ID, opened.protocol, collectOutcome{
		EndpointID:       opened.endpointID,
		EndpointRevision: opened.endpointRv,
		EndpointSlot:     opened.slot,
	}, 0, state.StreamMode)

	if marketRest {
		return "market_rest", nil
	}
	return "", nil
}
