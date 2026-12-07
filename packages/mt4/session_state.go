package mt4

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"portexa/mt4/internal/protocol"
)

type sessionState struct {
	baseResult        Result
	account           protocol.AccountInfo
	symbolsRaw        []byte
	symbolsByName     map[string]protocol.SymbolSpec
	symbolsByIndex    map[uint16]protocol.SymbolSpec
	spreadDiffs       [protocol.ConGroupSecCount]int32
	hasSpreadDiffs    bool
	subscribedIndices map[uint16]bool
	quotes            map[string]Quote
	initialOrders     map[int32]protocol.TradeInfo
}

func newSessionState(initial Result, raw protocol.SessionResult) (*sessionState, error) {
	symbolsRaw := bytes.Clone(raw.Symbols.Data)
	specs, err := protocol.ParseSymbols(symbolsRaw)
	if err != nil {
		return nil, err
	}
	acct := raw.Account
	acct.Raw = bytes.Clone(raw.Account.Raw)
	acct.Orders = slices.Clone(raw.Account.Orders)
	diffs, hasDiffs := protocol.ParseGroupSpreadDiffs(acct.Raw)

	st := &sessionState{
		baseResult:        initial,
		account:           acct,
		symbolsRaw:        symbolsRaw,
		symbolsByName:     make(map[string]protocol.SymbolSpec, len(specs)),
		symbolsByIndex:    make(map[uint16]protocol.SymbolSpec, len(specs)),
		spreadDiffs:       diffs,
		hasSpreadDiffs:    hasDiffs,
		subscribedIndices: make(map[uint16]bool),
		quotes:            make(map[string]Quote),
		initialOrders:     make(map[int32]protocol.TradeInfo, len(acct.Orders)),
	}
	for _, spec := range specs {
		st.indexSymbol(spec)
	}
	for _, ord := range acct.Orders {
		if ord.Time40 == 0 && (ord.Command == 0 || ord.Command == 1) {
			st.initialOrders[ord.Ticket] = ord
		}
	}
	return st, nil
}

func (s *sessionState) indexSymbol(spec protocol.SymbolSpec) {
	if spec.Symbol == "" {
		return
	}
	if prev, ok := s.symbolsByName[spec.Symbol]; ok && prev.HasValidIndex && prev.SymbolIndex != spec.SymbolIndex {
		if existing, exists := s.symbolsByIndex[prev.SymbolIndex]; exists && existing.Symbol == spec.Symbol {
			delete(s.symbolsByIndex, prev.SymbolIndex)
		}
	}
	s.symbolsByName[spec.Symbol] = spec
	if spec.HasValidIndex {
		s.symbolsByIndex[spec.SymbolIndex] = spec
	}
}

func (s *sessionState) lookupSymbol(name string) (protocol.SymbolSpec, bool) {
	if spec, ok := s.symbolsByName[name]; ok {
		return spec, true
	}
	for k, spec := range s.symbolsByName {
		if strings.EqualFold(k, name) {
			return spec, true
		}
	}
	return protocol.SymbolSpec{}, false
}

func (s *sessionState) resolveSymbolIndices(symbols []string) ([]uint16, error) {
	indices := make([]uint16, 0, len(symbols))
	for _, name := range symbols {
		spec, ok := s.lookupSymbol(name)
		if !ok {
			return nil, fmt.Errorf("unknown symbol %q", name)
		}
		if !spec.HasValidIndex {
			return nil, fmt.Errorf("symbol %q has no valid uint16 quote index", spec.Symbol)
		}
		indices = append(indices, spec.SymbolIndex)
	}
	slices.Sort(indices)
	indices = slices.Compact(indices)
	if len(indices) > protocol.MaxSubscribeSymbols {
		return nil, protocol.ErrResourceLimit
	}
	return indices, nil
}

func (s *sessionState) setSubscribed(indices []uint16) {
	next := make(map[uint16]bool, len(indices))
	for _, idx := range indices {
		next[idx] = true
	}
	s.subscribedIndices = next
}

func (s *sessionState) subscribedCount() int {
	return len(s.subscribedIndices)
}

