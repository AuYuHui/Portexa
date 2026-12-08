package accounts

import (
	"context"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"portexa/internal/storage"
	"portexa/mt4"
	"portexa/mt5"
)

const HistoryPublishLimit = 10000
const historyRecentWindowSeconds = 2 * 60 * 60
const mt5HistoryRecentSeconds = 60 * 60

// HistoryJob contains a credential capability and must not be logged/serialized.
type HistoryJob struct {
	Account          storage.Account
	Coverage         storage.HistoryCoverage
	RequestEndWall   uint32
	Run              storage.HistoryRun
	Config           mt4.Config
	MT5Config        *mt5.Config
	Backups          []string
	EndpointRevision int64
	Day              ServerDay
}

// HistoryEndWall is the exclusive upper bound sent to the server.
func (job HistoryJob) HistoryEndWall() uint32 {
	if job.RequestEndWall != 0 {
		return job.RequestEndWall
	}
	return job.Coverage.EndWall
}

func (s *Service) HistoryDue(ctx context.Context, now int64, limit int) ([]string, error) {
	var ids []string
	err := s.Store.Read.WithContext(ctx).Table("accounts AS a").
		Joins("JOIN servers AS s ON s.id=a.server_id AND s.retired_at_ms IS NULL").
		Where("a.sync_enabled=1 AND a.history_sync_paused=0 AND a.removed_at_ms IS NULL AND a.current_snapshot_id IS NOT NULL").
		Where("s.active_time_ruleset_id IS NOT NULL AND a.next_history_sync_at_ms<=? AND a.next_sync_at_ms>=?", now, now+DailyAdmissionLead.Milliseconds()).
		Order("a.next_history_sync_at_ms,a.id").Limit(limit).Pluck("a.id", &ids).Error
	return ids, err
}

func historyScope(tx *gorm.DB, account storage.Account, day ServerDay) *gorm.DB {
	return tx.Model(&storage.HistoryCoverage{}).Where("account_id=? AND unit_revision=? AND time_ruleset_id=?", account.ID, account.UnitRevision, day.TimeRulesetID)
}

// accountIncludedWall resolves account.IncludedAtMS into raw server wall-clock
// seconds. Any history_coverage window with end_wall <= includedWall lies
// strictly before account inclusion.
func accountIncludedWall(tx *gorm.DB, server storage.Server, account storage.Account, day ServerDay) (uint32, bool) {
	if account.IncludedAtMS == nil || *account.IncludedAtMS <= 0 {
		return 0, false
	}
	stamp := *account.IncludedAtMS
	if wall, ok := serverWallTime(day.timeRules, stamp); ok {
		return wall, true
	}
	margin := int64(26 * time.Hour / time.Millisecond)
	ctx := tx.Statement.Context
	if ctx == nil {
		ctx = context.Background()
	}
	entries, _, err := historicalTimeEntries(ctx, tx, server, max(0, stamp-margin), stamp+margin)
	if err != nil {
		return 0, false
	}
	return serverWallTime(entries, stamp)
}

func accountWideHistoryPermanent(code string) bool {
	switch code {
	case "read_only_required", "server_rejected", "invalid_config":
		return true
	default:
		return false
	}
}

