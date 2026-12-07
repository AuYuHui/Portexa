package accounts

import (
	"context"
	"errors"
	"time"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"portexa/internal/storage"
	"portexa/internal/vault"
	"portexa/mt4"
	"portexa/mt5"
)

// Job is an internal capability for one immutable account configuration.
// It must never be serialized or logged: Config contains the investor password.
type Job struct {
	Account          storage.Account
	Run              storage.SyncRun
	Config           mt4.Config
	MT5Config        *mt5.Config
	Backups          []string
	EndpointRevision int64
}

func (s *Service) Due(ctx context.Context, now int64, limit int) ([]string, error) {
	var ids []string
	err := s.Store.Read.WithContext(ctx).Model(&storage.Account{}).
		Where("sync_enabled = 1 AND removed_at_ms IS NULL AND next_sync_at_ms <= ?", now).
		Order("next_sync_at_ms, id").Limit(limit).Pluck("id", &ids).Error
	return ids, err
}

func (s *Service) RequestSync(ctx context.Context, id string) error {
	return s.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		var account storage.Account
		if err := tx.First(&account, "id = ? AND removed_at_ms IS NULL", id).Error; err != nil {
			return err
		}
		if !account.SyncEnabled {
			return ErrPaused
		}
		if _, err := s.collectionEndpoints(tx, account); err != nil {
			return err
		}
		return tx.Model(&account).Update("next_sync_at_ms", s.Now().UnixMilli()).Error
	})
}

func (s *Service) Recover(ctx context.Context) error {
	return s.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		if err := recoverHistory(tx, s.Now().UnixMilli(), "process_restart"); err != nil {
			return err
		}
		if err := resumeMT5HistoryAfterReplyLimit(tx); err != nil {
			return err
		}
		if err := tx.Model(&storage.SyncRun{}).Where("state IN ('running', 'queued')").Updates(map[string]any{
			"state": "interrupted", "finished_at_ms": s.Now().UnixMilli(), "completion_reason": "process_restart",
		}).Error; err != nil {
			return err
		}
		if err := tx.Model(&storage.DailyReport{}).Where("state = 'running'").Updates(map[string]any{
			"state": "interrupted", "finished_at_ms": s.Now().UnixMilli(), "completion_reason": "process_restart",
		}).Error; err != nil {
			return err
		}
		if err := tx.Model(&storage.ClockRun{}).Where("state = 'running'").Updates(map[string]any{
			"state": "interrupted", "finished_at_ms": s.Now().UnixMilli(), "completion_reason": "process_restart",
		}).Error; err != nil {
			return err
		}
		var servers []storage.Server
		if err := tx.Where("retired_at_ms IS NULL").Find(&servers).Error; err != nil {
			return err
		}
		for i := range servers {
			if err := refreshClockCalibration(tx, &servers[i], s.Now()); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) Claim(ctx context.Context, id string) (Job, error) {
	var job Job
	err := s.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		if err := tx.First(&job.Account, "id = ? AND removed_at_ms IS NULL", id).Error; err != nil {
			return err
		}
		account := job.Account
		if !account.SyncEnabled || account.NextSyncAtMS > s.Now().UnixMilli() {
			return ErrPaused
		}
		busy, err := accountFetching(tx, id)
		if err != nil {
			return err
		}
		if busy {
			return ErrPaused
		}
		cfg, err := s.collectionConfig(tx, account)
		if err != nil {
			return err
		}
		job.Config, job.MT5Config, job.Backups = cfg.MT4, cfg.MT5, cfg.backups
		job.EndpointRevision = cfg.Revision
		now := s.Now().UnixMilli()
		job.Run = storage.SyncRun{ID: storage.NewID(), AccountID: account.ID, ServerID: account.ServerID,
			EndpointID: cfg.ID, CredentialVersion: account.CredentialVersion, ConfigVersion: account.ConfigVersion,
			Kind: "snapshot", State: "running", DueAtMS: account.NextSyncAtMS, NotBeforeMS: now, StartedAtMS: &now, Attempt: account.FailureCount + 1}
		return tx.Create(&job.Run).Error
	})
	return job, err
}

