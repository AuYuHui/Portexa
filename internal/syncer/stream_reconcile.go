package syncer

import (
	"context"
	"errors"
	"slices"
	"sort"
	"time"

	"github.com/shopspring/decimal"
	"portexa/internal/accounts"
	"portexa/internal/storage"
	"portexa/mt4"
	"portexa/mt5"
)

func (e *Engine) checkStreamEligibility(ctx context.Context, accountID string, currentSpec accounts.LiveJobSpec) string {
	latest, err := e.accounts.LiveJob(ctx, accountID)
	clearLiveSpecSecrets(&latest)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			e.accounts.LiveHub().CloseAccount(accountID, "account_removed", "账户已删除")
			return "account_removed"
		}
		if accounts.IsBrokenGate(err) {
			e.transitionLiveMode(accountID, accounts.StreamModePaused, false, "paused", false, 0, "gate_unavailable")
			return "paused"
		}
		return ""
	}
	if latest.Account.ConfigVersion != currentSpec.Account.ConfigVersion {
		e.accounts.LiveHub().ClearAccount(accountID)
		e.accounts.Coalescer().Clear(accountID)
		return "config_changed"
	}
	if !latest.SyncEnabled {
		e.transitionLiveMode(accountID, accounts.StreamModePaused, false, "paused", false, 0, "paused")
		return "paused"
	}
	if latest.MarketRest {
		e.transitionLiveMode(accountID, accounts.StreamModeMarketRest, true, "succeeded", true, 0, "market_rest")
		return "market_rest"
	}
	return ""
}

