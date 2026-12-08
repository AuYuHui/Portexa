package syncer

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"portexa/internal/accounts"
	"portexa/internal/storage"
	"portexa/mt4"
	"portexa/mt5"
)

const (
	mt5HistorySetupLimit  = 5 * time.Second
	mt5HistoryBackupFloor = 8 * time.Second
	defaultHedgeDelay     = 2500 * time.Millisecond
)

var errHistoryRetryBudget = errors.New("insufficient time for a backup history attempt")

// AttemptSummary is a sanitized summary of a single endpoint attempt for logs.
type AttemptSummary struct {
	Slot         string           `json:"slot"`
	Op           string           `json:"op"`
	Code         string           `json:"code"`
	NetErrClass  string           `json:"net_err_class,omitempty"`
	Detail       string           `json:"detail,omitempty"`
	MS           int64            `json:"ms"`
	PhasesMS     map[string]int64 `json:"phases_ms,omitempty"`
	CacheHit     *bool            `json:"cache_hit,omitempty"`
	CatalogMode  string           `json:"catalog_mode,omitempty"`
	PayloadBytes int              `json:"payload_bytes,omitempty"`
	Hedged       bool             `json:"hedged,omitempty"`
	Won          bool             `json:"won,omitempty"`
}

func collectionConnectionFailure(err error) bool {
	var failure *mt4.Error
	if errors.As(err, &failure) {
		return failure.Code == mt4.ConnectionFailed || failure.Code == mt4.Timeout
	}
	var socket *net.OpError
	var netErr net.Error
	return errors.As(err, &socket) ||
		(errors.As(err, &netErr) && netErr.Timeout()) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, os.ErrDeadlineExceeded) ||
		errors.Is(err, mt5.ErrConnection) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

type endpointAttempt struct {
	accounts.CollectionTarget
	accountID    string
	number       int
	setupTimeout time.Duration
	slot         string
	hedged       bool
	telemetry    *attemptTelemetry
}

type collectOutcome struct {
	EndpointID       string
	EndpointRevision int64
	EndpointSlot     string
	Attempts         []AttemptSummary
	PhasesMS         map[string]int64
	CacheHit         *bool
	CatalogMode      string
	PayloadBytes     int
	NetErrClass      string
	Detail           string
	HedgedWon        bool
	Err              error
}

func (o collectOutcome) logAttrs() []any {
	var attrs []any
	if len(o.PhasesMS) > 0 {
		attrs = append(attrs, "phases_ms", o.PhasesMS)
	}
	if o.CacheHit != nil {
		attrs = append(attrs, "cache_hit", *o.CacheHit)
	}
	if o.CatalogMode != "" {
		attrs = append(attrs, "catalog_mode", o.CatalogMode)
	}
	if o.PayloadBytes > 0 {
		attrs = append(attrs, "payload_bytes", o.PayloadBytes)
	}
	if o.NetErrClass != "" {
		attrs = append(attrs, "net_err_class", o.NetErrClass)
	}
	if o.Detail != "" {
		attrs = append(attrs, "detail", o.Detail)
	}
	return attrs
}

type hedgedResult[T any] struct {
	idx         int
	target      accounts.CollectionTarget
	slot        string
	hedged      bool
	halfOpen    bool
	started     time.Time
	duration    time.Duration
	telemetry   *attemptTelemetry
	value       T
	err         error
	fromPreFail bool
}

func cloneCollectionTarget(t accounts.CollectionTarget) accounts.CollectionTarget {
	cp := t
	if t.MT5 != nil {
		mt5Copy := *t.MT5
		cp.MT5 = &mt5Copy
	}
	return cp
}

func clearTargetSecrets(t *accounts.CollectionTarget) {
	t.MT4.Password = ""
	if t.MT5 != nil {
		t.MT5.Password = ""
	}
}

func protocolName(target accounts.CollectionTarget) string {
	if target.MT5 != nil {
		return "mt5"
	}
	return "mt4"
}

func (e *Engine) netErrClass(err error) string {
	return e.netErrClassForProtocol("", err)
}