// DisableBrokenGate prevents a permanently invalid configuration from spinning.
func (s *Service) DisableBrokenGate(ctx context.Context, id string, version int64) error {
	return s.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		var account storage.Account
		if err := tx.First(&account, "id = ? AND config_version = ?", id, version).Error; err != nil {
			return err
		}
		if !account.SyncEnabled {
			return nil
		}
		now := s.Now().UnixMilli()
		code := "credential_unavailable"
		if _, err := s.collectionEndpoints(tx, account); err != nil {
			code = "endpoint_untrusted"
		}
		run := storage.SyncRun{ID: storage.NewID(), AccountID: id, ServerID: account.ServerID, EndpointID: account.PinnedEndpointID,
			CredentialVersion: account.CredentialVersion, ConfigVersion: account.ConfigVersion, Kind: "snapshot", State: "failed",
			DueAtMS: account.NextSyncAtMS, NotBeforeMS: now, StartedAtMS: &now, FinishedAtMS: &now, Attempt: 1, ErrorCode: &code}
		if err := tx.Create(&run).Error; err != nil {
			return err
		}
		return tx.Model(&account).Update("sync_enabled", false).Error
	})
}

func (s *Service) Publish(ctx context.Context, job Job, snapshot storage.Snapshot, positions []storage.Position, next int64) error {
	return s.publish(ctx, job, snapshot, positions, &next)
}

// PublishScheduled reads the current cycle in the same transaction that
// publishes the snapshot, so an in-flight Fetch cannot restore an old setting.
func (s *Service) PublishScheduled(ctx context.Context, job Job, snapshot storage.Snapshot, positions []storage.Position) error {
	return s.publish(ctx, job, snapshot, positions, nil)
}

func (s *Service) publish(ctx context.Context, job Job, snapshot storage.Snapshot, positions []storage.Position, next *int64) error {
	observations, err := s.clockDisappearances(ctx, job, snapshot, positions)
	if err != nil {
		return err
	}
	var publishedAccount storage.Account
	var publishedSettings storage.CollectionSettings
	var publishedMarketRest bool
	var publishedEndpointRev int64
	err = s.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		var current storage.Account
		if err := tx.First(&current, "id = ?", job.Account.ID).Error; err != nil {
			return err
		}
		if !current.SyncEnabled || current.ConfigVersion != job.Account.ConfigVersion {
			return storage.ErrConflict
		}
		ep, err := s.validEndpoint(tx, job.Run.EndpointID, job.Run.ServerID)
		if err != nil {
			return err
		}
		publishedEndpointRev = ep.Revision
		var run storage.SyncRun
		if err := tx.First(&run, "id = ? AND endpoint_id = ? AND state = 'running'", job.Run.ID, job.Run.EndpointID).Error; err != nil {
			return err
		}
		settings, err := readCollectionSettings(tx)
		if err != nil {
			return err
		}
		publishedSettings = settings
		interval := time.Duration(settings.SnapshotIntervalSeconds) * time.Second
		var blockedUntil int64
		endpointChanged := collectionEndpointID(current) != run.EndpointID
		current.LastCollectionEndpointID = run.EndpointID
		if job.MT5Config == nil {
			interval, blockedUntil, err = restSchedule(tx, current, &snapshot, positions, settings)
			if err != nil {
				return err
			}
		}
		publishedMarketRest = snapshot.RestVerified
		interval = dailyBoundaryInterval(time.UnixMilli(snapshot.ObservedToMS), interval)
		seconds := int(interval / time.Second)
		snapshot.CollectionIntervalSeconds = &seconds
		if err := tx.Create(&snapshot).Error; err != nil {
			return err
		}
		if err := recordPositionExcursions(tx, snapshot, positions, job.MT5Config != nil); err != nil {
			return err
		}
		if job.MT5Config == nil {
			if err := captureRestActivity(tx, current, snapshot, positions, settings); err != nil {
				return err
			}
		}
		if len(observations) > 0 && current.CurrentSnapshotID != nil && job.Account.CurrentSnapshotID != nil && *current.CurrentSnapshotID == *job.Account.CurrentSnapshotID {
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&observations, 100).Error; err != nil {
				return err
			}
		}
		if err := tx.Where("account_id = ?", current.ID).Delete(&storage.Position{}).Error; err != nil {
			return err
		}
		if len(positions) > 0 {
			if err := tx.CreateInBatches(&positions, 100).Error; err != nil {
				return err
			}
		}
		var nextAt int64
		if next != nil {
			nextAt = *next
		} else {
			nextAt, err = restNextSnapshot(tx, current.ID, snapshot, interval)
			if err != nil {
				return err
			}
		}
		updates := map[string]any{"current_snapshot_id": snapshot.ID, "next_sync_at_ms": nextAt, "failure_count": 0,
			"last_collection_endpoint_id": run.EndpointID}
		if blockedUntil > 0 {
			updates["rest_blocked_until_ms"] = blockedUntil
			if current.DailyFailureCount == 0 && !current.DailySyncPaused {
				updates["next_daily_sync_at_ms"] = min(current.NextDailySyncAtMS, snapshot.ObservedToMS+1000)
			}
			if !current.HistorySyncPaused {
				updates["next_history_sync_at_ms"] = min(current.NextHistorySyncAtMS, snapshot.ObservedToMS+1000)
			}
		}
		if current.IncludedAtMS == nil && snapshot.USDScale != nil {
			updates["included_at_ms"] = snapshot.ObservedToMS
			updates["initial_statistical_equity"] = snapshot.Equity.Sub(snapshot.Credit)
		}
		if err := tx.Model(&current).Updates(updates).Error; err != nil {
			return err
		}
		var server storage.Server
		if err := tx.First(&server, "id = ?", current.ServerID).Error; err == nil {
			if server.ActiveTimeRulesetID == nil {
				_ = ensureAutomaticTime(tx, &server, s.Now())
			}
			if endpointChanged && job.MT5Config == nil {
				if err := refreshClockCalibration(tx, &server, s.Now()); err != nil {
					return err
				}
			}
		}
		publishedAccount = current
		publishedAccount.CurrentSnapshotID = &snapshot.ID
		publishedAccount.FailureCount = 0
		return tx.Model(&run).Updates(map[string]any{"state": "succeeded", "finished_at_ms": snapshot.ObservedToMS, "completion_reason": "complete"}).Error
	})
	if err == nil {
		isMT5 := job.MT5Config != nil
		protocol := "mt4"
		if isMT5 {
			protocol = "mt5"
		}
		s.Coalescer().RecordPersisted(publishedAccount, job.Run.EndpointID, snapshot, positions, isMT5)
		s.LiveHub().Publish(buildLiveStateFromSnapshot(publishedAccount, protocol, job.Run.EndpointID, publishedEndpointRev,
			snapshot, positions, publishedMarketRest, snapshotStaleAfter(publishedSettings), 0, true))
	}
	return err
}

