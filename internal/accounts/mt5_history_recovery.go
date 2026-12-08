package accounts

import (
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"portexa/internal/storage"
)

const (
	// MT5HistoryTimeoutMinSplitSeconds prevents transient MT5 deals timeouts
	// from recursively bisecting already-small windows down to 2-second slices.
	MT5HistoryTimeoutMinSplitSeconds uint32 = 60

	// mt5BlockedMicroSliceMaxWidth is the maximum width (in server wall seconds)
	// of a blocked micro-slice eligible for automatic recovery.
	mt5BlockedMicroSliceMaxWidth uint32 = 2

	// mt5BlockedAutoRecoveryMaxAttempts bounds automatic recovery retries for
	// blocked micro-slices so persistent failures never spin or storm.
	mt5BlockedAutoRecoveryMaxAttempts int64 = 6

	// mt5BlockedRuntimeRecoveryBatch caps how many blocked micro-slices one
	// ClaimHistory pass promotes at once.
	mt5BlockedRuntimeRecoveryBatch = 4
)

// mt5MicroSliceRetryDelay provides bounded escalating backoff for small MT5
// windows and auto-recovered blocked micro-slices.
func mt5MicroSliceRetryDelay(failures int64) time.Duration {
	switch {
	case failures <= 1:
		return time.Minute
	case failures == 2:
		return 5 * time.Minute
	case failures == 3:
		return 15 * time.Minute
	case failures == 4:
		return 30 * time.Minute
	default:
		return time.Hour
	}
}

func mt5BlockedRunPermanent(run storage.HistoryRun) bool {
	if run.State != "failed" || run.ErrorCode == nil {
		return false
	}
	code := *run.ErrorCode
	reason := ""
	if run.CompletionReason != nil {
		reason = *run.CompletionReason
	}
	if code == "resource_limit" && reason == "deals" {
		return true
	}
	switch code {
	case "history_window_too_large", "read_only_required", "server_rejected", "invalid_config":
		return true
	default:
		return false
	}
}

// Older versions used the single-frame limit for an entire deal reply and also
// allowed transient deals timeouts to bisect down to 2-second blocked slices.
// Resume only eligible jobs: old reply-limit stops immediately, and transient
// MT5 micro-slice blocks with bounded backoff and retry cap. Genuine reply
// limits from the newer reader and setup failures retain their existing state.
func resumeMT5HistoryAfterReplyLimit(tx *gorm.DB) error {
	err := tx.Exec(`UPDATE accounts AS a
		SET daily_sync_paused=0, daily_failure_count=0, next_daily_sync_at_ms=0
		WHERE a.sync_enabled=1 AND a.daily_sync_paused=1 AND a.removed_at_ms IS NULL
		AND EXISTS (
			SELECT 1 FROM servers s WHERE s.id=a.server_id AND s.protocol='mt5' AND s.retired_at_ms IS NULL
		)
		AND 1=(
			SELECT CASE WHEN state='failed' AND error_code='resource_limit' AND completion_reason='deals' THEN 1 ELSE 0 END
			FROM daily_reports d WHERE d.account_id=a.id AND d.config_version=a.config_version
			ORDER BY started_at_ms DESC,id DESC LIMIT 1
		)`).Error
	if err != nil {
		return err
	}
	err = tx.Exec(`UPDATE history_coverage AS c
		SET state='pending', next_attempt_at_ms=0
		WHERE c.state='blocked'
		AND EXISTS (
			SELECT 1 FROM accounts a JOIN servers s ON s.id=a.server_id
			WHERE a.id=c.account_id AND a.sync_enabled=1 AND a.history_sync_paused=0 AND a.removed_at_ms IS NULL
			AND a.unit_revision=c.unit_revision AND s.active_time_ruleset_id=c.time_ruleset_id
			AND s.protocol='mt5' AND s.retired_at_ms IS NULL
		)
		AND 1=(
			SELECT CASE WHEN state='failed' AND error_code='resource_limit' AND completion_reason='history' THEN 1 ELSE 0 END
			FROM history_runs r WHERE r.account_id=c.account_id AND r.coverage_id=c.id
			ORDER BY started_at_ms DESC,id DESC LIMIT 1
		)`).Error
	if err != nil {
		return err
	}
	return tx.Exec(`UPDATE history_coverage AS c
		SET state='pending',
		    next_attempt_at_ms=MAX(
		        c.next_attempt_at_ms,
		        COALESCE((
		            SELECT COALESCE(r.finished_at_ms, r.started_at_ms)
		            FROM history_runs r
		            WHERE r.account_id=c.account_id AND r.coverage_id=c.id
		            ORDER BY r.started_at_ms DESC, r.id DESC LIMIT 1
		        ), 0) + CASE
		            WHEN c.failure_count <= 1 THEN 60000
		            WHEN c.failure_count = 2 THEN 300000
		            WHEN c.failure_count = 3 THEN 900000
		            WHEN c.failure_count = 4 THEN 1800000
		            ELSE 3600000
		        END
		    )
		WHERE c.state='blocked'
		AND (c.end_wall - c.start_wall) <= ?
		AND c.failure_count < ?
		AND EXISTS (
			SELECT 1 FROM accounts a JOIN servers s ON s.id=a.server_id
			WHERE a.id=c.account_id AND a.sync_enabled=1 AND a.history_sync_paused=0 AND a.removed_at_ms IS NULL
			AND a.unit_revision=c.unit_revision AND s.active_time_ruleset_id=c.time_ruleset_id
			AND s.protocol='mt5' AND s.retired_at_ms IS NULL
		)
		AND COALESCE((
			SELECT CASE
				WHEN r.state='failed' AND (
					(r.error_code='resource_limit' AND r.completion_reason='deals')
					OR r.error_code IN ('history_window_too_large','read_only_required','server_rejected','invalid_config')
				) THEN 1 ELSE 0 END
			FROM history_runs r
			WHERE r.account_id=c.account_id AND r.coverage_id=c.id
			ORDER BY r.started_at_ms DESC, r.id DESC LIMIT 1
		), 0)=0`, mt5BlockedMicroSliceMaxWidth, mt5BlockedAutoRecoveryMaxAttempts).Error
}

