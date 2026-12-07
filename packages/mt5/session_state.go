package mt5

import (
	"bytes"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"

	"portexa/mt5/internal/protocol"
)

type quoteEntry struct {
	bid     float64
	ask     float64
	last    float64
	hasBid  bool
	hasAsk  bool
	hasLast bool
	timeMS  int64
}

type sessionState struct {
	mu              sync.RWMutex
	account         Account
	positions       []Position
	orders          []PendingOrder
	catalogMode     CatalogMode
	marketCache     []byte
	payloadBytes    int
	symbolSpecs     map[string]SymbolSpec
	idToSymbol      map[uint32]string
	quotes          map[uint32]quoteEntry
	seenDealTickets map[uint64]struct{}
}

func newSessionState(initial Result, specs map[string]SymbolSpec) *sessionState {
	clonedSpecs := maps.Clone(specs)
	if clonedSpecs == nil {
		clonedSpecs = make(map[string]SymbolSpec)
	}
	idMap := make(map[uint32]string, len(clonedSpecs))
	for name, spec := range clonedSpecs {
		if spec.SymbolID != 0 {
			idMap[spec.SymbolID] = name
		}
	}
	return &sessionState{
		account:         initial.Account,
		positions:       slices.Clone(initial.Positions),
		orders:          slices.Clone(initial.Orders),
		catalogMode:     initial.CatalogMode,
		marketCache:     bytes.Clone(initial.MarketCache),
		payloadBytes:    initial.PayloadBytes,
		symbolSpecs:     clonedSpecs,
		idToSymbol:      idMap,
		quotes:          make(map[uint32]quoteEntry),
		seenDealTickets: make(map[uint64]struct{}),
	}
}

func (st *sessionState) snapshot() Result {
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.snapshotLocked()
}

func (st *sessionState) snapshotLocked() Result {
	return Result{
		Account:      st.account,
		Positions:    slices.Clone(st.positions),
		Orders:       slices.Clone(st.orders),
		CatalogMode:  st.catalogMode,
		MarketCache:  bytes.Clone(st.marketCache),
		PayloadBytes: st.payloadBytes,
	}
}

func (st *sessionState) symbolSpecsClone() map[string]SymbolSpec {
	st.mu.RLock()
	defer st.mu.RUnlock()
	if len(st.symbolSpecs) == 0 {
		return nil
	}
	return maps.Clone(st.symbolSpecs)
}

// resolveSubscriptions resolves requested symbol names (and any available
// cross-currency conversion symbols for profit rate refresh) to symbol IDs.
func (st *sessionState) resolveSubscriptions(symbols []string) ([]uint32, []string, error) {
	st.mu.RLock()
	defer st.mu.RUnlock()

	if len(symbols) == 0 {
		return nil, nil, nil
	}
	seenID := make(map[uint32]struct{}, len(symbols)*2)
	var ids []uint32
	var names []string

	addSpec := func(spec SymbolSpec) {
		if spec.SymbolID == 0 {
			return
		}
		if _, dup := seenID[spec.SymbolID]; dup {
			return
		}
		seenID[spec.SymbolID] = struct{}{}
		ids = append(ids, spec.SymbolID)
		names = append(names, spec.Symbol)
	}

	acctBase, _ := accountBaseCurrency(st.account.Currency)
	for _, sym := range symbols {
		spec, ok := st.symbolSpecs[sym]
		if !ok || spec.SymbolID == 0 {
			return nil, nil, ErrSymbolNotFound
		}
		addSpec(spec)

		// Auto-include available cross-currency conversion symbol if profit currency differs.
		if convSpec, ok := st.findConversionSpecLocked(spec, acctBase); ok {
			addSpec(convSpec)
		}
	}
	return ids, names, nil
}

func (st *sessionState) symbolNameByID(id uint32) string {
	st.mu.RLock()
	name := st.idToSymbol[id]
	st.mu.RUnlock()
	return name
}