func prepareHistory(tx *gorm.DB, account storage.Account, day ServerDay, includedWall uint32, hasIncluded bool) error {
	var count int64
	if err := historyScope(tx, account, day).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 && day.Start > 0 {
		if hasIncluded && includedWall > 0 && includedWall < day.Start {
			// Isolate pre-inclusion backfill [0, includedWall) from post-inclusion
			// history [includedWall, day.Start+1) so ancient failures or splits
			// never block or delay post-inclusion coverage.
			pre := storage.HistoryCoverage{ID: storage.NewID(), AccountID: account.ID, UnitRevision: account.UnitRevision,
				TimeRulesetID: day.TimeRulesetID, StartWall: 0, EndWall: includedWall, State: "pending"}
			post := storage.HistoryCoverage{ID: storage.NewID(), AccountID: account.ID, UnitRevision: account.UnitRevision,
				TimeRulesetID: day.TimeRulesetID, StartWall: includedWall, EndWall: day.Start + 1, State: "pending"}
			if err := tx.Create(&[]storage.HistoryCoverage{pre, post}).Error; err != nil {
				return err
			}
		} else {
			backfill := storage.HistoryCoverage{ID: storage.NewID(), AccountID: account.ID, UnitRevision: account.UnitRevision,
				TimeRulesetID: day.TimeRulesetID, StartWall: 0, EndWall: day.Start + 1, State: "pending"}
			if err := tx.Create(&backfill).Error; err != nil {
				return err
			}
		}
	}
	if count > 0 {
		var end uint32
		if err := historyScope(tx, account, day).Select("COALESCE(MAX(end_wall),0)").Scan(&end).Error; err != nil {
			return err
		}
		if end > 0 && end < day.Start {
			if hasIncluded && end-1 < includedWall && includedWall < day.Start {
				pre := storage.HistoryCoverage{ID: storage.NewID(), AccountID: account.ID, UnitRevision: account.UnitRevision,
					TimeRulesetID: day.TimeRulesetID, StartWall: end - 1, EndWall: includedWall, State: "pending"}
				post := storage.HistoryCoverage{ID: storage.NewID(), AccountID: account.ID, UnitRevision: account.UnitRevision,
					TimeRulesetID: day.TimeRulesetID, StartWall: includedWall, EndWall: day.Start + 1, State: "pending"}
				if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&[]storage.HistoryCoverage{pre, post}).Error; err != nil {
					return err
				}
			} else {
				gap := storage.HistoryCoverage{ID: storage.NewID(), AccountID: account.ID, UnitRevision: account.UnitRevision,
					TimeRulesetID: day.TimeRulesetID, StartWall: end - 1, EndWall: day.Start + 1, State: "pending"}
				if err := tx.Create(&gap).Error; err != nil {
					return err
				}
			}
		}
	}
	// One fixed recent window per server day; no unbounded moving windows.
	recent := storage.HistoryCoverage{ID: storage.NewID(), AccountID: account.ID, UnitRevision: account.UnitRevision,
		TimeRulesetID: day.TimeRulesetID, StartWall: day.Start, EndWall: day.End, State: "pending"}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&recent).Error
}

func (s *Service) RequestHistory(ctx context.Context, id string) error {
	return s.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		var account storage.Account
		if err := tx.First(&account, "id=? AND removed_at_ms IS NULL", id).Error; err != nil {
			return err
		}
		if !account.SyncEnabled {
			return ErrPaused
		}
		if _, err := s.collectionEndpoints(tx, account); err != nil {
			return err
		}
		var server storage.Server
		if err := tx.First(&server, "id=?", account.ServerID).Error; err != nil {
			return err
		}
		day, err := serverDay(tx, server, s.Now())
		if err != nil {
			return err
		}
		includedWall, hasIncluded := accountIncludedWall(tx, server, account, day)
		if err := prepareHistory(tx, account, day, includedWall, hasIncluded); err != nil {
			return err
		}
		// A pending, previously checked window has already been queued for
		// recheck. Keep the progress of the current sweep on repeated clicks.
		var queued int64
		eligible := historyScope(tx, account, day)
		if server.Protocol == "mt5" {
			eligible = eligible.Where("start_wall<?", day.CurrentWall)
		}
		if err := eligible.Session(&gorm.Session{}).
			Where("start_wall>=? AND state='pending' AND next_attempt_at_ms=0 AND checked_at_ms IS NOT NULL", day.Start).
			Count(&queued).Error; err != nil {
			return err
		}
		if queued == 0 || account.HistorySyncPaused {
			if err := eligible.Where("state!='split' AND state!='running'").Updates(map[string]any{
				"state": "pending", "next_attempt_at_ms": 0, "failure_count": 0,
			}).Error; err != nil {
				return err
			}
		}
		return tx.Model(&account).Updates(map[string]any{"next_history_sync_at_ms": 0, "history_sync_paused": false}).Error
	})
}

