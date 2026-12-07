package accounts

import (
	"context"
	"math"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"portexa/internal/storage"
)

type StrategyMetrics struct {
	TotalTrades     int64           `json:"total_trades"`
	WinCount        int64           `json:"win_count"`
	LossCount       int64           `json:"loss_count"`
	WinRate         float64         `json:"win_rate"`
	GrossProfit     decimal.Decimal `json:"gross_profit"`
	GrossLoss       decimal.Decimal `json:"gross_loss"`
	NetProfit       decimal.Decimal `json:"net_profit"`
	ProfitFactor    float64         `json:"profit_factor"`
	AvgWin          decimal.Decimal `json:"avg_win"`
	AvgLoss         decimal.Decimal `json:"avg_loss"`
	TotalCommission decimal.Decimal `json:"total_commission"`
	TotalSwap       decimal.Decimal `json:"total_swap"`
}

type ActiveGrid struct {
	HasActive        bool            `json:"has_active"`
	Symbol           string          `json:"symbol"`
	Direction        string          `json:"direction"`
	DominantSide     string          `json:"dominant_side"`
	BuyCount         int             `json:"buy_count"`
	SellCount        int             `json:"sell_count"`
	BuyLots          decimal.Decimal `json:"buy_lots"`
	SellLots         decimal.Decimal `json:"sell_lots"`
	Layers           int             `json:"layers"`
	TotalLots        decimal.Decimal `json:"total_lots"`
	AvgPrice         decimal.Decimal `json:"avg_price"`
	CurrentPrice     decimal.Decimal `json:"current_price"`
	DistToCost       decimal.Decimal `json:"dist_to_cost"`
	TotalProfit      decimal.Decimal `json:"total_profit"`
	MaxHistoricLayer int             `json:"max_historic_layer"`
}

type LayerDist struct {
	Layer   int     `json:"layer"`
	Count   int     `json:"count"`
	Percent float64 `json:"percent"`
}

type GridHistory struct {
	TotalCycles       int             `json:"total_cycles"`
	CycleWinRate      float64         `json:"cycle_win_rate"`
	TotalCycleProfit  decimal.Decimal `json:"total_cycle_profit"`
	AvgCycleProfit    decimal.Decimal `json:"avg_cycle_profit"`
	LayerDistribution []LayerDist     `json:"layer_distribution"`
}

type StrategyView struct {
	AccountID       string          `json:"account_id"`
	Currency        string          `json:"currency"`
	Archetype       string          `json:"archetype"`
	Confidence      float64         `json:"confidence"`
	Tags            []string        `json:"tags"`
	BasketExitRatio float64         `json:"basket_exit_ratio"`
	SLTPRatio       float64         `json:"sltp_ratio"`
	Metrics         StrategyMetrics `json:"metrics"`
	ActiveGrid      ActiveGrid      `json:"active_grid"`
	GridHistory     GridHistory     `json:"grid_history"`
}

type strategyCacheKey struct {
	store     *storage.Store
	accountID string
}

type strategyHistorySummary struct {
	archetype        string
	confidence       float64
	tags             []string
	basketExitRatio  float64
	sltpRatio        float64
	metrics          StrategyMetrics
	gridHistory      GridHistory
	maxHistoricLayer int
}

type strategyCacheEntry struct {
	key          strategyCacheKey
	unitRevision int64
	analyticsRev int64
	headCount    int64
	headSumRev   int64
	maxTicket    int64
	summary      strategyHistorySummary
	lastUsed     int64
}

const strategyCacheMaxEntries = 64

type strategyLRUCache struct {
	mu      sync.Mutex
	entries map[strategyCacheKey]*strategyCacheEntry
	clock   atomic.Int64
}

var strategyHistoryCache = &strategyLRUCache{
	entries: make(map[strategyCacheKey]*strategyCacheEntry, strategyCacheMaxEntries),
}

func (c *strategyLRUCache) get(key strategyCacheKey) (*strategyCacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if ok {
		entry.lastUsed = c.clock.Add(1)
	}
	return entry, ok
}

func (c *strategyLRUCache) put(entry *strategyCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry.lastUsed = c.clock.Add(1)
	if _, exists := c.entries[entry.key]; !exists && len(c.entries) >= strategyCacheMaxEntries {
		var oldestKey strategyCacheKey
		var oldestTick int64
		first := true
		for k, v := range c.entries {
			if first || v.lastUsed < oldestTick {
				first = false
				oldestKey = k
				oldestTick = v.lastUsed
			}
		}
		delete(c.entries, oldestKey)
	}
	c.entries[entry.key] = entry
}