func (e *Engine) reconcileStream(
	ctx context.Context,
	accountID string,
	currentSpec *accounts.LiveJobSpec,
	opened *openedStream,
	trigger string,
	forceRebuild bool,
) (stopReason string, symbols []string, needsRebuild bool) {
	started := time.Now()
	latest, err := e.accounts.LiveJob(ctx, accountID)
	if err != nil {
		clearLiveSpecSecrets(&latest)
		if errors.Is(err, storage.ErrNotFound) {
			e.accounts.LiveHub().CloseAccount(accountID, "account_removed", "账户已删除")
			return "account_removed", nil, false
		}
		if accounts.IsBrokenGate(err) {
			e.transitionLiveMode(accountID, accounts.StreamModePaused, false, "paused", false, 0, "gate_unavailable")
			return "paused", nil, false
		}
		return "", nil, forceRebuild
	}
	if latest.Account.ConfigVersion != currentSpec.Account.ConfigVersion {
		clearLiveSpecSecrets(&latest)
		e.accounts.LiveHub().ClearAccount(accountID)
		e.accounts.Coalescer().Clear(accountID)
		return "config_changed", nil, false
	}
	if !latest.SyncEnabled {
		clearLiveSpecSecrets(&latest)
		e.transitionLiveMode(accountID, accounts.StreamModePaused, false, "paused", false, 0, "paused")
		return "paused", nil, false
	}
	if latest.MarketRest {
		clearLiveSpecSecrets(&latest)
		e.transitionLiveMode(accountID, accounts.StreamModeMarketRest, true, "succeeded", true, 0, "market_rest")
		return "market_rest", nil, false
	}

	reconcileCtx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()

	target := accounts.CollectionTarget{
		ID:       latest.EndpointID,
		Revision: latest.EndpointRevision,
		MT4:      latest.Config,
		MT5:      latest.MT5Config,
	}
	sample, outcome := collectHedged[liveSample](e, reconcileCtx, latest.Account, nil, "", "reconcile", target, latest.Backups,
		func(attempt context.Context, ep endpointAttempt) (liveSample, error) {
			s := liveSample{started: time.Now()}
			var fetchErr error
			if ep.MT5 != nil {
				s.mt5, fetchErr = e.callMT5Fetch(attempt, latest.Account, ep)
			} else {
				s.mt4, fetchErr = e.callMT4Fetch(attempt, latest.Account, ep, mt4.Options{})
			}
			return s, fetchErr
		})
	clearTargetSecrets(&target)
	clearLiveSpecSecrets(&latest)

	elapsed := time.Since(started)
	if outcome.Err != nil {
		netClass := e.netErrClassForProtocol(opened.protocol, outcome.Err)
		e.logger.Warn("stream_session_reconciled",
			"account_id", accountID,
			"protocol", opened.protocol,
			"endpoint_slot", opened.slot,
			"trigger", trigger,
			"ok", false,
			"drifted", false,
			"needs_rebuild", forceRebuild,
			"duration_ms", elapsed.Milliseconds(),
			"net_err_class", netClass,
		)
		return "", nil, forceRebuild
	}

	now := time.Now()
	fakeJob := accounts.Job{
		Account:          latest.Account,
		Run:              storage.SyncRun{ID: storage.NewID(), AccountID: latest.Account.ID, EndpointID: outcome.EndpointID},
		EndpointRevision: outcome.EndpointRevision,
	}
	var authSnap storage.Snapshot
	var authPos []storage.Position
	var convErr error
	if opened.protocol == "mt5" {
		fakeJob.MT5Config = &mt5.Config{}
		authSnap, authPos, convErr = convertMT5(fakeJob, sample.mt5, sample.started.UnixMilli(), now.UnixMilli())
	} else {
		authSnap, authPos, convErr = Convert(fakeJob, sample.mt4, sample.started.UnixMilli(), now.UnixMilli())
	}
	if convErr != nil {
		return "", nil, forceRebuild
	}

	streamSnap, streamPos, _, streamErr := opened.snapshot(latest, now)
	drifted, structuralDrift := false, false
	if streamErr != nil {
		drifted, structuralDrift = true, true
	} else {
		drifted, structuralDrift = detectStreamDrift(streamSnap, streamPos, authSnap, authPos)
	}
	needsRebuild = forceRebuild || structuralDrift

	stopReason, _ = e.publishStreamSnapshot(ctx, &latest, opened, authSnap, authPos, now)
	if latest.Account.CurrentSnapshotID != nil {
		currentSpec.Account.CurrentSnapshotID = latest.Account.CurrentSnapshotID
		currentSpec.Account.FailureCount = latest.Account.FailureCount
	}
	e.logger.Info("stream_session_reconciled",
		"account_id", accountID,
		"protocol", opened.protocol,
		"endpoint_slot", opened.slot,
		"trigger", trigger,
		"ok", true,
		"drifted", drifted,
		"needs_rebuild", needsRebuild,
		"duration_ms", elapsed.Milliseconds(),
	)
	return stopReason, positionSymbols(authPos), needsRebuild
}

func (e *Engine) closeStreamGracefully(accountID string, opened *openedStream, ms *managedStream, reason string, ticksReceived, tradeUpdates uint64) {
	ms.setStopReason(reason)
	uptimeMS := time.Since(opened.openedAt).Milliseconds()
	if uptimeMS < 0 {
		uptimeMS = 0
	}
	e.logger.Info("stream_session_closed",
		"account_id", accountID,
		"protocol", opened.protocol,
		"endpoint_slot", opened.slot,
		"reason", reason,
		"uptime_ms", uptimeMS,
		"ticks_received", ticksReceived,
		"trade_updates", tradeUpdates,
	)
}

