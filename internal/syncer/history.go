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

func (e *Engine) scheduleHistory(ctx context.Context) {
	ids, err := e.accounts.HistoryDue(ctx, time.Now().UnixMilli(), 200)
	if err != nil {
		if ctx.Err() == nil {
			e.handleStorageError("schedule_history", err)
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
		// Decoupled from e.liveActive[id]: live watch runs concurrently (<= 2 per account).
		if e.snapshotActive[id] != nil || e.historyActive[id] != nil {
			e.mu.Unlock()
			continue
		}
		select {
		case e.historySem <- struct{}{}:
		default:
			pending := len(ids) - i
			e.mu.Unlock()
			if e.metrics.allowSaturatedLog("history", now) {
				e.logger.Warn("sync_worker_saturated", "channel", "history", "capacity", cap(e.historySem), "pending_count", pending)
			}
			return
		}
		jobCtx, cancel := context.WithTimeout(ctx, e.historyTimeout)
		e.historyActive[id] = cancel
		e.historyKind[id] = "history"
		e.wg.Add(1)
		e.mu.Unlock()
		go e.runHistory(jobCtx, id)
	}
}

func (e *Engine) runHistory(ctx context.Context, id string) {
	defer func() {
		e.mu.Lock()
		if cancel := e.historyActive[id]; cancel != nil {
			cancel()
			delete(e.historyActive, id)
		}
		delete(e.historyKind, id)
		delete(e.historyRunID, id)
		delete(e.historyProtocol, id)
		delete(e.historyYielded, id)
		e.mu.Unlock()
		<-e.historySem
		e.wg.Done()
	}()
	job, err := e.accounts.ClaimHistory(ctx, id)
	if err != nil {
		if accounts.IsBrokenGate(err) {
			endCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := e.accounts.DisableBrokenGate(endCtx, id, job.Account.ConfigVersion); err != nil && !errors.Is(err, storage.ErrNotFound) {
				e.handleStorageError("disable_broken_gate_history", err)
			}
		} else if !errors.Is(err, accounts.ErrPaused) && !errors.Is(err, accounts.ErrServerTime) && !errors.Is(err, storage.ErrNotFound) && ctx.Err() == nil {
			e.handleStorageError("claim_history", err)
		}
		return
	}
	e.recordStorageSuccess()
	proto := "mt4"
	if job.MT5Config != nil {
		proto = "mt5"
	}
	e.mu.Lock()
	e.historyRunID[id] = job.Run.ID
	e.historyProtocol[id] = proto
	e.mu.Unlock()

	deadline := time.UnixMilli(job.Account.NextSyncAtMS).Add(-accounts.DailySnapshotGuard)
	fetchCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	logger := e.logger.With("account_id", id, "run_id", job.Run.ID, "kind", "history", "protocol", proto)
	logger.Info("history_sync_started")
	var orders []storage.HistoryOrder
	var result mt4.Result
	target := accounts.CollectionTarget{ID: job.Run.EndpointID, Revision: job.EndpointRevision, MT4: job.Config, MT5: job.MT5Config}
	outcome := e.collect(fetchCtx, job.Account, &storage.HistoryRun{}, job.Run.ID, "history", target, job.Backups, job.MT5Config != nil,
		func(attempt context.Context, ep endpointAttempt) error {
			var err error
			if ep.MT5 != nil {
				orders, err = e.convertMT5History(attempt, job, ep, logger)
			} else {
				result, err = e.callMT4Fetch(attempt, job.Account, ep, mt4.Options{History: &mt4.HistoryRange{Start: job.Coverage.StartWall, End: job.Coverage.EndWall}})
			}
			return err
		})
	job.Run.EndpointID = outcome.EndpointID
	err = outcome.Err
	job.Config.Password = ""
	if job.MT5Config != nil {
		job.MT5Config.Password = ""
	}
	finished := time.Now()
	if err == nil {
		err = fetchCtx.Err()
	}
	failure := classify(err)
	if err != nil && job.MT5Config != nil {
		failure = classifyMT5(err)
	}
	if err == nil {
		if job.MT5Config == nil {
			orders, err = ConvertHistory(job, result)
		}
		if err == nil {
			err = e.accounts.PublishHistory(fetchCtx, job, orders, finished.UnixMilli())
		}
		failure = classify(err)
	}
	if err == nil {
		e.recordStorageSuccess()
		okAttrs := append([]any{
			"duration_ms", finished.UnixMilli() - job.Run.StartedAtMS,
			"endpoint_slot", outcome.EndpointSlot,
			"endpoint_revision", outcome.EndpointRevision,
			"attempts", outcome.Attempts,
		}, outcome.logAttrs()...)
		logger.Info("history_sync_completed", okAttrs...)
		return
	}
	originalOperation := failure.Operation
	failure.Operation = "history"
	if errors.Is(err, ErrHistoryTooLarge) {
		failure.Code = "history_window_too_large"
	}
	if errors.Is(err, ErrIncomplete) || job.MT5Config != nil && failure.Code == "invalid_response" {
		failure.Code = "history_invalid"
	}
	e.mu.Lock()
	yielded := e.historyYielded[id]
	e.mu.Unlock()
	dealsTimeout := job.MT5Config != nil && originalOperation == string(mt5.HistoryDeals) && failure.Code == "timeout"
	deferred := errors.Is(err, errHistoryRetryBudget)
	snapshotDeadlineHit := !finished.Before(deadline) && errors.Is(fetchCtx.Err(), context.DeadlineExceeded)
	// When the upcoming snapshot deadline cuts off a deals read before the
	// task timeout expires, treat it as a snapshot yield instead of splitting.
	if yielded || (snapshotDeadlineHit && (!dealsTimeout || ctx.Err() == nil)) {
		failure = accounts.Failure{Code: "snapshot_deadline", Operation: "history", Canceled: true}
	} else if deferred {
		failure.Canceled = true
	}
	var protocolFailure *mt4.Error
	historyPhase := false
	if job.MT5Config != nil {
		var mt5Failure *mt5.HistoryError
		if errors.As(err, &mt5Failure) {
			historyPhase = mt5Failure.Phase == mt5.HistoryDeals
		}
	} else {
		historyPhase = originalOperation == "history" || !errors.As(err, &protocolFailure) && result.HistoryComplete
	}
	requestEnd := job.HistoryEndWall()
	var requestLength uint32
	if requestEnd > job.Coverage.StartWall {
		requestLength = requestEnd - job.Coverage.StartWall
	}
	coverageWidth := job.Coverage.EndWall - job.Coverage.StartWall
	timeoutCanSplit := failure.Code != "timeout" ||
		(requestLength > 2 && (job.MT5Config == nil || coverageWidth > accounts.MT5HistoryTimeoutMinSplitSeconds))
	split := !failure.Canceled && (errors.Is(err, ErrHistoryTooLarge) ||
		historyPhase && (failure.Code == "resource_limit" || (failure.Code == "timeout" && timeoutCanSplit)))
	if split {
		failure.Permanent = false
		if job.MT5Config != nil && failure.Code == "resource_limit" {
			failure.Operation = string(mt5.HistoryDeals)
		}
	}
	failAttrs := append([]any{
		"code", failure.Code,
		"operation", originalOperation,
		"duration_ms", finished.UnixMilli() - job.Run.StartedAtMS,
		"split", split,
		"retry_deferred", deferred,
		"endpoint_slot", outcome.EndpointSlot,
		"endpoint_revision", outcome.EndpointRevision,
		"attempts", outcome.Attempts,
	}, outcome.logAttrs()...)
	logger.Warn("history_sync_failed", failAttrs...)
	endCtx, endCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer endCancel()
	if err := e.accounts.FailHistory(endCtx, job, failure, split); err != nil {
		e.handleStorageError("fail_history", err)
	} else {
		e.recordStorageSuccess()
	}
}