// conversionSymbols expands symbols with any available broker FX conversion pairs
// needed to value cross-currency open positions in the account's currency.
func (s *sessionState) conversionSymbols(symbols []string) []string {
	acctCurr, _ := effectiveAccountCurrency(s.account.Currency)
	seen := make(map[string]bool, len(symbols)*2)
	out := make([]string, 0, len(symbols)*2)
	add := func(name string) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		out = append(out, name)
	}
	for _, name := range symbols {
		spec, ok := s.lookupSymbol(name)
		if !ok {
			add(name)
			continue
		}
		add(spec.Symbol)
		if acctCurr == "" {
			continue
		}
		baseCurr, profitCurr, suffix := symbolCurrencies(spec)
		if profitCurr == "" || profitCurr == acctCurr {
			continue
		}
		// Inverse Forex pair (e.g. USDJPY on USD): symbol itself is the conversion rate.
		if spec.ProfitMode == protocol.ProfitModeForex && baseCurr == acctCurr {
			continue
		}
		if conv, ok := s.findConversionSymbol(profitCurr, acctCurr, suffix); ok {
			add(conv.Symbol)
			continue
		}
		// Two-hop triangulation via USD (matches MetaTrader4Terminal 0x1000a45f0..0x1000a4818).
		if acctCurr != "USD" && profitCurr != "USD" {
			leg1, ok1 := s.findConversionSymbol(profitCurr, "USD", suffix)
			leg2, ok2 := s.findConversionSymbol("USD", acctCurr, suffix)
			if ok1 && ok2 {
				add(leg1.Symbol)
				add(leg2.Symbol)
			}
		}
	}
	return out
}

func (s *sessionState) findConversionSymbol(fromCurr, toCurr, suffix string) (protocol.SymbolSpec, bool) {
	directPrefix := fromCurr + toCurr
	inversePrefix := toCurr + fromCurr
	if suffix != "" {
		for _, cand := range []string{directPrefix + suffix, inversePrefix + suffix} {
			if spec, ok := s.lookupSymbol(cand); ok && spec.HasValidIndex {
				return spec, true
			}
		}
	}
	for _, cand := range []string{directPrefix, inversePrefix} {
		if spec, ok := s.lookupSymbol(cand); ok && spec.HasValidIndex {
			return spec, true
		}
	}
	// Fallback for broker-suffixed FX pairs when position symbol has no 6-char suffix (e.g. CFD JP225 + USDJPY.c).
	var best protocol.SymbolSpec
	hasBest := false
	for _, spec := range s.symbolsByName {
		if !spec.HasValidIndex || len(spec.Symbol) < 6 {
			continue
		}
		head := strings.ToUpper(spec.Symbol[:6])
		if head != directPrefix && head != inversePrefix {
			continue
		}
		if !hasBest || len(spec.Symbol) < len(best.Symbol) {
			best = spec
			hasBest = true
		}
	}
	return best, hasBest
}

func (s *sessionState) spreadDiffFor(spec protocol.SymbolSpec) int32 {
	if !s.hasSpreadDiffs || spec.GroupType >= protocol.ConGroupSecCount {
		return 0
	}
	return s.spreadDiffs[spec.GroupType]
}

// applyTicks merges one 0x97 batch into quote state and recalculates affected
// open positions and account equity. Unsubscribed indices are silently ignored.
// Records with Time == 0 update DailyHigh/DailyLow only and never overwrite Bid/Ask.
func (s *sessionState) applyTicks(rawTicks []protocol.RawTick) ([]Quote, *Account, uint64) {
	var updated []Quote
	var priceChanged bool
	var tickCount uint64

	for _, raw := range rawTicks {
		if !s.subscribedIndices[raw.SymbolIndex] {
			continue
		}
		spec, ok := s.symbolsByIndex[raw.SymbolIndex]
		if !ok {
			continue
		}
		tickCount++
		q := s.quotes[spec.Symbol]
		q.Symbol = spec.Symbol
		q.SymbolIndex = spec.SymbolIndex

		if raw.IsDailyHighLow {
			if spec.Digits >= 0 && spec.Digits <= 12 {
				scale := math.Pow10(int(spec.Digits))
				q.DailyHigh = float64(raw.DailyHighRaw) / scale
				q.DailyLow = float64(raw.DailyLowRaw) / scale
				s.quotes[spec.Symbol] = q
			}
			continue
		}

		bid, ask := protocol.ApplySpreadDiff(spec, s.spreadDiffFor(spec), raw.Bid, raw.Ask)
		q.Time = raw.Time
		q.Bid = bid
		q.Ask = ask
		s.quotes[spec.Symbol] = q
		updated = append(updated, q)
		priceChanged = true
	}

	if !priceChanged {
		return nil, nil, tickCount
	}
	s.recalcPositionsFromQuotes()
	s.recalcEquity()
	acct := s.accountSnapshot()
	return updated, &acct, tickCount
}