func (s *Service) ClaimHistory(ctx context.Context, id string) (HistoryJob, error) {
	var job HistoryJob
	claimed := false
	err := s.Store.Write(ctx, storage.Low, func(tx *gorm.DB) error {
		if err := tx.First(&job.Account, "id=? AND removed_at_ms IS NULL", id).Error; err != nil {
			return err
		}
		a, now := job.Account, s.Now()
		if !a.SyncEnabled || a.HistorySyncPaused || a.CurrentSnapshotID == nil || a.NextHistorySyncAtMS > now.UnixMilli() || a.NextSyncAtMS < now.Add(DailyAdmissionLead).UnixMilli() {
			return ErrPaused
		}
		busy, err := accountFetching(tx, id)
		if err != nil || busy {
			if err != nil {
				return err
			}
			return ErrPaused
		}
		var server storage.Server
		if err = tx.First(&server, "id=? AND retired_at_ms IS NULL", a.ServerID).Error; err != nil {
			return err
		}
		job.Day, err = serverDay(tx, server, now)
		if err != nil {
			return err
		}
		cfg, err := s.collectionConfig(tx, a)
		if err != nil {
			return err
		}
		job.Config, job.MT5Config, job.Backups = cfg.MT4, cfg.MT5, cfg.backups
		job.EndpointRevision = cfg.Revision
		var snapshot storage.Snapshot
		if err = tx.First(&snapshot, "id=? AND account_id=?", *a.CurrentSnapshotID, id).Error; err != nil {
			return err
		}
		if snapshot.UnitRevision != a.UnitRevision {
			return ErrPaused
		}
		includedWall, hasIncluded := accountIncludedWall(tx, server, a, job.Day)
		if err = prepareHistory(tx, a, job.Day, includedWall, hasIncluded); err != nil {
			return err
		}
		day := job.Day
		if job.MT5Config != nil {
			if err = recoverBlockedMT5MicroSlices(tx, a, day, now.UnixMilli(), includedWall, hasIncluded); err != nil {
				return err
			}
		}
		due := historyScope(tx, a, day).Where("state NOT IN ('split','blocked','running') AND next_attempt_at_ms<=?", now.UnixMilli())
		lookback := uint32(historyRecentWindowSeconds)
		retryPriority := ""
		if job.MT5Config != nil {
			lookback = mt5HistoryRecentSeconds
			due = due.Where("start_wall<?", day.CurrentWall)
			// Within each group, process deferred jobs and timed-out ranges first.
			retryPriority = "CASE WHEN state='pending' AND next_attempt_at_ms>0 THEN 0 ELSE 1 END, "
		}
		recentStart := day.CurrentWall - min(day.CurrentWall-day.Start, lookback)
		const recent = "start_wall>=? AND start_wall<=? AND end_wall>?"
		// Read the latest activity before replaying older split windows, and
		// always schedule post-inclusion windows ahead of pre-inclusion windows.
		priority := clause.Expr{
			SQL: "CASE WHEN " + recent + " THEN 0 WHEN start_wall>=? THEN 1 WHEN checked_at_ms IS NULL THEN 2 ELSE 3 END, " +
				retryPriority + "next_attempt_at_ms, CASE WHEN " + recent + " THEN -start_wall ELSE start_wall END, id",
			Vars: []any{day.Start, day.CurrentWall, recentStart, day.Start, day.Start, day.CurrentWall, recentStart},
		}
		if hasIncluded {
			priority = clause.Expr{
				SQL: "CASE " +
					"WHEN " + recent + " AND NOT (end_wall<=? AND state='failed') THEN 0 " +
					"WHEN end_wall>? AND start_wall>=? THEN 1 " +
					"WHEN end_wall>? AND checked_at_ms IS NULL THEN 2 " +
					"WHEN end_wall>? THEN 3 " +
					"WHEN end_wall<=? AND start_wall>=? AND state!='failed' THEN 4 " +
					"WHEN end_wall<=? AND checked_at_ms IS NULL AND state!='failed' THEN 5 " +
					"ELSE 6 END, " +
					retryPriority + "next_attempt_at_ms, CASE WHEN " + recent + " THEN -start_wall ELSE start_wall END, id",
				Vars: []any{
					day.Start, day.CurrentWall, recentStart, includedWall,
					includedWall, day.Start,
					includedWall,
					includedWall,
					includedWall, day.Start,
					includedWall,
					day.Start, day.CurrentWall, recentStart,
				},
			}
		}
		found := due.
			Order(clause.OrderBy{Expression: priority}).
			Limit(1).Find(&job.Coverage)
		if found.Error != nil {
			return found.Error
		}
		if found.RowsAffected == 0 {
			next := now.Add(time.Minute)
			if job.Day.NextDayUTC.Before(next) {
				next = job.Day.NextDayUTC
			}
			return tx.Model(&a).Update("next_history_sync_at_ms", next.UnixMilli()).Error
		}
		if job.MT5Config != nil {
			job.RequestEndWall = min(job.Coverage.EndWall, day.CurrentWall)
		}
		job.Run = storage.HistoryRun{ID: storage.NewID(), AccountID: id, ServerID: a.ServerID, EndpointID: cfg.ID,
			CoverageID: job.Coverage.ID, ConfigVersion: a.ConfigVersion, UnitRevision: a.UnitRevision,
			NativeCurrency: snapshot.NativeCurrency, State: "running", StartedAtMS: now.UnixMilli()}
		if err = tx.Create(&job.Run).Error; err != nil {
			return err
		}
		claimed = true
		return tx.Model(&job.Coverage).Update("state", "running").Error
	})
	if err == nil && !claimed {
		err = ErrPaused
	}
	return job, err
}