func (e *Engine) netErrClassForProtocol(protocol string, err error) string {
	if err == nil {
		return ""
	}
	if e.netErrClassifier != nil {
		if c := e.netErrClassifier(err); c != "" {
			return c
		}
	}
	return ClassifyProtocolNetError(protocol, err)
}

func (e *Engine) classifyForProtocol(isMT5 bool, err error) accounts.Failure {
	if isMT5 {
		return classifyMT5(err)
	}
	return classify(err)
}

func (e *Engine) logCircuitTransition(account storage.Account, protocol string, target accounts.CollectionTarget, tr CircuitTransition, failure accounts.Failure, netClass string) {
	slot := accounts.EndpointSlot(account, target.ID)
	if tr.Opened {
		e.logger.Warn("endpoint_circuit_opened",
			"account_id", account.ID,
			"protocol", protocol,
			"endpoint_slot", slot,
			"endpoint_revision", target.Revision,
			"consecutive_failures", tr.ConsecutiveFailures,
			"cooldown_ms", tr.Cooldown.Milliseconds(),
			"code", failure.Code,
			"net_err_class", netClass,
		)
	}
	if tr.Closed {
		e.logger.Info("endpoint_circuit_closed",
			"account_id", account.ID,
			"protocol", protocol,
			"endpoint_slot", slot,
			"endpoint_revision", target.Revision,
			"previous_open_level", tr.PreviousOpenLevel,
		)
	}
}

func (e *Engine) effectiveHedgeDelay(ctx context.Context) time.Duration {
	delay := e.hedgeDelay
	if delay <= 0 {
		delay = defaultHedgeDelay
	}
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return 10 * time.Millisecond
		}
		if remaining < delay*2 {
			scaled := remaining / 3
			if scaled < 25*time.Millisecond {
				scaled = 25 * time.Millisecond
			}
			if scaled < delay {
				delay = scaled
			}
		}
	}
	return delay
}