func (s *sessionState) recalcPositionsFromQuotes() {
	for i := range s.account.Orders {
		order := &s.account.Orders[i]
		if order.Time40 != 0 {
			continue
		}
		spec, hasSpec := s.lookupSymbol(order.Symbol)
		quoteSym := order.Symbol
		if hasSpec {
			quoteSym = spec.Symbol
		}
		if q, hasQuote := s.quotes[quoteSym]; hasQuote && q.Time != 0 {
			// Verified client rule (0x1000a51d0): buy(0), sell limit(3), sell stop(5) -> Bid;
			// sell(1), buy limit(2), buy stop(4) -> Ask.
			switch order.Command {
			case 0, 3, 5:
				order.ClosePrice = q.Bid
			case 1, 2, 4:
				order.ClosePrice = q.Ask
			}
		}
		if order.Command != 0 && order.Command != 1 {
			continue
		}
		if !hasSpec {
			continue
		}
		// Only recalculate floating P/L when we have a live quote for either the
		// position symbol or its cross-currency conversion pair.
		if !s.hasRelevantQuote(quoteSym, spec) {
			continue
		}
		convRate, ok := s.resolveConvRate(*order, spec, order.ClosePrice)
		if !ok {
			continue
		}
		if profit, ok := protocol.CalculatePositionProfit(*order, spec, order.ClosePrice, convRate); ok {
			order.Profit = profit
		}
	}
}

func (s *sessionState) hasRelevantQuote(symbol string, spec protocol.SymbolSpec) bool {
	if q, ok := s.quotes[symbol]; ok && q.Time != 0 {
		return true
	}
	acctCurr, _ := effectiveAccountCurrency(s.account.Currency)
	baseCurr, profitCurr, suffix := symbolCurrencies(spec)
	if acctCurr == "" || profitCurr == "" || profitCurr == acctCurr {
		return false
	}
	if spec.ProfitMode == protocol.ProfitModeForex && baseCurr == acctCurr {
		return false
	}
	if conv, ok := s.findConversionSymbol(profitCurr, acctCurr, suffix); ok {
		if q, has := s.quotes[conv.Symbol]; has && q.Time != 0 {
			return true
		}
	}
	if acctCurr != "USD" && profitCurr != "USD" {
		if leg1, ok := s.findConversionSymbol(profitCurr, "USD", suffix); ok {
			if q, has := s.quotes[leg1.Symbol]; has && q.Time != 0 {
				return true
			}
		}
		if leg2, ok := s.findConversionSymbol("USD", acctCurr, suffix); ok {
			if q, has := s.quotes[leg2.Symbol]; has && q.Time != 0 {
				return true
			}
		}
	}
	return false
}

func (s *sessionState) resolveConvRate(order protocol.TradeInfo, spec protocol.SymbolSpec, closePrice float64) (float64, bool) {
	acctCurr, scale := effectiveAccountCurrency(s.account.Currency)
	baseCurr, profitCurr, suffix := symbolCurrencies(spec)
	if acctCurr == "" || profitCurr == "" || profitCurr == acctCurr {
		if order.ConvRate > 0 {
			return order.ConvRate, true
		}
		return scale, true
	}
	// Inverse Forex pair where base currency equals account currency (e.g. USDJPY on USD/USC):
	// profit is in quote currency, converted to account currency by scale / closePrice.
	if spec.ProfitMode == protocol.ProfitModeForex && baseCurr == acctCurr {
		if closePrice <= 0 {
			return 0, false
		}
		rawRate := 1.0 / closePrice
		return rawRate * s.resolveOrderScale(order, spec, scale, rawRate, true), true
	}
	// Cross Forex or foreign-currency CFD/Futures: use live conversion pair quote if subscribed.
	dir := 1.0
	if order.Command == 1 {
		dir = -1.0
	}
	positiveProfit := (closePrice-order.OpenPrice)*dir >= 0
	if rawRate, ok := s.lookupConversionQuoteRate(profitCurr, acctCurr, suffix, positiveProfit); ok {
		return rawRate * s.resolveOrderScale(order, spec, scale, rawRate, false), true
	}
	// Two-hop triangulation via USD (matches MetaTrader4Terminal 0x1000a45f0..0x1000a4818).
	if acctCurr != "USD" && profitCurr != "USD" {
		r1, ok1 := s.lookupConversionQuoteRate(profitCurr, "USD", suffix, positiveProfit)
		r2, ok2 := s.lookupConversionQuoteRate("USD", acctCurr, suffix, positiveProfit)
		if ok1 && ok2 {
			rawRate := r1 * r2
			return rawRate * s.resolveOrderScale(order, spec, scale, rawRate, false), true
		}
	}
	if order.ConvRate > 0 {
		return order.ConvRate, true
	}
	return 0, false
}

