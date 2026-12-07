package syncer

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"portexa/internal/accounts"
	"portexa/internal/storage"
	"portexa/mt4"
	"portexa/mt5"
)

func (e *Engine) scheduleDaily(ctx context.Context) {
	ids, err := e.accounts.DailyDue(ctx, time.Now().UnixMilli(), 200)
	if err != nil {
		if ctx.Err() == nil {
			e.handleStorageError("schedule_daily", err)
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
		e.historyKind[id] = "daily"
		e.wg.Add(1)
		e.mu.Unlock()
		go e.runDaily(jobCtx, id)
	}
}

func (e *Engine) runDaily(ctx context.Context, id string) {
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
	job, err := e.accounts.ClaimDaily(ctx, id)
	if err != nil {
		if accounts.IsBrokenGate(err) {
			endCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := e.accounts.DisableBrokenGate(endCtx, id, job.Account.ConfigVersion); err != nil && !errors.Is(err, storage.ErrNotFound) {
				e.handleStorageError("disable_broken_gate_daily", err)
			}
		} else if !errors.Is(err, accounts.ErrPaused) && !errors.Is(err, accounts.ErrServerTime) && !errors.Is(err, storage.ErrNotFound) && ctx.Err() == nil {
			e.handleStorageError("claim_daily", err)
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
	logger := e.logger.With("account_id", id, "run_id", job.Run.ID, "kind", "daily", "protocol", proto)
	logger.Info("daily_sync_started")
	var report storage.DailyReport
	var result mt4.Result
	var orders []storage.HistoryOrder
	target := accounts.CollectionTarget{ID: job.Run.EndpointID, Revision: job.EndpointRevision, MT4: job.Config, MT5: job.MT5Config}
	outcome := e.collect(fetchCtx, job.Account, &storage.DailyReport{}, job.Run.ID, "daily", target, job.Backups, job.MT5Config != nil,
		func(attempt context.Context, ep endpointAttempt) error {
			var err error
			if ep.MT5 != nil {
				orders, err = e.readMT5Deals(attempt, ep, mt5.HistoryRange{Start: job.Day.Start, End: job.Day.End}, job.NativeCurrency, 0, logger)
			} else {
				result, err = e.callMT4Fetch(attempt, job.Account, ep, mt4.Options{History: &mt4.HistoryRange{Start: job.Day.Start, End: job.Day.End}})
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
			report, err = ConvertDaily(job, result, finished.UnixMilli())
		} else if finished.UnixMilli() < job.Run.StartedAtMS {
			err = ErrIncomplete
		} else {
			var totals dailyTotals
			for _, order := range orders {
				var close storage.DailyClosedTrade
				if order.ClosingTrade() {
					close = storage.DailyClosedTrade{Ticket: order.Ticket, Symbol: order.Symbol, CloseWallMS: *order.MT5WallTimeMS}
				}
				totals.add(order.Command, order.NetProfit, close)
			}
			report = totals.report(job.Run, job.NativeCurrency, finished.UnixMilli())
		}
		if err == nil {
			job.PositionExits = dailyPositionExits(job, result.History, orders)
			next := finished.Add(e.historyInterval)
			if job.Day.NextDayUTC.Before(next) {
				next = job.Day.NextDayUTC
			}
			err = e.accounts.PublishDaily(fetchCtx, job, report, next.UnixMilli())
		}
		failure = classify(err)
	}
	if err != nil {
		if failure.Operation == "snapshot" || failure.Operation == "mt5_snapshot" {
			failure.Operation = "history"
		}
		e.mu.Lock()
		yielded := e.historyYielded[id]
		e.mu.Unlock()
		if yielded || (!finished.Before(deadline) && errors.Is(fetchCtx.Err(), context.DeadlineExceeded)) {
			failure = accounts.Failure{Code: "snapshot_deadline", Operation: "history", Canceled: true}
		}
		level := slog.LevelWarn
		if failure.Canceled {
			level = slog.LevelInfo
		}
		failAttrs := append([]any{
			"code", failure.Code,
			"operation", failure.Operation,
			"duration_ms", finished.UnixMilli() - job.Run.StartedAtMS,
			"endpoint_slot", outcome.EndpointSlot,
			"endpoint_revision", outcome.EndpointRevision,
			"attempts", outcome.Attempts,
		}, outcome.logAttrs()...)
		logger.Log(ctx, level, "daily_sync_failed", failAttrs...)
		endCtx, endCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer endCancel()
		if err = e.accounts.FailDaily(endCtx, job, failure); err != nil {
			e.handleStorageError("fail_daily", err)
		} else {
			e.recordStorageSuccess()
		}
	} else {
		e.recordStorageSuccess()
		okAttrs := append([]any{
			"duration_ms", finished.UnixMilli() - job.Run.StartedAtMS,
			"endpoint_slot", outcome.EndpointSlot,
			"endpoint_revision", outcome.EndpointRevision,
			"attempts", outcome.Attempts,
		}, outcome.logAttrs()...)
		logger.Info("daily_sync_completed", okAttrs...)
	}
}