func (e *Engine) handleStreamUnexpectedDrop(
	accountID string,
	spec accounts.LiveJobSpec,
	opened *openedStream,
	ms *managedStream,
	err error,
	ticksReceived, tradeUpdates uint64,
) {
	if reason := ms.getStopReason(); reason != "" {
		e.closeStreamGracefully(accountID, opened, ms, reason, ticksReceived, tradeUpdates)
		return
	}
	isMT5 := opened.protocol == "mt5"
	if err == nil {
		err = errors.New("stream closed")
	}
	failure := e.classifyForProtocol(isMT5, err)
	netClass := e.netErrClassForProtocol(opened.protocol, err)
	uptimeMS := time.Since(opened.openedAt).Milliseconds()
	if uptimeMS < 0 {
		uptimeMS = 0
	}

	// Once a session has authenticated, stream-layer protocol or subscribe errors
	// (such as MT4 unknown push opcodes or MT5 subscribe_rejected) only indicate
	// persistent stream incompatibility — never disable the account or trip the
	// healthy endpoint circuit breaker; fall back to hedged short-polling instead.
	e.metrics.recordStreamDisconnect()
	e.metrics.recordNetErr(netClass)
	incompatible := isStreamLayerIncompatibility(isMT5, err)
	if !incompatible {
		tr := e.health.RecordFailureWithClass(accountID, opened.endpointID, 0, netClass)
		e.logCircuitTransition(spec.Account, opened.protocol, accounts.CollectionTarget{
			ID:       opened.endpointID,
			Revision: opened.endpointRv,
		}, tr, failure, netClass)
	}
	cooldown := e.streams.scheduleCooldown(accountID)

	attrs := []any{
		"account_id", accountID,
		"protocol", opened.protocol,
		"endpoint_slot", opened.slot,
		"uptime_ms", uptimeMS,
		"ticks_received", ticksReceived,
		"trade_updates", tradeUpdates,
		"net_err_class", netClass,
		"fallback_to_polling", true,
		"cooldown_ms", cooldown.Milliseconds(),
	}
	if incompatible {
		attrs = append(attrs, "code", failure.Code, "operation", failure.Operation, "stream_incompatible", true)
	}
	e.logger.Warn("stream_session_disconnected", attrs...)
	ms.setExitAction(true, false)
}

// isAccountPermanentStreamOpenError reports whether a connection/auth-phase
// failure is a true account-level permanent error (e.g. invalid credentials or
// non-investor password) rather than a streaming-layer incompatibility.
func isAccountPermanentStreamOpenError(isMT5 bool, err error, failure accounts.Failure) bool {
	if !failure.Permanent || err == nil {
		return false
	}
	if isStreamLayerIncompatibility(isMT5, err) {
		return false
	}
	if isMT5 {
		return errors.Is(err, mt5.ErrReadOnly) ||
			errors.Is(err, mt5.ErrConfig) ||
			errors.Is(err, mt5.ErrRejected)
	}
	var mt4Err *mt4.Error
	if !errors.As(err, &mt4Err) {
		return false
	}
	if mt4Err.Operation == "stream" || mt4Err.Operation == "subscribe" {
		return false
	}
	switch mt4Err.Code {
	case mt4.ReadOnlyRequired, mt4.ServerRejected, mt4.UnsupportedBuild:
		return true
	case mt4.InvalidConfig:
		return mt4Err.Operation == "config"
	default:
		return false
	}
}

// isStreamLayerIncompatibility identifies errors that only affect persistent
// streaming or quote subscription (never warranting disabling the account or
// tripping the endpoint circuit breaker for short-poll fetches).
func isStreamLayerIncompatibility(isMT5 bool, err error) bool {
	if err == nil {
		return false
	}
	if isMT5 {
		if errors.Is(err, mt5.ErrSymbolNotFound) ||
			errors.Is(err, mt5.ErrResourceLimit) ||
			errors.Is(err, mt5.ErrProtocol) ||
			mt5.ErrorDetail(err) == "subscribe_rejected" {
			return true
		}
		return false
	}
	var mt4Err *mt4.Error
	if !errors.As(err, &mt4Err) {
		return false
	}
	if mt4Err.Operation == "stream" || mt4Err.Operation == "subscribe" {
		switch mt4Err.Code {
		case mt4.UnsupportedProtocol, mt4.InvalidConfig, mt4.ResourceLimit, mt4.ServerRejected:
			return true
		}
	}
	return mt4Err.Code == mt4.UnsupportedProtocol || mt4Err.NetClass == mt4.NetErrProtocolParse
}