func (s *sessionState) lookupConversionQuoteRate(fromCurr, toCurr, suffix string, positiveProfit bool) (float64, bool) {
	spec, ok := s.findConversionSymbol(fromCurr, toCurr, suffix)
	if !ok {
		return 0, false
	}
	q, hasQ := s.quotes[spec.Symbol]
	if !hasQ || q.Time == 0 || q.Bid <= 0 || q.Ask <= 0 {
		return 0, false
	}
	head := strings.ToUpper(spec.Symbol[:6])
	if head == fromCurr+toCurr {
		if positiveProfit {
			return q.Bid, true
		}
		return q.Ask, true
	}
	if positiveProfit {
		return 1.0 / q.Ask, true
	}
	return 1.0 / q.Bid, true
}

func (s *sessionState) resolveOrderScale(order protocol.TradeInfo, spec protocol.SymbolSpec, acctScale, rawRate float64, isInverseForex bool) float64 {
	if initOrd, ok := s.initialOrders[order.Ticket]; ok &&
		initOrd.ClosePrice > 0 && initOrd.OpenPrice > 0 &&
		initOrd.ClosePrice != initOrd.OpenPrice && math.Abs(initOrd.Profit) >= 0.05 {
		initRawRate := rawRate
		if isInverseForex {
			initRawRate = 1.0 / initOrd.ClosePrice
		}
		if baseProfit, valid := protocol.CalculatePositionProfit(initOrd, spec, initOrd.ClosePrice, initRawRate); valid && math.Abs(baseProfit) >= 0.05 {
			obs := initOrd.Profit / baseProfit
			switch {
			case obs >= 0.85 && obs <= 1.15:
				return 1.0
			case obs >= 85.0 && obs <= 115.0:
				return 100.0
			case obs >= 0.0085 && obs <= 0.0115:
				return 0.01
			}
		}
	}
	if acctScale != 1.0 {
		if rawRate > 0 && order.ConvRate > 0 {
			ratio := order.ConvRate / rawRate
			if ratio >= 0.85 && ratio <= 1.15 {
				return 1.0
			}
		}
		return acctScale
	}
	return inferMT4CentScale(acctScale, rawRate, order.ConvRate)
}

func inferMT4CentScale(scale, rawRate, existingRate float64) float64 {
	if scale != 1.0 || rawRate <= 0 || existingRate <= 0 {
		return scale
	}
	// Reject unpopulated identity conv_rates[0] == 1.0 on low-rate pairs (e.g. JPY/USD ~0.0062).
	if existingRate == 1.0 && rawRate < 0.05 {
		return 1.0
	}
	ratio := existingRate / rawRate
	if ratio >= 85.0 && ratio <= 115.0 {
		return 100.0
	}
	return 1.0
}

// applyTradeUpdates applies one 0x9b batch to open orders, balance/credit,
// equity, and margin.
func (s *sessionState) applyTradeUpdates(updates []protocol.TradeUpdateRecord) ([]TradeUpdate, *Account, bool) {
	out := make([]TradeUpdate, 0, len(updates))
	balanceChanged := false

	for _, upd := range updates {
		isOpenTrade := upd.Trade.Command >= 0 && upd.Trade.Command <= 5 && upd.Trade.Time40 == 0
		switch upd.Action {
		case 0: // add
			if isOpenTrade {
				s.upsertOrder(upd.Trade)
			}
		case 1: // delete / close
			s.deleteOrder(upd.Trade.Ticket)
			if upd.UpdatesBalance {
				balanceChanged = true
				s.account.Balance = upd.Balance
				s.account.Credit = upd.Credit
			}
		case 2: // modify
			if isOpenTrade {
				s.upsertOrder(upd.Trade)
			} else {
				s.deleteOrder(upd.Trade.Ticket)
			}
		}
		out = append(out, TradeUpdate{
			Action:         upd.Action,
			UpdatesBalance: upd.UpdatesBalance,
			Balance:        upd.Balance,
			Credit:         upd.Credit,
			Trade:          toPublicTrade(upd.Trade),
		})
	}

	s.recalcEquity()
	s.recalcMargin()
	acct := s.accountSnapshot()
	return out, &acct, balanceChanged
}