func (st *sessionState) applyQuoteSnapshots(records []protocol.QuoteSnapshotRecord) ([]Tick, Result) {
	st.mu.Lock()
	defer st.mu.Unlock()

	ticks := make([]Tick, 0, len(records))
	for _, rec := range records {
		sym, ok := st.idToSymbol[rec.SymbolID]
		if !ok {
			continue
		}
		spec := st.symbolSpecs[sym]
		q := st.quotes[rec.SymbolID]
		q.timeMS = int64(rec.TimeSec) * 1000
		if rec.HasBid {
			q.bid = protocol.ScalePrice(rec.BidRaw, spec.Digits)
			q.hasBid = true
		}
		if rec.HasAsk {
			q.ask = protocol.ScalePrice(rec.AskRaw, spec.Digits)
			q.hasAsk = true
		}
		if rec.HasLast {
			q.last = protocol.ScalePrice(rec.LastRaw, spec.Digits)
			q.hasLast = true
		}
		st.quotes[rec.SymbolID] = q
		ticks = append(ticks, Tick{
			SymbolID: rec.SymbolID,
			Symbol:   sym,
			TimeMS:   q.timeMS,
			Bid:      q.bid,
			Ask:      q.ask,
			Last:     q.last,
			HasBid:   rec.HasBid,
			HasAsk:   rec.HasAsk,
			HasLast:  rec.HasLast,
		})
	}
	if len(ticks) > 0 {
		st.recalcPositionsLocked()
	}
	return ticks, st.snapshotLocked()
}

func (st *sessionState) applyTicks(records []protocol.TickRecord) ([]Tick, Result) {
	st.mu.Lock()
	defer st.mu.Unlock()

	ticks := make([]Tick, 0, len(records))
	anyPriceUpdated := false
	for _, rec := range records {
		sym, ok := st.idToSymbol[rec.SymbolID]
		if !ok {
			continue
		}
		spec := st.symbolSpecs[sym]
		q := st.quotes[rec.SymbolID]
		q.timeMS = rec.TimeMS
		// Partial field merge: NEVER overwrite absent Bid/Ask/Last sides (e.g. mask 0xc1/0xc2/0xc0).
		if rec.HasBid {
			q.bid = protocol.ScalePrice(rec.BidRaw, spec.Digits)
			q.hasBid = true
			anyPriceUpdated = true
		}
		if rec.HasAsk {
			q.ask = protocol.ScalePrice(rec.AskRaw, spec.Digits)
			q.hasAsk = true
			anyPriceUpdated = true
		}
		if rec.HasLast {
			q.last = protocol.ScalePrice(rec.LastRaw, spec.Digits)
			q.hasLast = true
		}
		st.quotes[rec.SymbolID] = q
		ticks = append(ticks, Tick{
			SymbolID:  rec.SymbolID,
			Symbol:    sym,
			TimeMS:    rec.TimeMS,
			Bid:       q.bid,
			Ask:       q.ask,
			Last:      q.last,
			HasBid:    rec.HasBid,
			HasAsk:    rec.HasAsk,
			HasLast:   rec.HasLast,
			VolumeExt: rec.VolumeExt,
			HasVolume: rec.HasVolume,
		})
	}
	if anyPriceUpdated {
		st.recalcPositionsLocked()
	}
	return ticks, st.snapshotLocked()
}

func (st *sessionState) applyAccountPump(acct *protocol.AccountSnapshot) Result {
	st.mu.Lock()
	defer st.mu.Unlock()
	if acct != nil {
		st.account.Balance = acct.Balance
		st.account.Credit = acct.Credit
		if acct.Leverage > 0 {
			st.account.Leverage = acct.Leverage
		}
		if acct.Currency != "" {
			st.account.Currency = acct.Currency
		}
		st.account.Investor = acct.IsInvestor
	}
	return st.snapshotLocked()
}

