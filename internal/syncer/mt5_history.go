package syncer

import (
	"context"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shopspring/decimal"
	"portexa/internal/accounts"
	"portexa/internal/storage"
	"portexa/mt5"
)

const (
	mt5StreamHistoryBudget   = 12 * time.Second
	mt5StreamFallbackReserve = 8 * time.Second
)

func (e *Engine) readMT5Deals(ctx context.Context, target endpointAttempt, window mt5.HistoryRange, currency string, limit int, logger *slog.Logger) ([]storage.HistoryOrder, error) {
	logger = logger.With("attempt", target.number, "endpoint_revision", target.Revision,
		"setup_budget_ms", target.setupTimeout.Milliseconds())
	var result mt5.HistoryResult
	var err error
	reused := false
	if e.streams != nil {
		started := time.Now()
		streamCtx := ctx
		streamCancel := func() {}
		if deadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(deadline)
			if remaining > mt5StreamFallbackReserve {
				budget := min(mt5StreamHistoryBudget, remaining-mt5StreamFallbackReserve)
				streamCtx, streamCancel = context.WithTimeout(ctx, budget)
			}
		} else {
			streamCtx, streamCancel = context.WithTimeout(ctx, mt5StreamHistoryBudget)
		}
		streamRes, used, streamErr := e.streams.TryFetchMT5History(streamCtx, target.accountID, target.ID, window)
		streamCancel()
		if used {
			if streamErr == nil {
				result = streamRes
				reused = true
				logger.Info("mt5_history_phase",
					"phase", "stream_reuse",
					"duration_ms", time.Since(started).Milliseconds(),
					"state", "succeeded",
					"deals_count", len(result.Deals),
				)
			} else if ctx.Err() != nil {
				target.MT5.Password = ""
				return nil, ctx.Err()
			} else {
				logger.Info("mt5_history_phase",
					"phase", "stream_reuse",
					"duration_ms", time.Since(started).Milliseconds(),
					"state", "fallback",
					"net_err_class", e.netErrClassForProtocol("mt5", streamErr),
				)
			}
		}
	}
	if !reused {
		result, err = e.fetchMT5History(ctx, *target.MT5, window, mt5.HistoryOptions{
			SetupTimeout: target.setupTimeout,
			DialTimeout:  e.dialTimeout,
			OnPhaseEvent: func(ev mt5.HistoryPhaseEvent) {
				if target.telemetry != nil {
					target.telemetry.recordMT5HistoryPhase(ev)
				}
				if e.phaseObserver != nil {
					e.phaseObserver(PhaseEvent{
						Protocol:     "mt5",
						AccountID:    target.accountID,
						EndpointSlot: target.slot,
						Phase:        string(ev.Phase),
						Duration:     ev.Duration,
						PayloadBytes: ev.PayloadBytes,
						NetErrClass:  string(ev.NetErrClass),
						Detail:       ev.Detail,
					})
				}
				if ev.Err != nil {
					failure := classifyMT5(ev.Err)
					netClass := string(ev.NetErrClass)
					if netClass == "" {
						netClass = e.netErrClassForProtocol("mt5", ev.Err)
					}
					detail := ev.Detail
					if detail == "" {
						detail = mt5.ErrorDetail(ev.Err)
					}
					attrs := []any{
						"phase", string(ev.Phase),
						"duration_ms", ev.Duration.Milliseconds(),
						"state", "failed",
						"code", failure.Code,
					}
					if ev.PayloadBytes > 0 {
						attrs = append(attrs, "payload_bytes", ev.PayloadBytes)
					}
					if netClass != "" {
						attrs = append(attrs, "net_err_class", netClass)
					}
					if detail != "" {
						attrs = append(attrs, "detail", detail)
					}
					logger.Log(ctx, slog.LevelInfo, "mt5_history_phase", attrs...)
					return
				}
				attrs := []any{
					"phase", string(ev.Phase),
					"duration_ms", ev.Duration.Milliseconds(),
					"state", "succeeded",
				}
				if ev.PayloadBytes > 0 {
					attrs = append(attrs, "payload_bytes", ev.PayloadBytes)
				}
				if ev.DealsCount > 0 {
					attrs = append(attrs, "deals_count", ev.DealsCount)
				}
				logger.Info("mt5_history_phase", attrs...)
			},
		})
	}
	target.MT5.Password = ""
	if err != nil {
		target.telemetry.recordError(e.netErrClassForProtocol("mt5", err), mt5.ErrorDetail(err))
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	accCurrency := strings.ToUpper(strings.TrimSpace(result.Account.Currency))
	if currency == "" || (accCurrency != currency && !(currency == "USC" && accCurrency == "USD")) {
		return nil, ErrIncomplete
	}
	if limit > 0 && len(result.Deals) > limit {
		return nil, ErrHistoryTooLarge
	}
	orders := make([]storage.HistoryOrder, 0, len(result.Deals))
	seen := make(map[uint64]bool, len(result.Deals))
	for _, deal := range result.Deals {
		if seen[deal.Ticket] || deal.WallTimeMS < int64(window.Start)*1000 ||
			deal.WallTimeMS >= int64(window.End)*1000 {
			return nil, ErrIncomplete
		}
		order, err := normalizeMT5Deal(deal)
		if err != nil {
			return nil, err
		}
		seen[deal.Ticket] = true
		order.NativeCurrency = currency
		orders = append(orders, order)
	}
	return orders, nil
}