func historyConfiguration(tx *gorm.DB, job HistoryJob) (storage.Account, storage.Server, bool, error) {
	var current storage.Account
	var server storage.Server
	if err := tx.First(&current, "id=?", job.Account.ID).Error; err != nil {
		return current, server, false, err
	}
	if err := tx.First(&server, "id=?", current.ServerID).Error; err != nil {
		return current, server, false, err
	}
	valid := current.ConfigVersion == job.Account.ConfigVersion && current.UnitRevision == job.Account.UnitRevision &&
		server.ActiveTimeRulesetID != nil && *server.ActiveTimeRulesetID == job.Day.TimeRulesetID
	return current, server, valid, nil
}

func recoverHistory(tx *gorm.DB, now int64, reason string) error {
	if err := tx.Model(&storage.HistoryRun{}).Where("state='running'").Updates(map[string]any{
		"state": "interrupted", "finished_at_ms": gorm.Expr("MAX(?,started_at_ms)", now), "completion_reason": reason,
	}).Error; err != nil {
		return err
	}
	if err := storage.DiscardUnpublishedHistory(tx); err != nil {
		return err
	}
	return tx.Model(&storage.HistoryCoverage{}).Where("state='running'").Updates(map[string]any{"state": "pending", "next_attempt_at_ms": 0}).Error
}