func (st *sessionState) applyOrderPump(items []protocol.OrderPumpItem) Result {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, item := range items {
		ord := orderFromProtocol(item.Order, st.symbolSpecs)
		idx := -1
		for i := range st.orders {
			if st.orders[i].Ticket == ord.Ticket {
				idx = i
				break
			}
		}
		if item.Removed {
			if idx >= 0 {
				st.orders = slices.Delete(st.orders, idx, idx+1)
			}
			continue
		}
		if idx >= 0 {
			st.orders[idx] = ord
		} else {
			st.orders = append(st.orders, ord)
		}
	}
	return st.snapshotLocked()
}

func (st *sessionState) applyDealPositionPump(items []protocol.DealPositionPumpItem) (*Deal, Result) {
	st.mu.Lock()
	defer st.mu.Unlock()

	var lastDeal *Deal
	for _, item := range items {
		if item.HasPosition {
			pos := positionFromProtocol(item.Position, st.symbolSpecs)
			idx := st.findPositionIndexLocked(pos.Identifier, pos.NativeTicket, pos.ID)
			if idx >= 0 {
				st.positions[idx] = pos
			} else {
				st.positions = append(st.positions, pos)
			}
		} else if item.PositionClosed {
			var posID, nativeID, fallbackID uint64
			if item.Position.Identifier != 0 || item.Position.NativeTicket != 0 || item.Position.Ticket != 0 {
				posID = item.Position.Identifier
				nativeID = item.Position.NativeTicket
				fallbackID = item.Position.Ticket
			}
			if posID == 0 && item.HasDeal {
				posID = item.Deal.Position
			}
			if idx := st.findPositionIndexLocked(posID, nativeID, fallbackID); idx >= 0 {
				st.positions = slices.Delete(st.positions, idx, idx+1)
			}
		}

		if item.HasDeal {
			d := dealFromProtocol(item.Deal)
			lastDeal = &d
			if _, seen := st.seenDealTickets[d.Ticket]; !seen {
				if len(st.seenDealTickets) >= 16384 {
					clear(st.seenDealTickets)
				}
				st.seenDealTickets[d.Ticket] = struct{}{}
				st.applyDealBalanceDeltaLocked(d)
			}
		}
	}
	st.recalcPositionsLocked()
	return lastDeal, st.snapshotLocked()
}

func (st *sessionState) findPositionIndexLocked(identifier, nativeTicket, id uint64) int {
	for i := range st.positions {
		p := st.positions[i]
		if identifier != 0 && (p.Identifier == identifier || p.ID == identifier) {
			return i
		}
		if nativeTicket != 0 && (p.NativeTicket == nativeTicket || p.ID == nativeTicket) {
			return i
		}
		if id != 0 && (p.ID == id || p.Identifier == id) {
			return i
		}
	}
	return -1
}

func (st *sessionState) applyDealBalanceDeltaLocked(d Deal) {
	switch d.Type {
	case DealCredit:
		st.account.Credit += d.Profit
	case DealBalance, DealCharge, DealCorrection, DealBonus,
		DealCommission, DealCommissionDaily, DealCommissionMonthly,
		DealCommissionAgentDaily, DealCommissionAgentMonthly,
		DealInterest, DealDividend, DealDividendFranked, DealTax:
		st.account.Balance += d.Profit + d.Commission + d.Swap + d.Fee
	case DealBuy, DealSell:
		if d.Entry == EntryOut || d.Entry == EntryOutBy || d.Entry == EntryInOut {
			st.account.Balance += d.Profit + d.Commission + d.Swap + d.Fee
		} else if d.Entry == EntryIn && (d.Commission != 0 || d.Fee != 0) {
			st.account.Balance += d.Commission + d.Fee
		}
	}
}