type Failure struct {
	Code      string
	Operation string
	Status    *int
	Permanent bool
	Canceled  bool
}

// Fail reports whether the retry was persisted for an enabled, unchanged account.
func (s *Service) Fail(ctx context.Context, job Job, failure Failure, next int64) (bool, error) {
	retryScheduled := false
	err := s.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		var current storage.Account
		if err := tx.First(&current, "id = ?", job.Account.ID).Error; err != nil {
			return err
		}
		state := "failed"
		if failure.Canceled || current.ConfigVersion != job.Account.ConfigVersion {
			state = "canceled"
		}
		if err := tx.Model(&storage.SyncRun{}).Where("id = ? AND state = 'running'", job.Run.ID).Updates(map[string]any{
			"state": state, "finished_at_ms": s.Now().UnixMilli(), "error_code": failure.Code,
			"error_operation": failure.Operation, "raw_status": failure.Status,
		}).Error; err != nil {
			return err
		}
		if current.ConfigVersion != job.Account.ConfigVersion {
			return nil
		}
		updates := map[string]any{"next_sync_at_ms": next}
		if failure.Permanent {
			updates["sync_enabled"] = false
		}
		if state == "failed" {
			updates["failure_count"] = current.FailureCount + 1
		}
		if err := tx.Model(&current).Updates(updates).Error; err != nil {
			return err
		}
		retryScheduled = current.SyncEnabled && !failure.Permanent && !failure.Canceled
		return nil
	})
	if err == nil && !failure.Canceled {
		s.Coalescer().RecordFailure(job.Account.ID)
	}
	return retryScheduled && err == nil, err
}

// LiveJobSpec is a read-only capability used by the high-frequency live watch
// channel. It must never be serialized or logged because it holds credentials.
type LiveJobSpec struct {
	Account          storage.Account
	Protocol         string
	SyncEnabled      bool
	MarketRest       bool
	PersistInterval  time.Duration
	StaleAfter       time.Duration
	Config           mt4.Config
	MT5Config        *mt5.Config
	EndpointID       string
	EndpointRevision int64
	Backups          []string
}