func (e *Engine) handleStreamPermanentFailure(
	spec accounts.LiveJobSpec,
	endpointID, slot string,
	failure accounts.Failure,
	netClass string,
	uptimeMS int64,
	ticksReceived, tradeUpdates uint64,
) {
	accountID := spec.Account.ID
	e.streams.blockPermanent(accountID, spec.Account.ConfigVersion)
	e.metrics.recordStreamDisconnect()
	e.logger.Warn("stream_session_disconnected",
		"account_id", accountID,
		"protocol", spec.Protocol,
		"endpoint_slot", slot,
		"code", failure.Code,
		"operation", failure.Operation,
		"permanent", true,
		"uptime_ms", uptimeMS,
		"ticks_received", ticksReceived,
		"trade_updates", tradeUpdates,
		"net_err_class", netClass,
		"fallback_to_polling", false,
	)

	// Persist permanent failure immediately so the account is disabled cleanly
	// without polling or reconnect loops even before NextSyncAtMS is due.
	failCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	persistSpec := spec
	clearLiveSpecSecrets(&persistSpec)
	if failErr := e.accounts.FailLivePermanent(failCtx, persistSpec, endpointID, failure); failErr != nil && !errors.Is(failErr, storage.ErrNotFound) {
		e.handleStorageError("fail_stream_permanent", failErr)
	}
	e.transitionLiveMode(accountID, accounts.StreamModePaused, false, "failed", false, 0, failure.Code)
}

func detectStreamDrift(streamSnap storage.Snapshot, streamPos []storage.Position, authSnap storage.Snapshot, authPos []storage.Position) (drifted bool, structural bool) {
	if !streamSnap.Balance.Equal(authSnap.Balance) || !streamSnap.Credit.Equal(authSnap.Credit) {
		return true, true
	}
	if len(streamPos) != len(authPos) {
		return true, true
	}
	byTicket := make(map[int64]storage.Position, len(streamPos))
	for _, p := range streamPos {
		byTicket[p.Ticket] = p
	}
	for _, p := range authPos {
		cur, ok := byTicket[p.Ticket]
		if !ok || cur.Command != p.Command || cur.Symbol != p.Symbol ||
			cur.VolumeHundredths != p.VolumeHundredths ||
			!cur.SL.Equal(p.SL) || !cur.TP.Equal(p.TP) ||
			!cur.Swap.Equal(p.Swap) || !cur.Commission.Equal(p.Commission) || !cur.Taxes.Equal(p.Taxes) {
			return true, true
		}
		if (cur.ExactLots == nil) != (p.ExactLots == nil) ||
			(cur.ExactLots != nil && !cur.ExactLots.Equal(*p.ExactLots)) {
			return true, true
		}
	}
	if streamSnap.Margin != nil && authSnap.Margin != nil {
		diff := streamSnap.Margin.Sub(*authSnap.Margin).Abs()
		if diff.GreaterThan(decimal.NewFromFloat(0.01)) {
			return true, false
		}
	}
	return false, false
}

func positionSymbols(positions []storage.Position) []string {
	var symbols []string
	for _, p := range positions {
		if (p.Command == 0 || p.Command == 1) && p.Symbol != "" {
			symbols = append(symbols, p.Symbol)
		}
	}
	return uniqueSortedSymbols(symbols)
}

func uniqueSortedSymbols(symbols []string) []string {
	if len(symbols) == 0 {
		return nil
	}
	out := make([]string, 0, len(symbols))
	for _, s := range symbols {
		if s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return slices.Compact(out)
}

func subsetOfSorted(sub, sup []string) bool {
	if len(sub) > len(sup) {
		return false
	}
	for _, item := range sub {
		if _, found := slices.BinarySearch(sup, item); !found {
			return false
		}
	}
	return true
}

func clearLiveSpecSecrets(spec *accounts.LiveJobSpec) {
	spec.Config.Password = ""
	if spec.MT5Config != nil {
		spec.MT5Config.Password = ""
	}
}
