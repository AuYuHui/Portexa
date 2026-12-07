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

type liveWatchStatus struct {
	nextAt              time.Time
	mode                string
	consecutiveFailures int
}

type liveSample struct {
	mt4     mt4.Result
	mt5     mt5.Result
	started time.Time
}

func (e *Engine) onLiveSubscriberChange(accountID string, count int) {
	if count > 0 {
		if e.streams != nil {
			e.streams.OnSubscriberActive(accountID)
		}
		e.mu.Lock()
		if _, exists := e.liveWatch[accountID]; !exists {
			e.liveWatch[accountID] = &liveWatchStatus{nextAt: time.Now()}
			e.mu.Unlock()
			e.logger.Info("live_watch_started", "account_id", accountID, "subscribers", count, "cadence_ms", e.liveInterval.Milliseconds())
			e.Wake()
			return
		}
		e.mu.Unlock()
		e.Wake()
		return
	}
	if e.streams != nil {
		e.streams.OnSubscribersZero(accountID)
	}
	e.mu.Lock()
	if _, exists := e.liveWatch[accountID]; exists {
		delete(e.liveWatch, accountID)
		if cancel := e.liveActive[accountID]; cancel != nil {
			cancel()
		}
		e.mu.Unlock()
		e.logger.Info("live_watch_stopped", "account_id", accountID)
		return
	}
	e.mu.Unlock()
}

func (e *Engine) fallbackToPolling(accountID string) {
	if e.accounts == nil || e.accounts.LiveHub().SubscriberCount(accountID) == 0 {
		return
	}
	e.mu.Lock()
	st := e.liveWatch[accountID]
	if st == nil {
		st = &liveWatchStatus{}
		e.liveWatch[accountID] = st
	}
	st.nextAt = time.Now()
	e.mu.Unlock()
	e.Wake()
}

func (e *Engine) hasWatchedAccounts() bool {
	if e.accounts == nil {
		return false
	}
	return e.accounts.LiveHub().TotalSubscribers() > 0
}

func (e *Engine) scheduleLive(ctx context.Context) {
	if e.accounts == nil {
		return
	}
	watched := e.accounts.LiveHub().WatchedAccountIDs()
	if len(watched) == 0 {
		return
	}
	now := time.Now()
	for i, id := range watched {
		if ctx.Err() != nil {
			return
		}
		if e.streams != nil {
			if e.streams.IsRunning(id) {
				continue
			}
			if e.streams.CanStart(id, now) {
				e.mu.Lock()
				busy := e.liveActive[id] != nil || e.snapshotActive[id] != nil
				created := false
				if !busy && e.liveWatch[id] == nil {
					e.liveWatch[id] = &liveWatchStatus{nextAt: now}
					created = true
				}
				e.mu.Unlock()
				if created {
					e.logger.Info("live_watch_started", "account_id", id, "subscribers", e.accounts.LiveHub().SubscriberCount(id), "cadence_ms", e.liveInterval.Milliseconds())
				}
				if !busy && e.streams.TryStart(ctx, id) {
					continue
				}
			}
		}
		e.mu.Lock()
		st := e.liveWatch[id]
		created := false
		if st == nil {
			st = &liveWatchStatus{nextAt: now}
			e.liveWatch[id] = st
			created = true
		}
		if now.Before(st.nextAt) {
			e.mu.Unlock()
			continue
		}
		// Never overlap with an in-flight snapshot or another live tick for the same account.
		// Crucially, do NOT block on e.historyActive[id] so live collection stays real-time
		// while per-account concurrency remains strictly <= 2 (1 live + 1 history/daily/clock).
		if e.liveActive[id] != nil || e.snapshotActive[id] != nil {
			e.mu.Unlock()
			if created {
				e.logger.Info("live_watch_started", "account_id", id, "subscribers", e.accounts.LiveHub().SubscriberCount(id), "cadence_ms", e.liveInterval.Milliseconds())
			}
			continue
		}
		select {
		case e.liveSem <- struct{}{}:
		default:
			pending := len(watched) - i
			e.mu.Unlock()
			if created {
				e.logger.Info("live_watch_started", "account_id", id, "subscribers", e.accounts.LiveHub().SubscriberCount(id), "cadence_ms", e.liveInterval.Milliseconds())
			}
			if e.metrics.allowSaturatedLog("live", now) {
				e.logger.Warn("sync_worker_saturated", "channel", "live", "capacity", cap(e.liveSem), "pending_count", pending)
			}
			if e.metrics.allowDeferredLog(id, now) {
				e.logger.Info("live_watch_deferred", "account_id", id, "reason", "workers_saturated")
			}
			return
		}
		jobCtx, cancel := context.WithTimeout(ctx, e.timeout)
		e.liveActive[id] = cancel
		e.wg.Add(1)
		e.mu.Unlock()
		if created {
			e.logger.Info("live_watch_started", "account_id", id, "subscribers", e.accounts.LiveHub().SubscriberCount(id), "cadence_ms", e.liveInterval.Milliseconds())
		}
		go e.runLive(jobCtx, id)
	}
}