// LiveJob loads account state and endpoint credentials on the read-only DB
// without creating a running sync_run row, allowing high-frequency live watch
// to run independently of background history/daily/clock tasks.
func (s *Service) LiveJob(ctx context.Context, id string) (LiveJobSpec, error) {
	var spec LiveJobSpec
	var seedSnapshot *storage.Snapshot
	var seedPositions []storage.Position
	var seedExcursions []storage.PositionExcursion
	var seedEndpointID string
	err := s.Store.Read.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.First(&spec.Account, "id = ? AND removed_at_ms IS NULL", id).Error; err != nil {
			return err
		}
		var server storage.Server
		if err := tx.First(&server, "id = ? AND retired_at_ms IS NULL", spec.Account.ServerID).Error; err != nil {
			return err
		}
		spec.Protocol = server.Protocol
		spec.SyncEnabled = spec.Account.SyncEnabled
		settings, err := readCollectionSettings(tx)
		if err != nil {
			return err
		}
		spec.PersistInterval = time.Duration(settings.SnapshotIntervalSeconds) * time.Second
		spec.StaleAfter = snapshotStaleAfter(settings)
		now := s.Now()
		if server.Protocol == "mt4" {
			stable, err := restCurrentlyStable(tx, spec.Account, now)
			if err != nil {
				return err
			}
			spec.MarketRest = stable
		}
		if !spec.SyncEnabled || spec.MarketRest {
			return nil
		}
		cfg, err := s.collectionConfig(tx, spec.Account)
		if err != nil {
			return err
		}
		spec.Config, spec.MT5Config, spec.Backups = cfg.MT4, cfg.MT5, cfg.backups
		spec.EndpointID, spec.EndpointRevision = cfg.ID, cfg.Revision

		// Pre-seed the write coalescer from DB on first live tick after restart.
		if spec.Account.CurrentSnapshotID != nil && !s.Coalescer().HasBaseline(spec.Account.ID, spec.Account.ConfigVersion) {
			var snap storage.Snapshot
			if err := tx.First(&snap, "id = ? AND account_id = ?", *spec.Account.CurrentSnapshotID, spec.Account.ID).Error; err == nil {
				seedSnapshot = &snap
				seedEndpointID = collectionEndpointID(spec.Account)
				_ = tx.Where("account_id = ? AND snapshot_id = ?", spec.Account.ID, snap.ID).Find(&seedPositions).Error
				ids := make(map[int64]bool, len(seedPositions))
				for _, p := range seedPositions {
					if key, _, ok := positionExcursionSample(p, server.Protocol == "mt5"); ok {
						ids[key.identifier] = true
					}
				}
				if len(ids) > 0 {
					seedExcursions, _ = positionExcursions(tx, spec.Account.ID, snap.UnitRevision, snap.NativeCurrency, ids)
				}
			}
		}
		return nil
	})
	if err != nil {
		return LiveJobSpec{}, err
	}
	if seedSnapshot != nil {
		s.Coalescer().SeedBaseline(spec.Account, seedEndpointID, *seedSnapshot, seedPositions, seedExcursions, spec.Protocol == "mt5")
	}
	return spec, nil
}