func (st *sessionState) recalcPositionsLocked() {
	acctBase, centScale := accountBaseCurrency(st.account.Currency)
	for i := range st.positions {
		p := &st.positions[i]
		spec, hasSpec := st.symbolSpecs[p.Symbol]
		if !st.hasRelevantQuoteLocked(p, spec, hasSpec, acctBase) {
			continue
		}
		closePrice := p.CurrentPrice
		if hasSpec && spec.SymbolID != 0 {
			if q, ok := st.quotes[spec.SymbolID]; ok {
				if p.Side == 0 && q.hasBid && q.bid > 0 {
					closePrice = q.bid
				} else if p.Side == 1 && q.hasAsk && q.ask > 0 {
					closePrice = q.ask
				}
			}
		}
		if closePrice <= 0 || p.VolumeUnits == 0 {
			continue
		}
		dir := 1.0
		if p.Side == 1 {
			dir = -1.0
		}
		priceDiff := (closePrice - p.OpenPrice) * dir
		rateProfit := st.resolveRateProfitLocked(p, spec, hasSpec, acctBase, centScale, priceDiff)
		if rateProfit <= 0 {
			continue
		}
		lots := float64(p.VolumeUnits) / 1e8
		rawProfit, ok := calcPositionRawProfit(priceDiff, lots, p.ContractSize, spec, hasSpec, rateProfit)
		if !ok {
			continue
		}
		p.CurrentPrice = closePrice
		p.RateProfit = rateProfit

		ccyDigits := p.CurrencyDigits
		if ccyDigits > 8 {
			ccyDigits = 2
		} else if ccyDigits == 0 && !strings.EqualFold(st.account.Currency, "JPY") {
			ccyDigits = 2
		}
		scale := math.Pow10(int(ccyDigits))
		p.Profit = math.Round(rawProfit*scale) / scale
	}
}

func (st *sessionState) hasRelevantQuoteLocked(p *Position, spec SymbolSpec, hasSpec bool, acctBase string) bool {
	if !hasSpec || spec.SymbolID == 0 {
		return false
	}
	if q, ok := st.quotes[spec.SymbolID]; ok {
		if (p.Side == 0 && q.hasBid && q.bid > 0) || (p.Side == 1 && q.hasAsk && q.ask > 0) {
			return true
		}
	}
	if convSpec, ok := st.findConversionSpecLocked(spec, acctBase); ok && convSpec.SymbolID != 0 {
		if q, hasQ := st.quotes[convSpec.SymbolID]; hasQ && ((q.hasBid && q.bid > 0) || (q.hasAsk && q.ask > 0)) {
			return true
		}
	}
	return false
}

func calcPositionRawProfit(priceDiff, lots, posContractSize float64, spec SymbolSpec, hasSpec bool, rateProfit float64) (float64, bool) {
	if hasSpec {
		switch spec.CalcMode {
		case 0, 2, 4, 5: // Forex, CFD, CFDLeverage, ForexNoLeverage
		case 1, 3, 0x21, 0x23, 0x24: // Futures, CFDIndex, ExchangeFutures/Options
			if spec.TickSize > 0 && spec.TickValue > 0 {
				return (priceDiff / spec.TickSize) * spec.TickValue * lots * rateProfit, true
			}
			return 0, false
		default:
			return 0, false
		}
	}
	cs := posContractSize
	if cs <= 0 && hasSpec {
		cs = spec.ContractSize
	}
	if cs <= 0 {
		return 0, false
	}
	return priceDiff * lots * cs * rateProfit, true
}