func (e *Engine) runLive(ctx context.Context, id string) {
	defer func() {
		e.mu.Lock()
		if cancel := e.liveActive[id]; cancel != nil {
			cancel()
			delete(e.liveActive, id)
		}
		e.mu.Unlock()
		<-e.liveSem
		e.wg.Done()
	}()

	spec, err := e.accounts.LiveJob(ctx, id)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			e.accounts.LiveHub().CloseAccount(id, "account_removed", "账户已删除")
			e.setLiveNext(id, time.Now().Add(30*time.Second), accounts.StreamModePaused, 0)
			return
		}
		if accounts.IsBrokenGate(err) {
			e.transitionLiveMode(id, accounts.StreamModePaused, false, "paused", false, 0, "gate_unavailable")
			e.setLiveNext(id, time.Now().Add(30*time.Second), accounts.StreamModePaused, 0)
			return
		}
		if ctx.Err() == nil {
			e.handleStorageError("live_job", err)
		}
		e.setLiveNext(id, time.Now().Add(5*time.Second), accounts.StreamModeDegraded, 0)
		return
	}
	e.recordStorageSuccess()

	cadence := accounts.LiveCadence(spec.SyncEnabled, spec.MarketRest, e.liveInterval)
	if cadence == 0 {
		mode := accounts.DeriveStreamMode(spec.SyncEnabled, spec.MarketRest, false)
		reason := "paused"
		syncState := "paused"
		if spec.MarketRest {
			reason = "market_rest"
			syncState = "succeeded"
		}
		e.transitionLiveMode(id, mode, spec.SyncEnabled, syncState, spec.MarketRest, 0, reason)
		e.setLiveNext(id, time.Now().Add(15*time.Second), mode, 0)
		return
	}

	from := time.Now()
	target := accounts.CollectionTarget{
		ID:       spec.EndpointID,
		Revision: spec.EndpointRevision,
		MT4:      spec.Config,
		MT5:      spec.MT5Config,
	}
	sample, outcome := collectHedged[liveSample](e, ctx, spec.Account, nil, "", "live", target, spec.Backups,
		func(attempt context.Context, ep endpointAttempt) (liveSample, error) {
			started := time.Now()
			var res liveSample
			res.started = started
			var fetchErr error
			if ep.MT5 != nil {
				res.mt5, fetchErr = e.callMT5Fetch(attempt, spec.Account, ep)
			} else {
				res.mt4, fetchErr = e.callMT4Fetch(attempt, spec.Account, ep, mt4.Options{})
			}
			return res, fetchErr
		})
	clearTargetSecrets(&target)
	spec.Config.Password = ""
	if spec.MT5Config != nil {
		spec.MT5Config.Password = ""
	}

	finished := time.Now()
	elapsed := finished.Sub(from)

	if outcome.Err != nil {
		e.metrics.recordOutcome(false, elapsed, true, false)
		e.accounts.Coalescer().RecordFailure(id)
		failure := e.classifyForProtocol(spec.Protocol == "mt5", outcome.Err)
		if failure.Canceled {
			e.setLiveNext(id, finished.Add(cadence), "", 0)
			return
		}
		prevFailures := e.bumpLiveFailure(id, failure, spec.Protocol, outcome)
		backoff := liveFailureBackoff(cadence, prevFailures+1)
		e.setLiveNext(id, finished.Add(backoff), accounts.StreamModeDegraded, prevFailures+1)
		return
	}

	runID := storage.NewID()
	fakeJob := accounts.Job{
		Account:          spec.Account,
		Run:              storage.SyncRun{ID: runID, AccountID: spec.Account.ID, EndpointID: outcome.EndpointID},
		MT5Config:        spec.MT5Config,
		EndpointRevision: outcome.EndpointRevision,
	}
	var snapshot storage.Snapshot
	var positions []storage.Position
	var convErr error
	if spec.Protocol == "mt5" {
		snapshot, positions, convErr = convertMT5(fakeJob, sample.mt5, sample.started.UnixMilli(), finished.UnixMilli())
	} else {
		snapshot, positions, convErr = Convert(fakeJob, sample.mt4, sample.started.UnixMilli(), finished.UnixMilli())
	}
	if convErr != nil {
		e.metrics.recordOutcome(false, elapsed, true, false)
		e.accounts.Coalescer().RecordFailure(id)
		failure := e.classifyForProtocol(spec.Protocol == "mt5", convErr)
		prevFailures := e.bumpLiveFailure(id, failure, spec.Protocol, outcome)
		e.setLiveNext(id, finished.Add(liveFailureBackoff(cadence, prevFailures+1)), accounts.StreamModeDegraded, prevFailures+1)
		return
	}

	persistInterval := spec.PersistInterval
	if e.interval > 0 {
		persistInterval = e.interval
	}
	shouldPersist, _ := e.accounts.Coalescer().ShouldPersist(accounts.CoalesceInput{
		Account:         spec.Account,
		EndpointID:      outcome.EndpointID,
		Snapshot:        snapshot,
		Positions:       positions,
		IsMT5:           spec.Protocol == "mt5",
		PersistInterval: persistInterval,
		Now:             finished,
	})

	persisted := false
	marketRest := spec.MarketRest
	if shouldPersist {
		restFlag, persistErr := e.accounts.PersistLiveSnapshot(ctx, spec, outcome.EndpointID, snapshot, positions, e.interval)
		if persistErr != nil {
			if errors.Is(persistErr, storage.ErrConflict) || errors.Is(persistErr, storage.ErrNotFound) {
				e.accounts.LiveHub().ClearAccount(id)
				e.accounts.Coalescer().Clear(id)
			} else if ctx.Err() == nil {
				// Transient DB contention warns and backs off without killing live delivery.
				e.handleStorageError("persist_live", persistErr)
			}
		} else {
			e.recordStorageSuccess()
			persisted = true
			marketRest = restFlag
		}
	}

	e.metrics.recordOutcome(true, elapsed, true, persisted)

	nextCadence := cadence
	if marketRest {
		nextCadence = 15 * time.Second
	}
	state := accounts.BuildLiveState(spec.Account, spec.Protocol, outcome.EndpointID, outcome.EndpointRevision,
		snapshot, positions, marketRest, spec.StaleAfter, cadence.Milliseconds(), persisted)
	if marketRest {
		state.CadenceMS = 0
	}
	e.accounts.LiveHub().Publish(state)

	e.recordLiveRecovery(id, spec.Protocol, outcome, elapsed, state.StreamMode)
	e.setLiveNext(id, finished.Add(nextCadence), state.StreamMode, 0)
}