func (c *strategyLRUCache) touchAnalyticsRev(key strategyCacheKey, unitRev, headCount, headSumRev, maxTicket, analyticsRev int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[key]; ok &&
		entry.unitRevision == unitRev && entry.headCount == headCount &&
		entry.headSumRev == headSumRev && entry.maxTicket == maxTicket {
		entry.analyticsRev = analyticsRev
		entry.lastUsed = c.clock.Add(1)
	}
}

type historyHeadStamp struct {
	Count     int64
	SumRev    int64
	MaxTicket int64
}

func readHistoryHeadStamp(read *gorm.DB, accountID string) (historyHeadStamp, error) {
	var stamp historyHeadStamp
	err := read.Raw(
		"SELECT COUNT(*) AS count, COALESCE(SUM(revision), 0) AS sum_rev, COALESCE(MAX(ticket), 0) AS max_ticket FROM history_order_heads WHERE account_id = ?",
		accountID,
	).Scan(&stamp).Error
	return stamp, err
}

func computeStrategyHistory(ctx context.Context, read *gorm.DB, accountID string) (strategyHistorySummary, error) {
	summary := strategyHistorySummary{
		tags:        make([]string, 0),
		gridHistory: GridHistory{LayerDistribution: make([]LayerDist, 0)},
	}
	rows, err := currentHistory(read, accountID).
		Where("o.command IN (0, 1)").
		Select("o.event_time_wall,o.command,o.net_profit,o.commission,o.swap,o.sl,o.tp").
		Rows()
	if err != nil {
		return summary, err
	}
	defer rows.Close()

	var totalTrades int64
	grossProfit := decimal.Zero
	grossLoss := decimal.Zero
	totalNet := decimal.Zero
	totalComm := decimal.Zero
	totalSwap := decimal.Zero
	withSLTP := int64(0)

	type cycleKey struct {
		eventTime uint32
		command   int32
	}
	cycleCounts := make(map[cycleKey]int)
	cycleProfits := make(map[cycleKey]decimal.Decimal)

	for rows.Next() {
		totalTrades++
		if totalTrades%1024 == 0 {
			if err := ctx.Err(); err != nil {
				return summary, err
			}
		}
		var eventTime uint32
		var command int32
		var net, comm, swap, sl, tp decimal.Decimal
		if err := rows.Scan(&eventTime, &command, &net, &comm, &swap, &sl, &tp); err != nil {
			return summary, err
		}
		totalNet = totalNet.Add(net)
		totalComm = totalComm.Add(comm)
		totalSwap = totalSwap.Add(swap)

		if net.GreaterThan(decimal.Zero) {
			summary.metrics.WinCount++
			grossProfit = grossProfit.Add(net)
		} else if net.LessThan(decimal.Zero) {
			summary.metrics.LossCount++
			grossLoss = grossLoss.Add(net.Abs())
		}

		if sl.GreaterThan(decimal.Zero) || tp.GreaterThan(decimal.Zero) {
			withSLTP++
		}

		key := cycleKey{eventTime: eventTime, command: command}
		cycleCounts[key]++
		cycleProfits[key] = cycleProfits[key].Add(net)
	}
	if err := rows.Err(); err != nil {
		return summary, err
	}

	if totalTrades == 0 {
		summary.archetype = "数据积累中"
		summary.confidence = 0.5
		return summary, nil
	}

	summary.metrics.TotalTrades = totalTrades
	summary.metrics.GrossProfit = grossProfit
	summary.metrics.GrossLoss = grossLoss
	summary.metrics.NetProfit = totalNet
	summary.metrics.TotalCommission = totalComm
	summary.metrics.TotalSwap = totalSwap

	summary.metrics.WinRate = math.Round(float64(summary.metrics.WinCount)/float64(totalTrades)*10000) / 100
	summary.sltpRatio = math.Round(float64(withSLTP)/float64(totalTrades)*10000) / 100

	if summary.metrics.LossCount > 0 && grossLoss.GreaterThan(decimal.Zero) {
		summary.metrics.ProfitFactor, _ = grossProfit.DivRound(grossLoss, 2).Float64()
	} else if grossProfit.GreaterThan(decimal.Zero) {
		summary.metrics.ProfitFactor = 999.0
	}

	if summary.metrics.WinCount > 0 {
		summary.metrics.AvgWin = grossProfit.DivRound(decimal.NewFromInt(summary.metrics.WinCount), 2)
	}
	if summary.metrics.LossCount > 0 {
		summary.metrics.AvgLoss = grossLoss.DivRound(decimal.NewFromInt(summary.metrics.LossCount), 2)
	}

	// 统计一篮子平仓特征
	multiCloseOrders := 0
	winCycles := 0
	layerFreq := make(map[int]int)
	totalCycleProfit := decimal.Zero
	maxLayer := 0

	for key, count := range cycleCounts {
		if count >= 2 {
			multiCloseOrders += count
		}
		if count > maxLayer {
			maxLayer = count
		}
		profit := cycleProfits[key]
		totalCycleProfit = totalCycleProfit.Add(profit)
		if profit.GreaterThanOrEqual(decimal.Zero) {
			winCycles++
		}
		layerFreq[count]++
	}

	summary.maxHistoricLayer = maxLayer
	summary.basketExitRatio = math.Round(float64(multiCloseOrders)/float64(totalTrades)*10000) / 100

	totalCycles := len(cycleCounts)
	summary.gridHistory.TotalCycles = totalCycles
	summary.gridHistory.TotalCycleProfit = totalCycleProfit
	if totalCycles > 0 {
		summary.gridHistory.CycleWinRate = math.Round(float64(winCycles)/float64(totalCycles)*10000) / 100
		summary.gridHistory.AvgCycleProfit = totalCycleProfit.DivRound(decimal.NewFromInt(int64(totalCycles)), 2)
	}

	layerDists := make([]LayerDist, 0, len(layerFreq))
	for lyr, cnt := range layerFreq {
		pct := 0.0
		if totalCycles > 0 {
			pct = math.Round(float64(cnt)/float64(totalCycles)*10000) / 100
		}
		layerDists = append(layerDists, LayerDist{Layer: lyr, Count: cnt, Percent: pct})
	}
	sort.Slice(layerDists, func(i, j int) bool {
		return layerDists[i].Layer < layerDists[j].Layer
	})
	if len(layerDists) > 8 {
		layerDists = layerDists[:8]
	}
	summary.gridHistory.LayerDistribution = layerDists

	// 判定策略流派 Archetype
	if summary.basketExitRatio > 40.0 {
		summary.archetype = "双向循环网格 (Bidirectional Grid)"
		summary.confidence = 0.95
		summary.tags = []string{"一篮子组合平仓", "逆势补仓解套", "多空循环在市"}
	} else if summary.sltpRatio > 60.0 {
		summary.archetype = "固定风控/趋势突破 (Fixed Risk / Trend)"
		summary.confidence = 0.85
		summary.tags = []string{"预设硬SL/TP", "单笔独立风控"}
	} else {
		summary.archetype = "单单短线交易 (Scalper / Day Trade)"
		summary.confidence = 0.70
		summary.tags = []string{"高频进出", "软止损平仓"}
	}
	return summary, nil
}