func (s *sessionState) upsertOrder(trade protocol.TradeInfo) {
	if trade.Time40 == 0 && (trade.Command == 0 || trade.Command == 1) {
		s.initialOrders[trade.Ticket] = trade
	}
	for i := range s.account.Orders {
		if s.account.Orders[i].Ticket == trade.Ticket {
			s.account.Orders[i] = trade
			return
		}
	}
	s.account.Orders = append(s.account.Orders, trade)
}

func (s *sessionState) deleteOrder(ticket int32) {
	delete(s.initialOrders, ticket)
	for i := range s.account.Orders {
		if s.account.Orders[i].Ticket == ticket {
			s.account.Orders = slices.Delete(s.account.Orders, i, i+1)
			return
		}
	}
}

func (s *sessionState) applySymbolsUpdate(raw []byte) error {
	specs, err := protocol.ParseSymbols(raw)
	if err != nil {
		return err
	}
	if len(specs) == 0 {
		return nil
	}
	existingPos := make(map[string]int, len(s.symbolsRaw)/protocol.SymbolStride)
	for off := 0; off+protocol.SymbolStride <= len(s.symbolsRaw); off += protocol.SymbolStride {
		name := symbolNameFromRecord(s.symbolsRaw[off : off+protocol.SymbolStride])
		if name != "" {
			existingPos[name] = off
		}
	}
	for i, spec := range specs {
		rec := raw[i*protocol.SymbolStride : (i+1)*protocol.SymbolStride]
		if pos, ok := existingPos[spec.Symbol]; ok {
			copy(s.symbolsRaw[pos:pos+protocol.SymbolStride], rec)
		} else {
			existingPos[spec.Symbol] = len(s.symbolsRaw)
			s.symbolsRaw = append(s.symbolsRaw, rec...)
		}
		s.indexSymbol(spec)
	}
	s.baseResult.Symbols.Count = len(s.symbolsRaw) / protocol.SymbolStride
	s.recalcMargin()
	return nil
}

func (s *sessionState) applyGroupsUpdate(raw []byte) error {
	if len(raw)%protocol.GroupUpdateRecordSize != 0 {
		return errors.New("group update has an invalid record boundary")
	}
	currentGroup := protocol.GroupNameFromAccount(s.account.Raw)
	if currentGroup == "" || len(s.account.Raw) < protocol.ConGroupOffset+protocol.ConGroupSize {
		return nil
	}
	for off := 0; off+protocol.GroupUpdateRecordSize <= len(raw); off += protocol.GroupUpdateRecordSize {
		rec := raw[off : off+protocol.GroupUpdateRecordSize]
		body := rec[protocol.GroupUpdateBodyOffset : protocol.GroupUpdateBodyOffset+protocol.ConGroupSize]
		name := groupNameFromRecord(body)
		if name == currentGroup {
			copy(s.account.Raw[protocol.ConGroupOffset:protocol.ConGroupOffset+protocol.ConGroupSize], body)
			s.spreadDiffs, s.hasSpreadDiffs = protocol.ParseGroupSpreadDiffs(s.account.Raw)
			s.recalcMargin()
			break
		}
	}
	return nil
}

func (s *sessionState) recalcEquity() {
	equity := s.account.Balance + s.account.Credit
	for _, order := range s.account.Orders {
		if order.Command == 0 || order.Command == 1 {
			equity += order.Profit + order.Commission + order.Swap + order.Taxes
		}
	}
	if !math.IsNaN(equity) && !math.IsInf(equity, 0) {
		s.account.Equity = equity
	}
}