// PersistLiveSnapshot durably writes a real-time snapshot selected by the write
// coalescer in a single transaction. It inserts a terminal "succeeded" sync_run
// so it never conflicts with concurrent background history/daily/clock runs.
func (s *Service) PersistLiveSnapshot(ctx context.Context, spec LiveJobSpec, endpointID string, snapshot storage.Snapshot, positions []storage.Position, overrideInterval time.Duration) (bool, error) {
	isMT5 := spec.Protocol == "mt5"
	fakeJob := Job{
		Account:   spec.Account,
		MT5Config: spec.MT5Config,
	}
	observations, err := s.clockDisappearances(ctx, fakeJob, snapshot, positions)
	if err != nil {
		return false, err
	}
	var marketRest bool
	var persistedAccount storage.Account
	err = s.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		var current storage.Account
		if err := tx.First(&current, "id = ? AND removed_at_ms IS NULL", spec.Account.ID).Error; err != nil {
			return err
		}
		if !current.SyncEnabled || current.ConfigVersion != spec.Account.ConfigVersion {
			return storage.ErrConflict
		}
		if _, err := s.validEndpoint(tx, endpointID, current.ServerID); err != nil {
			return err
		}
		settings, err := readCollectionSettings(tx)
		if err != nil {
			return err
		}
		interval := time.Duration(settings.SnapshotIntervalSeconds) * time.Second
		var blockedUntil int64
		endpointChanged := collectionEndpointID(current) != endpointID
		current.LastCollectionEndpointID = endpointID
		if !isMT5 {
			interval, blockedUntil, err = restSchedule(tx, current, &snapshot, positions, settings)
			if err != nil {
				return err
			}
		}
		marketRest = snapshot.RestVerified
		interval = dailyBoundaryInterval(time.UnixMilli(snapshot.ObservedToMS), interval)
		seconds := int(interval / time.Second)
		snapshot.CollectionIntervalSeconds = &seconds

		startedAt := snapshot.ObservedFromMS
		finishedAt := snapshot.ObservedToMS
		reason := "complete"
		run := storage.SyncRun{
			ID:                snapshot.SyncRunID,
			AccountID:         current.ID,
			ServerID:          current.ServerID,
			EndpointID:        endpointID,
			CredentialVersion: current.CredentialVersion,
			ConfigVersion:     current.ConfigVersion,
			Kind:              "snapshot",
			State:             "succeeded",
			DueAtMS:           startedAt,
			NotBeforeMS:       startedAt,
			StartedAtMS:       &startedAt,
			FinishedAtMS:      &finishedAt,
			Attempt:           1,
			CompletionReason:  &reason,
		}
		if err := tx.Create(&run).Error; err != nil {
			return err
		}
		if err := tx.Create(&snapshot).Error; err != nil {
			return err
		}
		if err := recordPositionExcursions(tx, snapshot, positions, isMT5); err != nil {
			return err
		}
		if !isMT5 {
			if err := captureRestActivity(tx, current, snapshot, positions, settings); err != nil {
				return err
			}
		}
		if len(observations) > 0 && current.CurrentSnapshotID != nil && spec.Account.CurrentSnapshotID != nil && *current.CurrentSnapshotID == *spec.Account.CurrentSnapshotID {
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(&observations, 100).Error; err != nil {
				return err
			}
		}
		if err := tx.Where("account_id = ?", current.ID).Delete(&storage.Position{}).Error; err != nil {
			return err
		}
		if len(positions) > 0 {
			if err := tx.CreateInBatches(&positions, 100).Error; err != nil {
				return err
			}
		}
		var nextAt int64
		if overrideInterval > 0 {
			nextAt = NextSnapshotAt(current.ID, time.UnixMilli(snapshot.ObservedToMS), overrideInterval).UnixMilli()
		} else {
			nextAt, err = restNextSnapshot(tx, current.ID, snapshot, interval)
			if err != nil {
				return err
			}
		}
		updates := map[string]any{
			"current_snapshot_id":         snapshot.ID,
			"next_sync_at_ms":             nextAt,
			"failure_count":               0,
			"last_collection_endpoint_id": endpointID,
		}
		if blockedUntil > 0 {
			updates["rest_blocked_until_ms"] = blockedUntil
			if current.DailyFailureCount == 0 && !current.DailySyncPaused {
				updates["next_daily_sync_at_ms"] = min(current.NextDailySyncAtMS, snapshot.ObservedToMS+1000)
			}
			if !current.HistorySyncPaused {
				updates["next_history_sync_at_ms"] = min(current.NextHistorySyncAtMS, snapshot.ObservedToMS+1000)
			}
		}
		if current.IncludedAtMS == nil && snapshot.USDScale != nil {
			updates["included_at_ms"] = snapshot.ObservedToMS
			updates["initial_statistical_equity"] = snapshot.Equity.Sub(snapshot.Credit)
		}
		if err := tx.Model(&current).Updates(updates).Error; err != nil {
			return err
		}
		var server storage.Server
		if err := tx.First(&server, "id = ?", current.ServerID).Error; err == nil {
			if server.ActiveTimeRulesetID == nil {
				_ = ensureAutomaticTime(tx, &server, s.Now())
			}
			if endpointChanged && !isMT5 {
				if err := refreshClockCalibration(tx, &server, s.Now()); err != nil {
					return err
				}
			}
		}
		persistedAccount = current
		persistedAccount.CurrentSnapshotID = &snapshot.ID
		persistedAccount.FailureCount = 0
		return nil
	})
	if err != nil {
		return false, err
	}
	s.Coalescer().RecordPersisted(persistedAccount, endpointID, snapshot, positions, isMT5)
	return marketRest, nil
}