func (e *Engine) transitionLiveMode(accountID, mode string, syncEnabled bool, syncState string, marketRest bool, cadenceMS int64, reason string) {
	e.mu.Lock()
	st := e.liveWatch[accountID]
	changed := st == nil || st.mode != mode
	if st != nil {
		st.mode = mode
	}
	e.mu.Unlock()
	if !changed {
		return
	}
	if e.metrics.allowDeferredLog(accountID, time.Now()) {
		e.logger.Info("live_watch_deferred", "account_id", accountID, "reason", reason, "stream_mode", mode)
	}
	e.accounts.LiveHub().PublishStatus(accounts.LiveStatusEvent{
		AccountID:    accountID,
		StreamMode:   mode,
		SyncEnabled:  syncEnabled,
		SyncState:    syncState,
		MarketRest:   marketRest,
		CadenceMS:    cadenceMS,
		ServerTimeMS: e.accounts.Now().UnixMilli(),
	})
}

func (e *Engine) bumpLiveFailure(accountID string, failure accounts.Failure, protocol string, outcome collectOutcome) int {
	e.mu.Lock()
	st := e.liveWatch[accountID]
	prev := 0
	wasDegraded := false
	if st != nil {
		prev = st.consecutiveFailures
		wasDegraded = st.mode == accounts.StreamModeDegraded
		st.consecutiveFailures = prev + 1
		st.mode = accounts.StreamModeDegraded
	}
	e.mu.Unlock()

	if !wasDegraded {
		degradedAttrs := append([]any{
			"account_id", accountID,
			"protocol", protocol,
			"endpoint_slot", outcome.EndpointSlot,
			"endpoint_revision", outcome.EndpointRevision,
			"code", failure.Code,
			"operation", failure.Operation,
			"attempts", outcome.Attempts,
		}, outcome.logAttrs()...)
		e.logger.Warn("live_watch_degraded", degradedAttrs...)
		e.accounts.LiveHub().PublishStatus(accounts.LiveStatusEvent{
			AccountID:    accountID,
			StreamMode:   accounts.StreamModeDegraded,
			SyncEnabled:  true,
			SyncState:    "failed",
			MarketRest:   false,
			CadenceMS:    e.liveInterval.Milliseconds(),
			ServerTimeMS: e.accounts.Now().UnixMilli(),
		})
	}
	return prev
}

func (e *Engine) recordLiveRecovery(accountID, protocol string, outcome collectOutcome, elapsed time.Duration, mode string) {
	e.mu.Lock()
	st := e.liveWatch[accountID]
	prevFailures := 0
	if st != nil {
		prevFailures = st.consecutiveFailures
		st.consecutiveFailures = 0
		st.mode = mode
	}
	e.mu.Unlock()
	if prevFailures > 0 {
		e.logger.Info("live_watch_recovered",
			"account_id", accountID,
			"protocol", protocol,
			"endpoint_slot", outcome.EndpointSlot,
			"endpoint_revision", outcome.EndpointRevision,
			"previous_failures", prevFailures,
			"duration_ms", elapsed.Milliseconds(),
		)
	}
}

func (e *Engine) setLiveNext(accountID string, nextAt time.Time, mode string, failures int) {
	e.mu.Lock()
	if st := e.liveWatch[accountID]; st != nil {
		st.nextAt = nextAt
		if mode != "" {
			st.mode = mode
		}
		st.consecutiveFailures = failures
	}
	e.mu.Unlock()
}

func liveFailureBackoff(base time.Duration, consecutive int) time.Duration {
	if base <= 0 {
		base = accounts.DefaultLiveCadence
	}
	switch {
	case consecutive <= 1:
		return base
	case consecutive == 2:
		return base * 2
	default:
		return base * 6
	}
}