func (st *sessionState) resolveRateProfitLocked(
	p *Position,
	spec SymbolSpec,
	hasSpec bool,
	acctBase string,
	centScale float64,
	priceDiff float64,
) float64 {
	if !hasSpec || spec.CurrencyProfit == "" || strings.EqualFold(spec.CurrencyProfit, acctBase) {
		if p.RateProfit > 0 {
			return p.RateProfit
		}
		return centScale
	}
	// Cross-currency position: refresh rateProfit if conversion quote is available.
	convSpec, ok := st.findConversionSpecLocked(spec, acctBase)
	if ok && convSpec.SymbolID != 0 {
		if q, hasQ := st.quotes[convSpec.SymbolID]; hasQ {
			direct := strings.EqualFold(convSpec.CurrencyBase, spec.CurrencyProfit) &&
				strings.EqualFold(convSpec.CurrencyProfit, acctBase)
			var rawRate float64
			if direct {
				if priceDiff >= 0 && q.hasBid && q.bid > 0 {
					rawRate = q.bid
				} else if priceDiff < 0 && q.hasAsk && q.ask > 0 {
					rawRate = q.ask
				} else if q.hasBid && q.bid > 0 {
					rawRate = q.bid
				}
			} else {
				if priceDiff >= 0 && q.hasAsk && q.ask > 0 {
					rawRate = 1.0 / q.ask
				} else if priceDiff < 0 && q.hasBid && q.bid > 0 {
					rawRate = 1.0 / q.bid
				} else if q.hasAsk && q.ask > 0 {
					rawRate = 1.0 / q.ask
				}
			}
			if rawRate > 0 {
				scale := inferCentScale(centScale, rawRate, p.RateProfit)
				return rawRate * scale
			}
		}
	}
	return p.RateProfit
}

func inferCentScale(centScale, rawRate, existingRate float64) float64 {
	if centScale != 1.0 || rawRate <= 0 || existingRate <= 0 {
		return centScale
	}
	// Reject unpopulated identity rateProfit == 1.0 on low-rate pairs (e.g. JPY/USD ~0.0062).
	if existingRate == 1.0 && rawRate < 0.05 {
		return 1.0
	}
	// Some cent brokers leave AccountRecord.Currency empty or "USD" while
	// reporting cent-scaled RateProfit (100x). Preserve the 100x scale.
	ratio := existingRate / rawRate
	if ratio >= 85.0 && ratio <= 115.0 {
		return 100.0
	}
	return 1.0
}

func (st *sessionState) findConversionSpecLocked(posSpec SymbolSpec, acctBase string) (SymbolSpec, bool) {
	profitCcy := strings.ToUpper(posSpec.CurrencyProfit)
	acctBase = strings.ToUpper(acctBase)
	if profitCcy == "" || acctBase == "" || profitCcy == acctBase {
		return SymbolSpec{}, false
	}
	// Detect broker symbol suffix (e.g. "EURJPYm" -> "m", "EURJPY.pro" -> ".pro").
	suffix := symbolSuffix(posSpec.Symbol, posSpec.CurrencyBase, posSpec.CurrencyProfit)

	var fallback SymbolSpec
	hasFallback := false
	for _, cand := range st.symbolSpecs {
		if cand.SymbolID == 0 {
			continue
		}
		base := strings.ToUpper(cand.CurrencyBase)
		prof := strings.ToUpper(cand.CurrencyProfit)
		direct := base == profitCcy && prof == acctBase
		inverse := base == acctBase && prof == profitCcy
		if !direct && !inverse {
			continue
		}
		if suffix != "" && strings.HasSuffix(cand.Symbol, suffix) {
			return cand, true
		}
		if !hasFallback || (suffix == "" && len(cand.Symbol) < len(fallback.Symbol)) {
			fallback = cand
			hasFallback = true
		}
	}
	return fallback, hasFallback
}

func symbolSuffix(symbol, base, profit string) string {
	core := base + profit
	if len(core) == 6 && len(symbol) > 6 && strings.EqualFold(symbol[:6], core) {
		return symbol[6:]
	}
	return ""
}

func accountBaseCurrency(currency string) (string, float64) {
	switch strings.ToUpper(strings.TrimSpace(currency)) {
	case "USC":
		return "USD", 100.0
	case "EUC":
		return "EUR", 100.0
	case "GBC":
		return "GBP", 100.0
	case "":
		return "USD", 1.0
	default:
		return strings.ToUpper(strings.TrimSpace(currency)), 1.0
	}
}

func dealFromProtocol(d protocol.DealRecord) Deal {
	return Deal{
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
	}
}