func normalizeMT5Deal(deal mt5.Deal) (storage.HistoryOrder, error) {
	if deal.Ticket == 0 || deal.Ticket > maxMT5BrowserTicket || deal.Order > maxMT5BrowserTicket ||
		deal.PositionID > maxMT5BrowserTicket || deal.WallTimeMS <= 0 || deal.Digits > 16 ||
		deal.VolumeUnits/1_000_000 > 1<<31-1 || !utf8.ValidString(deal.Symbol) || len(deal.Symbol) > 128 {
		return storage.HistoryOrder{}, ErrIncomplete
	}
	for _, value := range []float64{deal.Price, deal.SL, deal.TP, deal.Profit, deal.Commission, deal.Swap, deal.Fee} {
		if !finite(value) {
			return storage.HistoryOrder{}, ErrIncomplete
		}
	}
	command := int32(6)
	switch deal.Type {
	case mt5.DealBuy, mt5.DealSell:
		if deal.Entry > mt5.EntryOutBy || deal.Symbol == "" || deal.VolumeUnits == 0 {
			return storage.HistoryOrder{}, ErrIncomplete
		}
		command = int32(deal.Type)
	case mt5.DealBuyCanceled:
		command = 0
	case mt5.DealSellCanceled:
		command = 1
	case mt5.DealCredit:
		command = 7
	}

	lots := decimal.New(int64(deal.VolumeUnits), -8)
	fee := decimal.NewFromFloat(deal.Fee)
	orderTicket, positionID := int64(deal.Order), int64(deal.PositionID)
	order := storage.HistoryOrder{Ticket: int64(deal.Ticket), Command: command, Symbol: deal.Symbol, Digits: int32(deal.Digits),
		Comment: strings.ToValidUTF8(deal.Comment, "\uFFFD"), VolumeHundredths: int32(deal.VolumeUnits / 1_000_000),
		MT5DealType: &deal.Type, MT5Entry: &deal.Entry, MT5OrderTicket: &orderTicket, MT5PositionID: &positionID,
		MT5WallTimeMS: &deal.WallTimeMS, EventTimeWall: uint32(deal.WallTimeMS / 1000), ExactLots: &lots, Fee: &fee,
		ClosePrice: decimal.NewFromFloat(deal.Price), SL: decimal.NewFromFloat(deal.SL), TP: decimal.NewFromFloat(deal.TP),
		Profit: decimal.NewFromFloat(deal.Profit), Commission: decimal.NewFromFloat(deal.Commission), Swap: decimal.NewFromFloat(deal.Swap)}
	order.NetProfit = order.Profit.Add(order.Commission).Add(order.Swap).Add(fee)
	if order.ClosingTrade() {
		order.CloseTimeWall = order.EventTimeWall
	}
	return order, nil
}

func (e *Engine) convertMT5History(ctx context.Context, job accounts.HistoryJob, target endpointAttempt, logger *slog.Logger) ([]storage.HistoryOrder, error) {
	orders, err := e.readMT5Deals(ctx, target, mt5.HistoryRange{Start: job.Coverage.StartWall, End: job.HistoryEndWall()},
		job.Run.NativeCurrency, accounts.HistoryPublishLimit, logger)
	if err != nil {
		return nil, err
	}
	for i := range orders {
		order := &orders[i]
		order.AccountID, order.SourceRunID, order.UnitRevision = job.Account.ID, job.Run.ID, job.Account.UnitRevision
		if err := hashHistoryOrder(order, order.Comment); err != nil {
			return nil, err
		}
	}
	return orders, nil
}