func (s *Service) Strategy(ctx context.Context, id string) (StrategyView, error) {
	view := StrategyView{
		AccountID:   id,
		Tags:        make([]string, 0),
		ActiveGrid:  ActiveGrid{},
		GridHistory: GridHistory{LayerDistribution: make([]LayerDist, 0)},
	}

	read := s.Store.Read.WithContext(ctx)

	var account storage.Account
	if err := read.First(&account, "id = ? AND removed_at_ms IS NULL", id).Error; err != nil {
		return view, err
	}
	if account.Currency != nil {
		view.Currency = *account.Currency
	}

	// 1. 实时查询当前活跃持仓并计算活跃网格状态
	var positions []storage.Position
	if err := read.Where("account_id = ?", id).Order("open_time_wall ASC").Find(&positions).Error; err != nil {
		return view, err
	}

	tradePositions := make([]storage.Position, 0, len(positions))
	for _, p := range positions {
		if p.Command <= 1 {
			tradePositions = append(tradePositions, p)
		}
	}

	if len(tradePositions) > 0 {
		view.ActiveGrid.HasActive = true
		view.ActiveGrid.Layers = len(tradePositions)
		view.ActiveGrid.Symbol = tradePositions[0].Symbol

		totalLots := decimal.Zero
		totalProfit := decimal.Zero
		buyLots := decimal.Zero
		sellLots := decimal.Zero
		buyCost := decimal.Zero
		sellCost := decimal.Zero
		buyCount := 0
		sellCount := 0

		for _, p := range tradePositions {
			lots := p.Lots()
			totalLots = totalLots.Add(lots)
			totalProfit = totalProfit.Add(p.Profit)
			if p.Command == 0 {
				buyCount++
				buyLots = buyLots.Add(lots)
				buyCost = buyCost.Add(p.OpenPrice.Mul(lots))
			} else {
				sellCount++
				sellLots = sellLots.Add(lots)
				sellCost = sellCost.Add(p.OpenPrice.Mul(lots))
			}
		}

		view.ActiveGrid.TotalLots = totalLots
		view.ActiveGrid.TotalProfit = totalProfit
		view.ActiveGrid.BuyCount = buyCount
		view.ActiveGrid.SellCount = sellCount
		view.ActiveGrid.BuyLots = buyLots
		view.ActiveGrid.SellLots = sellLots

		lastPos := tradePositions[len(tradePositions)-1]
		view.ActiveGrid.CurrentPrice = lastPos.CurrentPrice

		// 判断主防守/主网格方向
		if sellLots.GreaterThan(buyLots) {
			view.ActiveGrid.DominantSide = "SELL"
			view.ActiveGrid.Direction = "双向持仓（主空头）"
			if sellLots.GreaterThan(decimal.Zero) {
				avgSell := sellCost.DivRound(sellLots, 2)
				view.ActiveGrid.AvgPrice = avgSell
				view.ActiveGrid.DistToCost = avgSell.Sub(view.ActiveGrid.CurrentPrice)
			}
		} else if buyLots.GreaterThan(sellLots) {
			view.ActiveGrid.DominantSide = "BUY"
			view.ActiveGrid.Direction = "双向持仓（主多头）"
			if buyLots.GreaterThan(decimal.Zero) {
				avgBuy := buyCost.DivRound(buyLots, 2)
				view.ActiveGrid.AvgPrice = avgBuy
				view.ActiveGrid.DistToCost = view.ActiveGrid.CurrentPrice.Sub(avgBuy)
			}
		} else {
			view.ActiveGrid.DominantSide = "NEUTRAL"
			view.ActiveGrid.Direction = "双向完全对冲"
			if totalLots.GreaterThan(decimal.Zero) {
				allCost := buyCost.Add(sellCost)
				view.ActiveGrid.AvgPrice = allCost.DivRound(totalLots, 2)
				view.ActiveGrid.DistToCost = decimal.Zero
			}
		}
	}

	// 2. 缓存或重算已结交易指标与一篮子平仓周期
	rev, err := analyticsRevision(read)
	if err != nil {
		return view, err
	}
	cacheKey := strategyCacheKey{store: s.Store, accountID: id}
	var summary strategyHistorySummary
	cachedHit := false
	if cached, ok := strategyHistoryCache.get(cacheKey); ok && cached.unitRevision == account.UnitRevision {
		if cached.analyticsRev == rev {
			summary = cached.summary
			cachedHit = true
		} else {
			stamp, err := readHistoryHeadStamp(read, id)
			if err != nil {
				return view, err
			}
			if cached.headCount == stamp.Count && cached.headSumRev == stamp.SumRev && cached.maxTicket == stamp.MaxTicket {
				strategyHistoryCache.touchAnalyticsRev(cacheKey, account.UnitRevision, stamp.Count, stamp.SumRev, stamp.MaxTicket, rev)
				summary = cached.summary
				cachedHit = true
			}
		}
	}
	if !cachedHit {
		stamp, err := readHistoryHeadStamp(read, id)
		if err != nil {
			return view, err
		}
		summary, err = computeStrategyHistory(ctx, read, id)
		if err != nil {
			return view, err
		}
		strategyHistoryCache.put(&strategyCacheEntry{
			key:          cacheKey,
			unitRevision: account.UnitRevision,
			analyticsRev: rev,
			headCount:    stamp.Count,
			headSumRev:   stamp.SumRev,
			maxTicket:    stamp.MaxTicket,
			summary:      summary,
		})
	}

	view.Archetype = summary.archetype
	view.Confidence = summary.confidence
	view.Tags = slices.Clone(summary.tags)
	view.BasketExitRatio = summary.basketExitRatio
	view.SLTPRatio = summary.sltpRatio
	view.Metrics = summary.metrics
	view.ActiveGrid.MaxHistoricLayer = summary.maxHistoricLayer
	view.GridHistory = summary.gridHistory
	view.GridHistory.LayerDistribution = slices.Clone(summary.gridHistory.LayerDistribution)
	return view, nil
}