func (s *sessionState) recalcMargin() {
	if len(s.account.Orders) == 0 {
		s.account.Margin = 0
		s.account.MarginAvailable = true
		return
	}
	prevMargin := s.account.Margin
	s.account.Margin = 0
	s.account.MarginAvailable = false
	if err := protocol.CalculateMargin(&s.account, s.symbolsRaw); err != nil {
		s.account.Margin = prevMargin
		s.account.MarginAvailable = false
	}
}

func (s *sessionState) accountSnapshot() Account {
	return Account{
		Leverage:          s.account.Leverage,
		Balance:           s.account.Balance,
		Credit:            s.account.Credit,
		InvestorIndicator: s.account.InvestorIndicator,
		DemoIndicator:     s.account.DemoIndicator,
		Currency:          s.account.Currency,
		Equity:            s.account.Equity,
		Margin:            s.account.Margin,
		MarginAvailable:   s.account.MarginAvailable,
	}
}

func (s *sessionState) snapshot() Result {
	res := s.baseResult
	res.Account = s.accountSnapshot()
	res.Trades = trades(s.account.Orders)
	res.FeatureRecords = slices.Clone(s.baseResult.FeatureRecords)
	res.History = slices.Clone(s.baseResult.History)
	res.HistoryCovered = slices.Clone(s.baseResult.HistoryCovered)
	return res
}

func toPublicTrade(v protocol.TradeInfo) Trade {
	return Trade{
		Ticket: v.Ticket, Symbol: v.Symbol, Comment: v.Comment, Digits: v.Digits, Command: v.Command,
		VolumeHundredths: v.VolumeHundredths, Time20: v.Time20, Time40: v.Time40,
		OpenTime: v.Time20, CloseTime: v.Time40, OpenPrice: v.OpenPrice, ClosePrice: v.ClosePrice,
		SL: v.Sl, TP: v.Tp, Commission: v.Commission, Swap: v.Swap, Profit: v.Profit, Taxes: v.Taxes,
	}
}

func effectiveAccountCurrency(curr string) (string, float64) {
	upper := strings.ToUpper(strings.TrimSpace(curr))
	switch upper {
	case "USC":
		return "USD", 100
	case "EUC":
		return "EUR", 100
	case "GBC":
		return "GBP", 100
	default:
		return upper, 1
	}
}

// symbolCurrencies resolves (baseCurr, profitCurr, suffix) following the
// verified MetaTrader4Terminal rule (0x1000a4214):
//   - ProfitModeForex (0): parses symbol[0:3], symbol[3:6], symbol[6:] directly
//     without requiring ConSymbol.currency (+0x58) to equal base currency.
//   - ProfitModeCFD (1) / ProfitModeFutures (2): uses ConSymbol.currency (+0x58)
//     directly as the profit currency.
func symbolCurrencies(spec protocol.SymbolSpec) (baseCurr, profitCurr, suffix string) {
	switch spec.ProfitMode {
	case protocol.ProfitModeForex:
		symUpper := strings.ToUpper(strings.TrimSpace(spec.Symbol))
		if len(symUpper) >= 6 && isASCIIAlpha(symUpper[:6]) {
			return symUpper[:3], symUpper[3:6], spec.Symbol[6:]
		}
		curr := strings.ToUpper(strings.TrimSpace(spec.Currency))
		if len(curr) == 3 && isASCIIAlpha(curr) {
			return "", curr, ""
		}
		return "", "", ""
	case protocol.ProfitModeCFD, protocol.ProfitModeFutures:
		curr := strings.ToUpper(strings.TrimSpace(spec.Currency))
		if len(curr) == 3 && isASCIIAlpha(curr) {
			return "", curr, ""
		}
		return "", "", ""
	default:
		return "", "", ""
	}
}

func isASCIIAlpha(s string) bool {
	for i := range len(s) {
		if s[i] < 'A' || s[i] > 'Z' {
			return false
		}
	}
	return true
}

func symbolNameFromRecord(rec []byte) string {
	raw := rec[:protocol.SymbolNameLen]
	if end := bytes.IndexByte(raw, 0); end >= 0 {
		raw = raw[:end]
	}
	return string(raw)
}

func groupNameFromRecord(body []byte) string {
	raw := body[:16]
	if end := bytes.IndexByte(raw, 0); end >= 0 {
		raw = raw[:end]
	}
	return string(raw)
}