// FailLivePermanent records a terminal permanent error encountered by the
// real-time streaming channel (such as ReadOnlyRequired or ServerRejected)
// regardless of NextSyncAtMS, disabling further automatic retries cleanly.
func (s *Service) FailLivePermanent(ctx context.Context, spec LiveJobSpec, endpointID string, failure Failure) error {
	now := s.Now().UnixMilli()
	err := s.Store.Write(ctx, storage.High, func(tx *gorm.DB) error {
		var current storage.Account
		if err := tx.First(&current, "id = ? AND removed_at_ms IS NULL", spec.Account.ID).Error; err != nil {
			return err
		}
		if current.ConfigVersion != spec.Account.ConfigVersion || !current.SyncEnabled {
			return nil
		}
		if endpointID == "" {
			endpointID = collectionEndpointID(current)
		}
		code := failure.Code
		op := failure.Operation
		run := storage.SyncRun{
			ID:                storage.NewID(),
			AccountID:         current.ID,
			ServerID:          current.ServerID,
			EndpointID:        endpointID,
			CredentialVersion: current.CredentialVersion,
			ConfigVersion:     current.ConfigVersion,
			Kind:              "snapshot",
			State:             "failed",
			DueAtMS:           now,
			NotBeforeMS:       now,
			StartedAtMS:       &now,
			FinishedAtMS:      &now,
			Attempt:           current.FailureCount + 1,
			ErrorCode:         &code,
			ErrorOperation:    &op,
			RawStatus:         failure.Status,
		}
		if err := tx.Create(&run).Error; err != nil {
			return err
		}
		return tx.Model(&current).Updates(map[string]any{
			"sync_enabled":  false,
			"failure_count": current.FailureCount + 1,
		}).Error
	})
	if err == nil {
		s.Coalescer().RecordFailure(spec.Account.ID)
	}
	return err
}

// BuildLiveState creates a LiveState payload from a freshly collected snapshot.
func BuildLiveState(account storage.Account, protocol, endpointID string, endpointRev int64, snapshot storage.Snapshot, positions []storage.Position, marketRest bool, staleAfter time.Duration, cadenceMS int64, persisted bool) LiveState {
	return buildLiveStateFromSnapshot(account, protocol, endpointID, endpointRev, snapshot, positions, marketRest, staleAfter, cadenceMS, persisted)
}

func buildLiveStateFromSnapshot(account storage.Account, protocol, endpointID string, endpointRev int64, snapshot storage.Snapshot, positions []storage.Position, marketRest bool, staleAfter time.Duration, cadenceMS int64, persisted bool) LiveState {
	var marginPtr *decimal.Decimal
	if snapshot.Margin != nil {
		marginPtr = decimalPtr(*snapshot.Margin)
	}
	return LiveState{
		AccountID:        account.ID,
		Protocol:         protocol,
		ConfigVersion:    account.ConfigVersion,
		EndpointID:       endpointID,
		EndpointRevision: endpointRev,
		Currency:         snapshot.NativeCurrency,
		ObservedFromMS:   snapshot.ObservedFromMS,
		ObservedToMS:     snapshot.ObservedToMS,
		HasSnapshot:      true,
		SyncEnabled:      account.SyncEnabled,
		SyncState:        "succeeded",
		Stale:            false,
		StaleAfter:       staleAfter,
		MarketRest:       marketRest,
		Balance:          decimalPtr(snapshot.Balance),
		Credit:           decimalPtr(snapshot.Credit),
		Equity:           decimalPtr(snapshot.Equity),
		Margin:           marginPtr,
		FloatingProfit:   decimalPtr(snapshot.FloatingNetProfit),
		Positions:        BuildPositionViews(positions),
		StreamMode:       DeriveStreamMode(account.SyncEnabled, marketRest, false),
		CadenceMS:        cadenceMS,
		Persisted:        persisted,
		UpdatedAt:        time.Now(),
	}
}

func IsBrokenGate(err error) bool {
	return errors.Is(err, vault.ErrUnavailable) || errors.Is(err, vault.ErrDecrypt) || errors.Is(err, ErrEndpoint) || errors.Is(err, ErrTarget)
}

func RetryDelay(failures int64) time.Duration {
	switch failures {
	case 0:
		return time.Minute
	case 1:
		return 2 * time.Minute
	default:
		return 5 * time.Minute
	}
}

// SnapshotRetryDelay gives transient snapshot failures one quick retry. History
// keeps its independent budget; repeated failures fall back to bounded backoff.
func SnapshotRetryDelay(failure Failure, failures int64) time.Duration {
	if !failure.Permanent && !failure.Canceled && (failure.Code == string(mt4.Timeout) || failure.Code == string(mt4.ConnectionFailed)) {
		if failures == 0 {
			return 3 * time.Second
		}
		return RetryDelay(failures - 1)
	}
	return RetryDelay(failures)
}
