package mt5

import (
	"context"
	"net"
	"strconv"
	"time"

	"portexa/mt5/internal/protocol"
)

// FetchHistory returns deals in the half-open wall-clock window.
func FetchHistory(ctx context.Context, cfg Config, window HistoryRange) (HistoryResult, error) {
	result, err := FetchHistoryWithOptions(ctx, cfg, window, HistoryOptions{})
	if phase, ok := err.(*HistoryError); ok {
		err = phase.Err
	}
	return result, err
}

type HistoryPhase string

const (
	HistoryConnect     HistoryPhase = "connect"
	HistoryHandshake   HistoryPhase = "handshake"
	HistoryAccountSync HistoryPhase = "account_sync"
	HistoryDeals       HistoryPhase = "deals"
)

// HistoryPhaseEvent carries structured redacted telemetry for one FetchHistoryWithOptions phase.
type HistoryPhaseEvent struct {
	Phase        HistoryPhase
	Duration     time.Duration
	PayloadBytes int
	DealsCount   int
	NetErrClass  NetErrClass
	Detail       string
	Err          error
}

type HistoryOptions struct {
	// SetupTimeout covers TCP, authentication and account synchronization.
	// A zero value uses the caller's deadline for the entire request.
	SetupTimeout time.Duration
	// DialTimeout optionally bounds only TCP dial establishment.
	// When <= 0, the default dial timeout is used.
	DialTimeout time.Duration
	OnPhase     func(HistoryPhase, time.Duration, error)
	// OnPhaseEvent optionally receives structured redacted phase telemetry
	// including payload bytes, deal count, and fine-grained error diagnostics.
	OnPhaseEvent func(HistoryPhaseEvent)
}

type HistoryError struct {
	Phase       HistoryPhase
	NetErrClass NetErrClass
	Detail      string
	Err         error
}

func (e *HistoryError) Error() string {
	return "mt5 history " + string(e.Phase) + ": " + e.Err.Error()
}
func (e *HistoryError) Unwrap() error { return e.Err }

func (options HistoryOptions) finishPhase(phase HistoryPhase, started time.Time, payloadBytes, dealsCount int, err error) error {
	duration := time.Since(started)
	netClass := NetErrorClass(err)
	detail := ErrorDetail(err)
	if options.OnPhase != nil {
		options.OnPhase(phase, duration, err)
	}
	if options.OnPhaseEvent != nil {
		options.OnPhaseEvent(HistoryPhaseEvent{
			Phase:        phase,
			Duration:     duration,
			PayloadBytes: payloadBytes,
			DealsCount:   dealsCount,
			NetErrClass:  netClass,
			Detail:       detail,
			Err:          err,
		})
	}
	if err != nil {
		return &HistoryError{
			Phase:       phase,
			NetErrClass: netClass,
			Detail:      detail,
			Err:         err,
		}
	}
	return nil
}

// FetchHistoryWithOptions allows a separate connection setup budget while
// keeping the full caller deadline for a session that is ready to read deals.
func FetchHistoryWithOptions(ctx context.Context, cfg Config, window HistoryRange, options HistoryOptions) (HistoryResult, error) {
	if !validConfig(cfg) || window.Start >= window.End || window.End > 1<<31-1 {
		return HistoryResult{}, ErrConfig
	}

	setupCtx := ctx
	if options.SetupTimeout > 0 {
		var cancel context.CancelFunc
		setupCtx, cancel = context.WithTimeout(ctx, options.SetupTimeout)
		defer cancel()
	}
	target := net.JoinHostPort(cfg.IPAddress, strconv.Itoa(cfg.Port))
	dialTimeout := options.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 20 * time.Second
	}
	d := net.Dialer{Timeout: dialTimeout}
	started := time.Now()
	conn, err := d.DialContext(setupCtx, "tcp", target)
	if err != nil {
		err = classifyDialError(setupCtx, err)
	}
	if err = options.finishPhase(HistoryConnect, started, 0, 0, err); err != nil {
		return HistoryResult{}, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	started = time.Now()
	if options.SetupTimeout > 0 {
		deadline, _ := setupCtx.Deadline()
		if err = conn.SetDeadline(deadline); err != nil {
			return HistoryResult{}, options.finishPhase(HistoryHandshake, started, 0, 0, sessionProtocolErrorForPhase(setupCtx, string(HistoryHandshake), err))
		}
	} else if deadline, ok := ctx.Deadline(); ok {
		if err = conn.SetDeadline(deadline); err != nil {
			return HistoryResult{}, options.finishPhase(HistoryHandshake, started, 0, 0, sessionProtocolErrorForPhase(setupCtx, string(HistoryHandshake), err))
		}
	}
	session, err := protocol.HandshakeAndAuthenticate(conn, conn, cfg.Login, cfg.Password)
	handshakeBytes := 0
	if session != nil {
		handshakeBytes = session.HandshakeBytes
	}
	if err = options.finishPhase(HistoryHandshake, started, handshakeBytes, 0, sessionProtocolErrorForPhase(setupCtx, string(HistoryHandshake), err)); err != nil {
		return HistoryResult{}, err
	}

	syncOpts := protocol.SyncOptions{
		InstallationNumber: cfg.InstallationNumber,
		DeviceID:           cfg.DeviceID,
		MarketCache:        cfg.MarketCache,
	}
	started = time.Now()
	syncRes, err := protocol.PerformSync(conn, conn, session, cfg.Login, syncOpts)
	syncBytes := 0
	if syncRes != nil {
		syncBytes = syncRes.PayloadBytes
	}
	err = sessionProtocolErrorForPhase(setupCtx, string(HistoryAccountSync), err)
	if err == nil && options.SetupTimeout > 0 {
		if deadline, ok := ctx.Deadline(); ok {
			err = sessionProtocolErrorForPhase(ctx, string(HistoryAccountSync), conn.SetDeadline(deadline))
		} else {
			err = sessionProtocolErrorForPhase(setupCtx, string(HistoryAccountSync), conn.SetDeadline(time.Time{}))
		}
	}
	if err = options.finishPhase(HistoryAccountSync, started, syncBytes, 0, err); err != nil {
		return HistoryResult{}, err
	}

	started = time.Now()
	dealsRes, err := protocol.FetchHistoryDealsWithStats(conn, session.OutState, session.InState, 4, cfg.Login, window.Start, window.End)
	if err = options.finishPhase(HistoryDeals, started, dealsRes.PayloadBytes, len(dealsRes.Deals), sessionProtocolErrorForPhase(ctx, string(HistoryDeals), err)); err != nil {
		return HistoryResult{}, err
	}

	res := HistoryResult{
		Account: Account{
			Server:   cfg.Server,
			Currency: syncRes.Account.Currency,
			Balance:  syncRes.Account.Balance,
			Credit:   syncRes.Account.Credit,
			Leverage: syncRes.Account.Leverage,
			Investor: syncRes.Account.IsInvestor,
		},
	}

	for _, d := range dealsRes.Deals {
		res.Deals = append(res.Deals, Deal{
			Ticket:      d.Ticket,
			Order:       d.Order,
			PositionID:  d.Position,
			WallTimeMS:  d.Time,
			Symbol:      d.Symbol,
			Type:        DealType(d.Type),
			Entry:       DealEntry(d.Entry),
			Digits:      d.Digits,
			VolumeUnits: d.VolumeUnits,
			Price:       d.Price,
			SL:          d.SL,
			TP:          d.TP,
			Profit:      d.Profit,
			Commission:  d.Commission,
			Swap:        d.Swap,
			Fee:         d.Fee,
			Comment:     d.Comment,
		})
	}

	return res, nil
}