// collectHedged executes snapshot collection using health-ranked endpoints with
// short-term circuit breaking and concurrent hedged requests when the primary
// endpoint is slow or fails with a connection/timeout error.
func collectHedged[T any](
	e *Engine,
	ctx context.Context,
	account storage.Account,
	run any,
	runID string,
	kind string,
	initial accounts.CollectionTarget,
	backups []string,
	fetch func(context.Context, endpointAttempt) (T, error),
) (T, collectOutcome) {
	var zero T
	isMT5 := initial.MT5 != nil
	proto := protocolName(initial)

	candidateIDs := make([]string, 0, 1+len(backups))
	candidateIDs = append(candidateIDs, initial.ID)
	candidateIDs = append(candidateIDs, backups...)
	ranked := e.health.RankCandidates(account.ID, candidateIDs)

	initialSlot := accounts.EndpointSlot(account, initial.ID)
	outcome := collectOutcome{
		EndpointID:       initial.ID,
		EndpointRevision: initial.Revision,
		EndpointSlot:     initialSlot,
		Attempts:         make([]AttemptSummary, 0, len(ranked)),
	}

	type activeFlight struct {
		cancel   context.CancelFunc
		target   accounts.CollectionTarget
		slot     string
		started  time.Time
		hedged   bool
		halfOpen bool
	}

	resCh := make(chan hedgedResult[T], len(ranked)+1)
	var wg sync.WaitGroup
	flights := make(map[int]activeFlight)
	nextIdx := 0
	attemptNum := 0

	resolveTarget := func(endpointID string) (accounts.CollectionTarget, error) {
		if endpointID == initial.ID {
			return cloneCollectionTarget(initial), nil
		}
		return e.accounts.PrepareCollectionTarget(ctx, account, endpointID)
	}

	launchNext := func(hedged bool) (bool, error) {
		for nextIdx < len(ranked) {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			idx := nextIdx
			cand := ranked[idx]
			nextIdx++
			halfOpen := cand.State == circuitStateHalfOpen
			if halfOpen && !e.health.AcquireHalfOpen(account.ID, cand.EndpointID) {
				continue
			}
			target, err := resolveTarget(cand.EndpointID)
			if err != nil {
				if halfOpen {
					e.health.ReleaseHalfOpen(account.ID, cand.EndpointID)
				}
				if errors.Is(err, accounts.ErrEndpoint) || errors.Is(err, accounts.ErrTarget) || errors.Is(err, storage.ErrNotFound) {
					continue
				}
				return false, err
			}
			attemptNum++
			num := attemptNum
			slot := accounts.EndpointSlot(account, target.ID)
			attemptCtx, cancel := context.WithCancel(ctx)
			started := time.Now()
			// Clone credentials exclusively for the worker goroutine, then scrub the metadata copy.
			workerTarget := cloneCollectionTarget(target)
			clearTargetSecrets(&target)
			flights[idx] = activeFlight{
				cancel:   cancel,
				target:   target,
				slot:     slot,
				started:  started,
				hedged:   hedged,
				halfOpen: halfOpen,
			}
			wg.Add(1)
			go func(attemptTarget accounts.CollectionTarget) {
				defer wg.Done()
				defer clearTargetSecrets(&attemptTarget)
				tel := newAttemptTelemetry()
				val, callErr := fetch(attemptCtx, endpointAttempt{
					CollectionTarget: attemptTarget,
					accountID:        account.ID,
					number:           num,
					slot:             slot,
					hedged:           hedged,
					telemetry:        tel,
				})
				if callErr == nil {
					callErr = attemptCtx.Err()
				}
				// Scrub secrets before publishing result to avoid plaintext residue or MT5 pointer races.
				clearTargetSecrets(&attemptTarget)
				resCh <- hedgedResult[T]{
					idx:       idx,
					target:    attemptTarget,
					slot:      slot,
					hedged:    hedged,
					halfOpen:  halfOpen,
					started:   started,
					duration:  time.Since(started),
					telemetry: tel,
					value:     val,
					err:       callErr,
				}
			}(workerTarget)
			return true, nil
		}
		return false, nil
	}

	launched, prepErr := launchNext(false)
	if prepErr != nil {
		outcome.Err = prepErr
		return zero, outcome
	}
	if !launched {
		outcome.Err = accounts.ErrEndpoint
		return zero, outcome
	}

	hedgeDelay := e.effectiveHedgeDelay(ctx)
	var hedgeTimer *time.Timer
	var hedgeC <-chan time.Time
	armHedge := func() {
		if hedgeTimer != nil {
			hedgeTimer.Stop()
		}
		if nextIdx < len(ranked) && len(flights) == 1 {
			hedgeTimer = time.NewTimer(hedgeDelay)
			hedgeC = hedgeTimer.C
		} else {
			hedgeC = nil
		}
	}
	armHedge()
	cancelAndDrainFlights := func() []activeFlight {
		drained := make([]activeFlight, 0, len(flights))
		for idx, fl := range flights {
			drained = append(drained, fl)
			fl.cancel()
			delete(flights, idx)
		}
		wg.Wait()
		for _, fl := range drained {
			if fl.halfOpen {
				e.health.ReleaseHalfOpen(account.ID, fl.target.ID)
			}
		}
		return drained
	}
	defer func() {
		if hedgeTimer != nil {
			hedgeTimer.Stop()
		}
		cancelAndDrainFlights()
	}()

	var lastErr error
	var lastFailure accounts.Failure
	var lastTelemetry telemetrySnapshot
	var lastNetClass string
	var lastDetail string
	var primaryFailure accounts.Failure
	hasPrimaryFailure := false

	for len(flights) > 0 {
		select {
		case res := <-resCh:
			delete(flights, res.idx)
			telSnap := res.telemetry.snapshot()
			if res.err == nil {
				// Winner found!
				if telSnap.CacheHit != nil {
					e.metrics.recordCacheHit(*telSnap.CacheHit)
				}
				outcome.Attempts = append(outcome.Attempts, AttemptSummary{
					Slot:         res.slot,
					Op:           kind,
					Code:         "ok",
					MS:           res.duration.Milliseconds(),
					PhasesMS:     telSnap.PhasesMS,
					CacheHit:     telSnap.CacheHit,
					CatalogMode:  telSnap.CatalogMode,
					PayloadBytes: telSnap.PayloadBytes,
					Hedged:       res.hedged,
					Won:          true,
				})
				outcome.PhasesMS = telSnap.PhasesMS
				outcome.CacheHit = telSnap.CacheHit
				outcome.CatalogMode = telSnap.CatalogMode
				outcome.PayloadBytes = telSnap.PayloadBytes
				losers := cancelAndDrainFlights()
				// Only penalize a slow primary beaten by a hedged backup; never penalize
				// an innocent hedged backup canceled because the primary finished first.
				beatenPrimarySlot := ""
				for _, loser := range losers {
					if res.hedged && !loser.hedged {
						if beatenPrimarySlot == "" {
							beatenPrimarySlot = loser.slot
						}
						tr := e.health.RecordFailureWithClass(account.ID, loser.target.ID, time.Since(loser.started), "read_timeout")
						e.metrics.recordNetErr("read_timeout")
						e.logCircuitTransition(account, proto, loser.target, tr, accounts.Failure{Code: "timeout", Operation: kind}, "read_timeout")
					}
				}
				tr := e.health.RecordSuccess(account.ID, res.target.ID, res.duration)
				e.logCircuitTransition(account, proto, res.target, tr, accounts.Failure{}, "")

				if res.target.ID != initial.ID {
					if run != nil {
						if _, switchErr := e.accounts.SwitchCollectionTarget(ctx, account, run, runID, res.target.ID); switchErr != nil {
							outcome.Err = switchErr
							return zero, outcome
						}
					}
					fbFailure := lastFailure
					if hasPrimaryFailure {
						fbFailure = primaryFailure
					}
					if fbFailure.Code == "" {
						fbFailure = accounts.Failure{Code: "hedged_slow_primary", Operation: kind}
					}
					e.logger.Info("collection_endpoint_fallback",
						"account_id", account.ID,
						"run_id", runID,
						"kind", kind,
						"protocol", proto,
						"attempt", len(outcome.Attempts),
						"code", fbFailure.Code,
						"operation", fbFailure.Operation,
						"from_slot", initialSlot,
						"to_slot", res.slot,
						"from_endpoint_revision", initial.Revision,
						"to_endpoint_revision", res.target.Revision,
					)
				}
				if res.hedged && beatenPrimarySlot != "" {
					outcome.HedgedWon = true
					e.metrics.recordHedgedWin()
					e.logger.Info("hedged_attempt_won",
						"account_id", account.ID,
						"run_id", runID,
						"kind", kind,
						"protocol", proto,
						"winner_slot", res.slot,
						"loser_slot", beatenPrimarySlot,
						"winner_ms", res.duration.Milliseconds(),
						"hedge_delay_ms", hedgeDelay.Milliseconds(),
					)
				}
				outcome.EndpointID = res.target.ID
				outcome.EndpointRevision = res.target.Revision
				outcome.EndpointSlot = res.slot
				outcome.Err = nil
				return res.value, outcome
			}

			// Attempt failed.
			failure := e.classifyForProtocol(isMT5, res.err)
			netClass := e.netErrClassForProtocol(proto, res.err)
			if telSnap.NetErrClass != "" && (netClass == "" || netClass == "other") {
				netClass = telSnap.NetErrClass
			}
			detail := telSnap.Detail
			if detail == "" && isMT5 {
				detail = mt5.ErrorDetail(res.err)
			}
			outcome.Attempts = append(outcome.Attempts, AttemptSummary{
				Slot:         res.slot,
				Op:           failure.Operation,
				Code:         failure.Code,
				NetErrClass:  netClass,
				Detail:       detail,
				MS:           res.duration.Milliseconds(),
				PhasesMS:     telSnap.PhasesMS,
				CacheHit:     telSnap.CacheHit,
				CatalogMode:  telSnap.CatalogMode,
				PayloadBytes: telSnap.PayloadBytes,
				Hedged:       res.hedged,
			})
			lastErr = res.err
			lastFailure = failure
			lastTelemetry = telSnap
			lastNetClass = netClass
			lastDetail = detail
			if res.idx == 0 && !hasPrimaryFailure {
				primaryFailure = failure
				hasPrimaryFailure = true
			}

			connFail := collectionConnectionFailure(res.err)
			if connFail && !errors.Is(ctx.Err(), context.Canceled) {
				tr := e.health.RecordFailureWithClass(account.ID, res.target.ID, res.duration, netClass)
				e.metrics.recordNetErr(netClass)
				e.logCircuitTransition(account, proto, res.target, tr, failure, netClass)
			} else {
				if !errors.Is(ctx.Err(), context.Canceled) {
					e.metrics.recordNetErr(netClass)
				}
				if res.halfOpen {
					e.health.ReleaseHalfOpen(account.ID, res.target.ID)
				}
			}

			// Permanent / explicit rejection must stop immediately without sending credentials to backups.
			if !connFail {
				cancelAndDrainFlights()
				outcome.EndpointID = res.target.ID
				outcome.EndpointRevision = res.target.Revision
				outcome.EndpointSlot = res.slot
				outcome.PhasesMS = telSnap.PhasesMS
				outcome.CacheHit = telSnap.CacheHit
				outcome.CatalogMode = telSnap.CatalogMode
				outcome.PayloadBytes = telSnap.PayloadBytes
				outcome.NetErrClass = netClass
				outcome.Detail = detail
				outcome.Err = res.err
				return zero, outcome
			}

			// Connection/timeout failure: immediately advance to the next healthy backup if available.
			if nextIdx < len(ranked) && len(flights) < 2 && ctx.Err() == nil {
				_, launchErr := launchNext(len(flights) > 0)
				if launchErr != nil && len(flights) == 0 {
					outcome.Err = launchErr
					return zero, outcome
				}
			}
			armHedge()

		case <-hedgeC:
			hedgeC = nil
			if nextIdx < len(ranked) && len(flights) < 2 && ctx.Err() == nil {
				_, launchErr := launchNext(true)
				if launchErr != nil && len(flights) == 0 {
					outcome.Err = launchErr
					return zero, outcome
				}
			}
			armHedge()
		}
	}

	if ctx.Err() != nil && errors.Is(ctx.Err(), context.Canceled) {
		lastErr = ctx.Err()
	}
	outcome.PhasesMS = lastTelemetry.PhasesMS
	outcome.CacheHit = lastTelemetry.CacheHit
	outcome.CatalogMode = lastTelemetry.CatalogMode
	outcome.PayloadBytes = lastTelemetry.PayloadBytes
	outcome.NetErrClass = lastNetClass
	outcome.Detail = lastDetail
	outcome.Err = lastErr
	return zero, outcome
}