// History failures are independent of the live snapshot's retry budget.
func (s *Service) FailHistory(ctx context.Context, job HistoryJob, failure Failure, split bool) error {
	return s.Store.Write(ctx, storage.Low, func(tx *gorm.DB) error {
		current, server, valid, err := historyConfiguration(tx, job)
		if err != nil {
			return err
		}
		state := "failed"
		if failure.Canceled || !valid {
			state, split = "canceled", false
		}
		finished := tx.Model(&storage.HistoryRun{}).Where("id=? AND state='running'", job.Run.ID).Updates(map[string]any{
			"state": state, "finished_at_ms": gorm.Expr("MAX(?,started_at_ms)", s.Now().UnixMilli()), "error_code": failure.Code,
			"raw_status": failure.Status, "completion_reason": failure.Operation,
		})
		if finished.Error != nil {
			return finished.Error
		}
		if finished.RowsAffected == 0 {
			return nil
		}
		if err := storage.DiscardUnpublishedHistoryRun(tx, job.Run.ID); err != nil {
			return err
		}
		now := s.Now()
		next := now.Add(RetryDelay(job.Coverage.FailureCount)).UnixMilli()
		updates := map[string]any{"state": "failed", "next_attempt_at_ms": next, "failure_count": job.Coverage.FailureCount + 1}
		if state == "canceled" {
			next = now.Add(5 * time.Second).UnixMilli()
			updates = map[string]any{"state": "pending", "next_attempt_at_ms": next}
		}
		requestEnd := job.HistoryEndWall()
		var requestLength uint32
		if requestEnd > job.Coverage.StartWall {
			requestLength = requestEnd - job.Coverage.StartWall
		}
		coverageWidth := job.Coverage.EndWall - job.Coverage.StartWall
		timeoutFailure := failure.Code == "timeout"
		canSplit := split && (requestLength > 2 || requestEnd == job.Coverage.EndWall)
		microSliceTimeoutBackoff := false
		if canSplit && timeoutFailure && (requestLength <= 2 || (job.MT5Config != nil && coverageWidth <= MT5HistoryTimeoutMinSplitSeconds)) {
			// A timeout on a tiny/minimum window is a transient transport or server
			// stall, not a permanent payload-size overflow. Keep it retryable with
			// escalating backoff instead of bisecting down to 2s or marking blocked.
			canSplit = false
			microSliceTimeoutBackoff = true
			next = now.Add(mt5MicroSliceRetryDelay(job.Coverage.FailureCount + 1)).UnixMilli()
			updates["next_attempt_at_ms"] = next
		}
		if canSplit {
			next = now.Add(time.Second).UnixMilli()
			if requestLength <= 2 {
				updates["state"] = "blocked"
			} else {
				mid := job.Coverage.StartWall + requestLength/2
				for _, span := range [][2]uint32{{job.Coverage.StartWall, mid + 1}, {mid, job.Coverage.EndWall}} {
					child := storage.HistoryCoverage{ID: storage.NewID(), AccountID: job.Account.ID, UnitRevision: job.Account.UnitRevision,
						TimeRulesetID: job.Day.TimeRulesetID, ParentID: &job.Coverage.ID, StartWall: span[0], EndWall: span[1], State: "pending"}
					if job.MT5Config != nil && failure.Code == "timeout" {
						child.NextAttemptAtMS = next
					}
					if err = tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&child).Error; err != nil {
						return err
					}
				}
				updates["state"] = "split"
			}
		}
		if err = tx.Model(&job.Coverage).Updates(updates).Error; err != nil {
			return err
		}
		if !valid {
			return nil
		}
		includedWall, hasIncluded := accountIncludedWall(tx, server, current, job.Day)
		preInclusion := hasIncluded && job.Coverage.EndWall <= includedWall
		pauseHistory := failure.Permanent && !canSplit
		if preInclusion && !accountWideHistoryPermanent(failure.Code) {
			pauseHistory = false
		}
		accountNext := next
		if !pauseHistory {
			if preInclusion {
				postScope := historyScope(tx, current, job.Day).
					Where("state NOT IN ('split','blocked','running') AND end_wall>?", includedWall)
				if job.MT5Config != nil {
					postScope = postScope.Where("start_wall<?", job.Day.CurrentWall)
				}
				var earliest *int64
				if err = postScope.Select("MIN(next_attempt_at_ms)").Scan(&earliest).Error; err != nil {
					return err
				}
				if earliest != nil && *earliest < accountNext {
					accountNext = max(now.Add(time.Second).UnixMilli(), *earliest)
				}
			}
			if updates["state"] == "blocked" || microSliceTimeoutBackoff {
				otherScope := historyScope(tx, current, job.Day).
					Where("id<>? AND state NOT IN ('split','blocked','running')", job.Coverage.ID)
				if job.MT5Config != nil {
					otherScope = otherScope.Where("start_wall<?", job.Day.CurrentWall)
				}
				var earliest *int64
				if err = otherScope.Select("MIN(next_attempt_at_ms)").Scan(&earliest).Error; err != nil {
					return err
				}
				if earliest != nil && *earliest < accountNext {
					floor := time.Second
					if microSliceTimeoutBackoff {
						floor = 5 * time.Second
					}
					accountNext = max(now.Add(floor).UnixMilli(), *earliest)
				}
			}
		}
		return tx.Model(&current).Updates(map[string]any{"next_history_sync_at_ms": accountNext, "history_sync_paused": pauseHistory}).Error
	})
}