// recoverBlockedMT5MicroSlices safely promotes due MT5 micro-slice blocked
// windows back to pending with escalating backoff and a hard retry cap.
// Post-inclusion slices are always prioritized ahead of pre-inclusion slices.
func recoverBlockedMT5MicroSlices(tx *gorm.DB, account storage.Account, day ServerDay, nowMS int64, includedWall uint32, hasIncluded bool) error {
	query := historyScope(tx, account, day).
		Where("state='blocked' AND start_wall<? AND (end_wall - start_wall)<=? AND failure_count<?",
			day.CurrentWall, mt5BlockedMicroSliceMaxWidth, mt5BlockedAutoRecoveryMaxAttempts)
	if hasIncluded {
		query = query.Order(clause.OrderBy{Expression: clause.Expr{
			SQL:  "CASE WHEN end_wall>? THEN 0 ELSE 1 END, failure_count, next_attempt_at_ms, start_wall DESC, id",
			Vars: []any{includedWall},
		}})
	} else {
		query = query.Order("failure_count, next_attempt_at_ms, start_wall DESC, id")
	}
	var candidates []storage.HistoryCoverage
	if err := query.Limit(mt5BlockedRuntimeRecoveryBatch * 4).Find(&candidates).Error; err != nil {
		return err
	}
	promoted := 0
	for _, c := range candidates {
		if promoted >= mt5BlockedRuntimeRecoveryBatch {
			break
		}
		var latest storage.HistoryRun
		found := tx.Where("account_id=? AND coverage_id=?", account.ID, c.ID).
			Order("started_at_ms DESC, id DESC").Limit(1).Find(&latest)
		if found.Error != nil {
			return found.Error
		}
		readyAt := c.NextAttemptAtMS
		if found.RowsAffected > 0 {
			if mt5BlockedRunPermanent(latest) {
				continue
			}
			base := latest.StartedAtMS
			if latest.FinishedAtMS != nil && *latest.FinishedAtMS > base {
				base = *latest.FinishedAtMS
			}
			backoffAt := base + mt5MicroSliceRetryDelay(c.FailureCount).Milliseconds()
			if backoffAt > readyAt {
				readyAt = backoffAt
			}
		}
		if readyAt > nowMS {
			continue
		}
		res := tx.Model(&storage.HistoryCoverage{}).
			Where("id=? AND state='blocked'", c.ID).
			Updates(map[string]any{"state": "pending", "next_attempt_at_ms": readyAt})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected > 0 {
			promoted++
		}
	}
	return nil
}