// collect executes sequential failover with health-based ordering and circuit
// breaking for heavy history/daily/clock requests (avoiding duplicate heavy deal downloads).
func (e *Engine) collect(ctx context.Context, account storage.Account, run any, runID string, kind string, target accounts.CollectionTarget, backups []string, setupOnly bool, fetch func(context.Context, endpointAttempt) error) collectOutcome {
	_, backfill := run.(*storage.HistoryRun)
	mt5Backfill := backfill && setupOnly
	isMT5 := target.MT5 != nil
	proto := protocolName(target)

	candidateIDs := make([]string, 0, 1+len(backups))
	candidateIDs = append(candidateIDs, target.ID)
	candidateIDs = append(candidateIDs, backups...)
	ranked := e.health.RankCandidates(account.ID, candidateIDs)

	outcome := collectOutcome{
		EndpointID:       target.ID,
		EndpointRevision: target.Revision,
		EndpointSlot:     accounts.EndpointSlot(account, target.ID),
		Attempts:         make([]AttemptSummary, 0, len(ranked)),
	}

	current := target
	var err error
	var prevFailure accounts.Failure
	prevSlot := outcome.EndpointSlot
	prevRev := current.Revision
	attempted := 0
	for i, cand := range ranked {
		if ctxErr := ctx.Err(); ctxErr != nil {
			outcome.EndpointID = current.ID
			outcome.EndpointRevision = current.Revision
			outcome.EndpointSlot = accounts.EndpointSlot(account, current.ID)
			outcome.Err = ctxErr
			return outcome
		}
		if cand.EndpointID != current.ID {
			switched, switchErr := e.accounts.SwitchCollectionTarget(ctx, account, run, runID, cand.EndpointID)
			if switchErr != nil {
				if errors.Is(switchErr, accounts.ErrEndpoint) || errors.Is(switchErr, accounts.ErrTarget) || errors.Is(switchErr, storage.ErrNotFound) {
					continue
				}
				outcome.EndpointID = current.ID
				outcome.EndpointRevision = current.Revision
				outcome.EndpointSlot = accounts.EndpointSlot(account, current.ID)
				outcome.Err = switchErr
				return outcome
			}
			if attempted > 0 {
				e.logger.Info("collection_endpoint_fallback",
					"account_id", account.ID,
					"run_id", runID,
					"kind", kind,
					"protocol", proto,
					"attempt", attempted+1,
					"code", prevFailure.Code,
					"operation", prevFailure.Operation,
					"from_slot", prevSlot,
					"to_slot", accounts.EndpointSlot(account, switched.ID),
					"from_endpoint_revision", prevRev,
					"to_endpoint_revision", switched.Revision,
				)
			}
			current = switched
		}
		halfOpen := cand.State == circuitStateHalfOpen
		if halfOpen && !e.health.AcquireHalfOpen(account.ID, current.ID) {
			continue
		}
		attempted++
		wasDegradedBefore := e.health.IsDegraded(account.ID, current.ID)
		remainingCandidates := len(ranked) - 1 - i
		slot := accounts.EndpointSlot(account, current.ID)
		tel := newAttemptTelemetry()
		options := endpointAttempt{
			CollectionTarget: current,
			accountID:        account.ID,
			number:           attempted,
			slot:             slot,
			telemetry:        tel,
		}

		attempt, cancel := ctx, func() {}
		if deadline, ok := ctx.Deadline(); ok && remainingCandidates > 0 {
			remaining := time.Until(deadline)
			if remaining <= 0 {
				if halfOpen {
					e.health.ReleaseHalfOpen(account.ID, current.ID)
				}
				outcome.EndpointID = current.ID
				outcome.EndpointRevision = current.Revision
				outcome.EndpointSlot = slot
				outcome.Err = context.DeadlineExceeded
				return outcome
			}
			if setupOnly {
				share := remaining / time.Duration(remainingCandidates+1)
				options.setupTimeout = share
				if mt5Backfill {
					options.setupTimeout = min(share, mt5HistorySetupLimit)
				}
			}
		}

		started := time.Now()
		err = fetch(attempt, options)
		if err == nil {
			err = attempt.Err()
		}
		cancel()
		elapsed := time.Since(started)
		telSnap := tel.snapshot()

		if err == nil {
			if telSnap.CacheHit != nil {
				e.metrics.recordCacheHit(*telSnap.CacheHit)
			}
			tr := e.health.RecordSuccess(account.ID, current.ID, elapsed)
			e.logCircuitTransition(account, proto, current, tr, accounts.Failure{}, "")
			outcome.Attempts = append(outcome.Attempts, AttemptSummary{
				Slot:         slot,
				Op:           kind,
				Code:         "ok",
				MS:           elapsed.Milliseconds(),
				PhasesMS:     telSnap.PhasesMS,
				CacheHit:     telSnap.CacheHit,
				CatalogMode:  telSnap.CatalogMode,
				PayloadBytes: telSnap.PayloadBytes,
				Won:          true,
			})
			outcome.EndpointID = current.ID
			outcome.EndpointRevision = current.Revision
			outcome.EndpointSlot = slot
			outcome.PhasesMS = telSnap.PhasesMS
			outcome.CacheHit = telSnap.CacheHit
			outcome.CatalogMode = telSnap.CatalogMode
			outcome.PayloadBytes = telSnap.PayloadBytes
			outcome.Err = nil
			return outcome
		}

		failure := e.classifyForProtocol(isMT5, err)
		netClass := e.netErrClassForProtocol(proto, err)
		if telSnap.NetErrClass != "" && (netClass == "" || netClass == "other") {
			netClass = telSnap.NetErrClass
		}
		detail := telSnap.Detail
		if detail == "" && isMT5 {
			detail = mt5.ErrorDetail(err)
		}
		prevFailure = failure
		prevSlot = slot
		prevRev = current.Revision
		outcome.PhasesMS = telSnap.PhasesMS
		outcome.CacheHit = telSnap.CacheHit
		outcome.CatalogMode = telSnap.CatalogMode
		outcome.PayloadBytes = telSnap.PayloadBytes
		outcome.NetErrClass = netClass
		outcome.Detail = detail
		outcome.Attempts = append(outcome.Attempts, AttemptSummary{
			Slot:         slot,
			Op:           failure.Operation,
			Code:         failure.Code,
			NetErrClass:  netClass,
			Detail:       detail,
			MS:           elapsed.Milliseconds(),
			PhasesMS:     telSnap.PhasesMS,
			CacheHit:     telSnap.CacheHit,
			CatalogMode:  telSnap.CatalogMode,
			PayloadBytes: telSnap.PayloadBytes,
		})

		dealsTimeout := mt5Backfill && failure.Code == "timeout" && failure.Operation == string(mt5.HistoryDeals)
		setupTimeout := mt5Backfill && failure.Code == "timeout" && (failure.Operation == string(mt5.HistoryConnect) ||
			failure.Operation == string(mt5.HistoryHandshake) || failure.Operation == string(mt5.HistoryAccountSync))

		if setupTimeout || collectionConnectionFailure(err) {
			if !errors.Is(ctx.Err(), context.Canceled) {
				tr := e.health.RecordFailureWithClass(account.ID, current.ID, elapsed, netClass)
				e.metrics.recordNetErr(netClass)
				e.logCircuitTransition(account, proto, current, tr, failure, netClass)
			} else if halfOpen {
				e.health.ReleaseHalfOpen(account.ID, current.ID)
			}
		} else {
			if !errors.Is(ctx.Err(), context.Canceled) {
				e.metrics.recordNetErr(netClass)
			}
			if halfOpen {
				e.health.ReleaseHalfOpen(account.ID, current.ID)
			}
		}

		if dealsTimeout {
			// If this endpoint was already degraded and we still have healthy backup(s)
			// plus enough budget, allow switching to a healthy endpoint once; otherwise
			// return promptly so adaptive bisection splits the window immediately.
			hasBudget := true
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < mt5HistoryBackupFloor {
				hasBudget = false
			}
			if !wasDegradedBefore || remainingCandidates == 0 || !hasBudget {
				outcome.EndpointID = current.ID
				outcome.EndpointRevision = current.Revision
				outcome.EndpointSlot = slot
				outcome.Err = err
				return outcome
			}
		} else if !setupTimeout && !collectionConnectionFailure(err) {
			break
		}

		if deadline, ok := ctx.Deadline(); mt5Backfill && remainingCandidates > 0 && ok &&
			!errors.Is(ctx.Err(), context.Canceled) && time.Until(deadline) < mt5HistoryBackupFloor {
			outcome.EndpointID = current.ID
			outcome.EndpointRevision = current.Revision
			outcome.EndpointSlot = slot
			outcome.Err = errors.Join(err, errHistoryRetryBudget)
			return outcome
		}

		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				err = ctx.Err()
			}
			break
		}
	}

	outcome.EndpointID = current.ID
	outcome.EndpointRevision = current.Revision
	outcome.EndpointSlot = accounts.EndpointSlot(account, current.ID)
	outcome.Err = err
	return outcome
}
